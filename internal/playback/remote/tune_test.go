package remote

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The bedroom leads the den and the attic on channel 5.
func newTuneRooms(t *testing.T) *rooms {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den", "attic"))
	r.answer("den", commandStart, resultStarted)
	r.answer("attic", commandStart, resultStarted)
	r.Operations = nil
	return r
}

func (r *rooms) tune(channel string) *operation {
	r.Helper()
	r.now += 100
	req := OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: "bed", SessionID: r.Devices["bed"].SessionID, ChannelID: channel, Channel: &Channel{ID: channel, Name: "News " + channel}}
	r.must(r.operate("phone", req, r.now))
	return r.Operations[len(r.Operations)-1]
}

func (r *rooms) stopped(ids ...string) {
	r.Helper()
	for _, id := range ids {
		r.answer(id, commandStop, resultEnded)
	}
}

// fail answers a channel change that failed with what the screen plays now.
func (r *rooms) fail(id, want, session, reason string) {
	r.Helper()
	resp := response(r.command(id, want), statusFailed)
	resp.Reason, resp.SessionID = reason, session
	r.must(r.respond(id, resp, session, r.now))
	r.receive(id)
}

func (r *rooms) settled(op *operation, status, reason string, skipped ...string) {
	r.Helper()
	slices.Sort(op.State.Skipped)
	if op.State.Status != status || op.State.Reason != reason || !slices.Equal(op.State.Skipped, skipped) {
		r.Fatalf("ended as %+v, want %s %s without %v", op.State, status, reason, skipped)
	}
}

func (r *rooms) watch(channel string, ids ...string) {
	r.Helper()
	r.group(ids...)
	for _, id := range ids {
		if d := r.Devices[id]; d.ChannelID != channel || d.ChannelName != "News "+channel {
			r.Fatalf("%s plays %+v, want %s", id, d.RemoteDevice, channel)
		}
	}
}

func TestTuneChangesEveryRoom(t *testing.T) {
	r := newTuneRooms(t)
	old, group := r.Devices["bed"].SessionID, r.Devices["bed"].GroupID
	op := r.tune("ch-7")
	if cmds := r.snapshot("bed", r.now).Commands; len(cmds) != 0 {
		t.Fatalf("the source changed while the rooms hold the connection: %+v", cmds)
	}
	r.stopped("den", "attic")
	change := r.command("bed", commandTune)
	if change.SessionID != old || change.ChannelID != "ch-7" || change.PlaybackAttemptID == "" || change.ExpiresAtMS != r.now+startupMS {
		t.Fatalf("the source is told %+v", change)
	}
	r.report("bed", "", "") // Between the channels.
	r.answer("bed", commandTune, resultStarted)
	if d := r.Devices["bed"]; d.SessionID != change.PlaybackAttemptID {
		t.Fatalf("the source plays %+v", d.RemotePlayback)
	}
	r.answer("den", commandStart, resultStarted)
	r.answer("attic", commandStart, resultStarted)
	r.watch("ch-7", "attic", "bed", "den")
	r.settled(op, statusCompleted, "")
	if r.Devices["bed"].GroupID == group {
		t.Error("a screen that is still leaving the old group would be in the new one")
	}
	again := r.tune("ch-7")
	r.settled(again, statusCompleted, "")
	r.watch("ch-7", "attic", "bed", "den")
}

func TestTuneThatGoesWrong(t *testing.T) {
	for name, test := range map[string]func(*rooms, *operation){
		"a room does not confirm its stop": func(r *rooms, op *operation) {
			r.stopped("den")
			r.report("attic", r.Devices["attic"].SessionID, "ch-5")
			r.after(commandMS)
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			r.watch("ch-7", "bed", "den")
			r.watch("ch-5", "attic") // It plays on by itself.
			r.settled(op, statusCompleted, "", "attic")
		},
		"a room stopped and its reply is lost": func(r *rooms, op *operation) {
			r.stopped("den")
			r.after(commandMS, "attic")
			r.answer("bed", commandTune, resultStarted)
			r.command("attic", commandStart)
		},
		"the channel is refused": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.fail("bed", commandTune, r.Devices["bed"].SessionID, reasonChannel)
			r.answer("den", commandStart, resultStarted)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-5", "attic", "bed", "den")
			r.settled(op, statusFailed, reasonChannel)
		},
		"the source plays nothing": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.fail("bed", commandTune, "", reasonStreamLimit)
			r.idles("bed")
			r.idles("den")
			r.settled(op, statusFailed, reasonStreamLimit, "attic", "bed", "den")
		},
		"the source's reply is lost": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			viewing := r.command("bed", commandTune).PlaybackAttemptID
			r.report("bed", viewing, "ch-7")
			r.command("bed", commandTune) // Replies drive each step until the deadline.
			for range startupMS / 5000 {
				r.now += 5000
				r.report("den", "", "")
				r.report("attic", "", "")
				r.report("bed", viewing, "ch-7")
			}
			r.command("den", commandStart)
			r.command("attic", commandStart)
			r.settled(op, statusPending, "")
		},
		"the source stays on the old channel": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			old := r.Devices["bed"].SessionID
			r.command("bed", commandTune)
			for range startupMS / 5000 {
				r.now += 5000
				r.report("den", "", "")
				r.report("attic", "", "")
				r.report("bed", old, "ch-5")
			}
			r.answer("den", commandStart, resultStarted)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-5", "attic", "bed", "den")
			r.settled(op, statusFailed, reasonTimeout)
		},
		"the source's older sync comes last": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			old, before := r.Devices["bed"].SessionID, r.heard["bed"]
			viewing := r.command("bed", commandTune).PlaybackAttemptID
			r.after(startupMS-5000, "bed", "den", "attic")
			r.report("bed", viewing, "ch-7")
			r.overtaken("bed", old, "ch-5", r.heard["bed"])
			r.overtaken("bed", old, "ch-5", before)
			r.after(5000)
			r.answer("den", commandStart, resultStarted)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-7", "attic", "bed", "den")
			r.settled(op, statusCompleted, "")
		},
		"the source never receives the channel change": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			old := r.Devices["bed"].SessionID
			for range startupMS / 5000 {
				r.now += 5000
				r.report("den", "", "")
				r.report("attic", "", "")
				r.unheard("bed", old, "ch-5")
			}
			// It may have received it after that sync, and be opening the channel.
			if stop := r.command("bed", commandStop); stop.SessionID != old {
				r.Fatalf("the source is told %+v", stop)
			}
			r.settled(op, statusFailed, reasonTimeout, "attic", "bed", "den")
		},
		"a stopped room is gone": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.Devices["attic"].Until = r.now + 1000
			r.after(1000)
			if r.Devices["attic"] != nil {
				r.Fatal("the attic is still listed")
			}
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			r.settled(op, statusCompleted, "", "attic")
		},
		"a room is gone before it confirms its stop": func(r *rooms, op *operation) {
			r.stopped("den")
			r.Devices["attic"].Until = r.now + 1000
			r.after(commandMS)
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			r.settled(op, statusCompleted, "", "attic")
		},
		"the source says nothing about the channel": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			old, viewing := r.Devices["bed"].SessionID, r.command("bed", commandTune).PlaybackAttemptID
			r.after(startupMS, "bed")
			// It may have received the change or not, and accepts this either way.
			if stop := r.command("bed", commandStop); stop.SessionID != old || old == viewing {
				r.Fatalf("the channel opens later: %+v", stop)
			}
			r.stopped("bed")
			r.settled(op, statusFailed, reasonTimeout, "attic", "bed", "den")
		},
		"the source is gone": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.Devices["bed"].Until = r.now + 1000
			r.after(1000)
			r.settled(op, statusFailed, reasonTimeout, "attic", "den")
		},
		"the source's viewer picks another channel": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.command("bed", commandTune)
			r.report("bed", uuid.NewString(), "ch-9")
			r.watch("ch-9", "bed")
			r.settled(op, statusFailed, reasonSourceChanged, "attic", "den")
		},
		"the source stops while the rooms start": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.answer("bed", commandTune, resultStarted)
			r.report("bed", "", "")
			r.answer("den", commandStart, resultStarted)
			r.stopped("den")
			r.fail("attic", commandStart, "", "")
			r.idles("den")
			r.settled(op, statusFailed, statusFailed, "attic", "den")
		},
		"the source stops after a room has joined": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			r.report("bed", "", "")
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-7", "attic", "den")
			r.settled(op, statusCompleted, "")
		},
		"a room cannot start again": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			r.answer("bed", commandTune, resultStarted)
			r.fail("attic", commandStart, "", reasonStreamLimit)
			r.answer("den", commandStart, resultStarted)
			r.watch("ch-7", "bed", "den")
			r.settled(op, statusCompleted, "", "attic")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTuneRooms(t)
			r.T = t
			test(r, r.tune("ch-7"))
		})
	}
}

// A viewer goes through the channels faster than the rooms follow. Only the
// last one counts, whichever step the others had reached.
func TestNewerTuneTakesOver(t *testing.T) {
	finish := func(r *rooms, first, second *operation) {
		r.Helper()
		change := r.command("bed", commandTune)
		if change.ChannelID != "ch-8" || change.SessionID != r.Devices["bed"].SessionID {
			r.Fatalf("the source is told %+v", change)
		}
		r.answer("bed", commandTune, resultStarted)
		r.answer("den", commandStart, resultStarted)
		r.answer("attic", commandStart, resultStarted)
		r.watch("ch-8", "attic", "bed", "den")
		r.settled(first, statusFailed, reasonCanceled)
		r.settled(second, statusCompleted, "")
	}
	for name, test := range map[string]func(*rooms, *operation){
		"while the rooms stop": func(r *rooms, first *operation) {
			r.stopped("den")
			second := r.tune("ch-8")
			r.stopped("attic")
			finish(r, first, second)
		},
		"while the source changes": func(r *rooms, first *operation) {
			r.stopped("den", "attic")
			late := response(r.command("bed", commandTune), resultStarted)
			late.SessionID = r.command("bed", commandTune).PlaybackAttemptID
			second := r.tune("ch-8") // At once, without the first answer.
			if err := r.respond("bed", late, late.SessionID, r.now); !errors.Is(err, ErrNotFound) {
				r.Fatalf("the answer to a replaced command counts: %v", err)
			}
			r.report("bed", late.SessionID, "ch-7") // Its picture came first.
			finish(r, first, second)
		},
		"while the rooms start": func(r *rooms, first *operation) {
			r.stopped("den", "attic")
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			opening := r.command("attic", commandStart).PlaybackAttemptID
			second := r.tune("ch-8")
			if stop := r.command("attic", commandStop); stop.SessionID != opening {
				r.Fatalf("the attic opens the channel before: %+v", stop)
			}
			r.stopped("den", "attic")
			finish(r, first, second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTuneRooms(t)
			r.T = t
			test(r, r.tune("ch-7"))
		})
	}
}

// A room whose viewer starts something else is no longer part of the change.
// What they ask for concerns that screen alone.
func TestRoomThatPlaysSomethingElseGoesItsOwnWay(t *testing.T) {
	for _, action := range []string{actionStopAll, actionTune, actionPause} {
		ask := func(r *rooms, id string) {
			r.Helper()
			req := OperationRequest{ID: uuid.NewString(), Action: action, SourceID: id, SessionID: r.Devices[id].SessionID}
			if action == actionTune {
				req.ChannelID, req.Channel = "ch-2", &Channel{ID: "ch-2", Name: "News ch-2"}
			}
			r.must(r.operate("phone", req, r.now))
		}
		want := map[string]string{actionStopAll: commandStop, actionTune: commandTune, actionPause: actionPause}[action]
		t.Run(action+" while the source changes", func(t *testing.T) {
			r := newTuneRooms(t)
			op := r.tune("ch-7")
			r.stopped("den", "attic")
			r.report("den", uuid.NewString(), "ch-1")
			ask(r, "den")
			r.command("den", want)
			r.answer("bed", commandTune, resultStarted)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-7", "attic", "bed")
			r.settled(op, statusCompleted, "", "den")
		})
		t.Run(action+" while the rooms start", func(t *testing.T) {
			r := newTuneRooms(t)
			op := r.tune("ch-7")
			r.stopped("den", "attic")
			r.answer("bed", commandTune, resultStarted)
			r.answer("den", commandStart, resultStarted)
			r.report("den", uuid.NewString(), "ch-1")
			ask(r, "den")
			r.command("den", want)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-7", "attic", "bed")
			r.settled(op, statusCompleted, "")
		})
	}
	t.Run("the source while the rooms stop", func(t *testing.T) {
		r := newTuneRooms(t)
		op := r.tune("ch-7")
		r.stopped("den")
		r.report("bed", uuid.NewString(), "ch-1")
		r.tune("ch-2")
		r.answer("bed", commandTune, resultStarted)
		r.stopped("attic")
		r.idles("den")
		r.idles("attic")
		r.watch("ch-2", "bed")
		r.settled(op, statusFailed, reasonSourceChanged, "attic", "den")
	})
}

// Screens on their way out keep their old group. The ones that change channel
// must not meet them there.
func TestTuneLeavesTheOldGroupBehind(t *testing.T) {
	r := newTuneRooms(t)
	r.must(r.ask(actionAdd, "bed", "phone"))
	r.answer("phone", commandOffer, resultReady)
	r.answer("phone", commandStart, resultStarted)
	r.must(r.ask(actionRemove, "bed", "den", "attic"))
	r.tune("ch-7")
	r.stopped("phone")
	r.answer("bed", commandTune, resultStarted)
	r.answer("phone", commandStart, resultStarted)
	r.watch("ch-7", "bed", "phone")
	r.watch("ch-5", "attic", "den")
}

// Each screen that still opens the last channel gets a stop of its own.
func TestTuneKeepsReceiptsWithinTheirLimit(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den", "attic"))
	r.report("bed", uuid.NewString(), "ch-1")
	for len(r.Operations) < maxReceipts {
		r.Operations = append(r.Operations, &operation{State: RemoteOperation{Status: statusCompleted}, Deadline: 1 << 40})
	}
	r.tune("ch-7")
	r.command("den", commandStop)
	r.command("attic", commandStop)
	if n := len(r.Operations); n > maxReceipts {
		t.Fatalf("%d receipts, at most %d", n, maxReceipts)
	}
}

func TestTuneLeavesOutARoomBeingTurnedOff(t *testing.T) {
	r := newTuneRooms(t)
	r.must(r.ask(actionRemove, "bed", "attic"))
	op := r.tune("ch-7")
	r.stopped("den")
	r.answer("bed", commandTune, resultStarted)
	r.answer("den", commandStart, resultStarted)
	r.stopped("attic")
	r.idles("attic")
	r.watch("ch-7", "bed", "den")
	r.settled(op, statusCompleted, "")
}

// The bedroom is asked for channel 7, then for channel 8 before it answers.
func surf(t *testing.T) (r *rooms, op *operation, old, seven, eight string) {
	r = newTuneRooms(t)
	old = r.Devices["bed"].SessionID
	r.tune("ch-7")
	r.stopped("den", "attic")
	seven = r.command("bed", commandTune).PlaybackAttemptID
	op = r.tune("ch-8")
	second := r.command("bed", commandTune)
	if second.SessionID != old || second.ChannelID != "ch-8" {
		t.Fatalf("the source is told %+v", second)
	}
	return r, op, old, seven, second.PlaybackAttemptID
}

// The rooms join the source on what it really plays, whichever of its changes
// went through, and whether it says so in a reply or only in a sync.
func TestSourceEndsUpOnAnyOfItsChannels(t *testing.T) {
	for _, lost := range []bool{false, true} {
		for plays, want := range map[string]struct{ status, reason, lost string }{
			"ch-5": {statusFailed, reasonChannel, reasonTimeout},
			"ch-7": {statusFailed, reasonChannel, reasonTimeout},
			"ch-8": {statusCompleted, "", ""},
		} {
			name := plays + " in its reply"
			if lost {
				name = plays + " in a sync"
			}
			t.Run(name, func(t *testing.T) {
				r, op, old, seven, eight := surf(t)
				viewing := map[string]string{"ch-5": old, "ch-7": seven, "ch-8": eight}[plays]
				reason := want.reason
				switch {
				case lost:
					reason = want.lost
					for range startupMS / 5000 {
						r.now += 5000
						r.report("den", "", "")
						r.report("attic", "", "")
						r.report("bed", viewing, plays)
					}
				case plays == "ch-8":
					r.answer("bed", commandTune, resultStarted)
				default:
					r.fail("bed", commandTune, viewing, reasonChannel)
				}
				if d := r.Devices["bed"]; d.SessionID != viewing || d.ChannelID != plays || len(d.Opening) != 0 {
					t.Fatalf("the source is taken for %+v", d.RemotePlayback)
				}
				r.answer("den", commandStart, resultStarted)
				r.answer("attic", commandStart, resultStarted)
				r.watch(plays, "attic", "bed", "den")
				r.settled(op, want.status, reason)
			})
		}
	}
	t.Run("back to the first channel", func(t *testing.T) {
		r := newTuneRooms(t)
		old := r.Devices["bed"].SessionID
		r.tune("ch-7")
		r.stopped("den", "attic")
		op := r.tune("ch-5")
		if r.command("bed", commandTune).ChannelID != "ch-5" {
			t.Fatal("the source may still be opening the other channel")
		}
		r.fail("bed", commandTune, old, "") // It never left.
		r.answer("den", commandStart, resultStarted)
		r.answer("attic", commandStart, resultStarted)
		r.watch("ch-5", "attic", "bed", "den")
		r.settled(op, statusCompleted, "")
	})
	t.Run("nothing", func(t *testing.T) {
		r, op, old, _, _ := surf(t)
		r.after(startupMS, "bed", "den", "attic")
		if stop := r.command("bed", commandStop); stop.SessionID != old {
			t.Fatalf("a source that received only one of the changes ignores %+v", stop)
		}
		r.settled(op, statusFailed, reasonTimeout, "attic", "bed", "den")
		r.stopped("bed")
		r.idles("bed")
	})
}

func TestStopReplacesATune(t *testing.T) {
	stop := func(action string, targets ...string) func(*rooms) {
		return func(r *rooms) { r.must(r.ask(action, "bed", targets...)) }
	}
	dark := func(r *rooms) {
		r.Helper()
		for _, id := range []string{"bed", "den", "attic"} {
			r.idles(id)
		}
		for _, op := range r.Operations {
			if op.State.Status == statusPending {
				r.Errorf("unsettled: %+v", op.State)
			}
		}
	}
	for name, press := range map[string]func(*rooms){
		"stop everywhere": stop(actionStopAll),
		"remove":          stop(actionRemove, "bed"),
	} {
		t.Run(name+" while the rooms stop", func(t *testing.T) {
			r := newTuneRooms(t)
			r.tune("ch-7")
			r.stopped("den")
			press(r)
			r.stopped("bed", "attic")
			dark(r)
		})
		t.Run(name+" while the source changes", func(t *testing.T) {
			r, op, old, _, _ := surf(t)
			press(r)
			if got := r.command("bed", commandStop); got.SessionID != old {
				t.Fatalf("the source is told %+v", got)
			}
			if err := r.ask(actionPause, "bed"); err != nil && !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			req := OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: "bed", SessionID: old, ChannelID: "ch-9"}
			if err := r.operate("phone", req, r.now); !errors.Is(err, ErrConflict) {
				t.Fatalf("a screen about to stop changes channel: %v", err)
			}
			r.stopped("bed")
			r.settled(op, statusFailed, reasonCanceled)
			r.after(commandMS)
			dark(r)
		})
		t.Run(name+" that the source does not carry out", func(t *testing.T) {
			r, _, _, seven, _ := surf(t)
			press(r)
			r.command("bed", commandStop)
			r.now += 5000
			r.report("bed", seven, "ch-7")
			r.after(commandMS - 5000) // Another device's sync brings the deadline.
			r.watch("ch-7", "bed")
			if op := r.Operations[len(r.Operations)-1].State; op.Status != statusFailed || op.Reason != reasonTimeout {
				t.Fatalf("the source plays on and the stop ends as %+v", op)
			}
		})
	}
	t.Run("a late sync after a stop that was not carried out", func(t *testing.T) {
		r, _, _, seven, _ := surf(t)
		before := r.heard["bed"]
		r.must(r.ask(actionStopAll, "bed"))
		r.command("bed", commandStop)
		r.report("bed", seven, "ch-7")
		r.after(commandMS)
		r.overtaken("bed", "", "", before)
		r.watch("ch-7", "bed")
	})
	t.Run("the source refuses to stop", func(t *testing.T) {
		r, _, _, seven, _ := surf(t)
		r.must(r.ask(actionStopAll, "bed"))
		r.fail("bed", commandStop, "", "")
		r.report("bed", seven, "ch-7")
		r.watch("ch-7", "bed")
	})
	t.Run("only the source", func(t *testing.T) {
		r := newTuneRooms(t)
		change := r.tune("ch-7")
		r.stopped("den")
		r.must(r.ask(actionOnly, "bed", "bed"))
		r.stopped("attic")
		r.answer("bed", commandTune, resultStarted)
		r.watch("ch-7", "bed")
		r.idles("den")
		r.idles("attic")
		r.settled(change, statusCompleted, "")
	})
	t.Run("everything after only the source", func(t *testing.T) {
		r := newTuneRooms(t)
		r.tune("ch-7")
		r.stopped("den", "attic")
		r.answer("bed", commandTune, resultStarted)
		opening := r.command("attic", commandStart).PlaybackAttemptID
		r.tune("ch-8") // The attic has to cancel channel 7 first.
		r.must(r.ask(actionOnly, "bed", "bed"))
		r.must(r.ask(actionStopAll, "bed"))
		if got := r.command("attic", commandStop); got.SessionID != opening {
			t.Fatalf("the attic opens after Stop Everywhere: %+v", got)
		}
		r.stopped("bed", "den", "attic")
		dark(r)
	})
	t.Run("another channel after only the source", func(t *testing.T) {
		r := newTuneRooms(t)
		r.tune("ch-7")
		r.stopped("den")
		r.must(r.ask(actionOnly, "bed", "bed"))
		r.tune("ch-8")
		r.stopped("attic")
		r.answer("bed", commandTune, resultStarted)
		r.watch("ch-8", "bed")
		r.idles("attic")
	})
	t.Run("a late sync for a replaced change", func(t *testing.T) {
		r, _, _, seven, _ := surf(t)
		r.answer("bed", commandTune, resultStarted)
		r.must(r.ask(actionStopAll, "bed"))
		r.unheard("bed", seven, "ch-7")
		r.stopped("bed")
		r.idles("bed")
	})
	t.Run("everything after a late sync for a replaced change", func(t *testing.T) {
		r, _, _, seven, _ := surf(t)
		before := r.heard["bed"]
		r.answer("bed", commandTune, resultStarted)
		r.overtaken("bed", seven, "ch-7", before)
		r.command("den", commandStart)
		r.must(r.ask(actionStopAll, "bed"))
		r.stopped("bed", "den", "attic")
		dark(r)
	})
	t.Run("other rooms wait", func(t *testing.T) {
		r, _, _, _, eight := surf(t)
		for action, target := range map[string]string{actionRemove: "den", actionOnly: "den", actionMove: "phone"} {
			if err := r.ask(action, "bed", target); !errors.Is(err, ErrConflict) {
				t.Errorf("%s: %v", action, err)
			}
		}
		if r.command("bed", commandTune).PlaybackAttemptID != eight {
			t.Error("a refused request disturbed the change")
		}
	})
}

// A screen that an add just started plays the movie its source has left. It
// takes no part in the channel, and has to stop.
func TestTuneStopsTheMovieOfAnEarlierAddDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, title, start, must := transferFixture(t)
	api := New(pool, playback.NewSessionManager(4, 0))
	office, den := Actor{user, "viewer", uuid.NewString()}, Actor{user, "viewer", uuid.NewString()}
	movie := SyncRequest{Name: "Office", Platform: platformTVOS, Features: []string{featureChannels}, SessionID: start(office, uuid.NewString()), ContentID: title}
	idle := SyncRequest{Name: "Den", Platform: platformTVOS, Features: []string{featureChannels, "direct_start"}}
	src, err := api.Sync(ctx, office, movie)
	must(err)
	dst, err := api.Sync(ctx, den, idle)
	must(err)
	_, err = api.Operate(ctx, office, OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: src.SelfID, SessionID: movie.SessionID, TargetIDs: []string{dst.SelfID}})
	must(err)
	dst, err = api.Sync(ctx, den, idle)
	must(err)
	attempt := playback.StartRequestV3{PlaybackAttemptID: dst.Commands[0].PlaybackAttemptID, AllowAlternateVersions: new(false), StartPosition: new(0.0)}
	opening, err := api.sessions.StartSessionWithFilesContext(WithAttempt(ctx, attempt, den.LoginID), user, den.ProfileID, file, file, playback.PlayDirect, false)
	must(err)
	channel := SyncRequest{Name: "Office", Platform: platformTVOS, Features: []string{featureChannels}, SessionID: uuid.NewString(), ChannelID: "ch-5", Channel: &Channel{ID: "ch-5", Name: "News"}}
	_, err = api.Sync(ctx, office, channel)
	must(err)
	_, err = api.Operate(ctx, office, OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: src.SelfID, SessionID: channel.SessionID, ChannelID: "ch-7", Channel: &Channel{ID: "ch-7", Name: "Sports"}})
	must(err)
	dst, err = api.Sync(ctx, den, idle)
	must(err)
	if len(dst.Commands) != 1 || dst.Commands[0].Action != commandStop || dst.Commands[0].SessionID != opening.ID || dst.Commands[0].ContentID != title {
		t.Fatalf("the den opens a movie nobody watches, and is told %+v", dst.Commands)
	}
	src, err = api.Sync(ctx, office, channel)
	must(err)
	if op := src.Operations[len(src.Operations)-1]; op.Action != actionTune || !slices.Equal(op.Skipped, []string{"Den"}) {
		t.Errorf("nobody hears that the den is left out: %+v", op)
	}
	if len(src.Commands) != 1 || src.Commands[0].Action != commandTune {
		t.Fatalf("the channel waits for the movie: %+v", src.Commands)
	}
}

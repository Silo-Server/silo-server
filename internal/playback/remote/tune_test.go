package remote

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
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
	if r.Devices["bed"].GroupID != group {
		t.Error("the rooms came back as another group")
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
		"the source never receives the channel change": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			old := r.Devices["bed"].SessionID
			for range startupMS / 5000 {
				r.now += 5000
				for _, id := range []string{"den", "attic"} {
					r.report(id, "", "")
				}
				r.report("bed", old, "ch-5")
			}
			r.answer("den", commandStart, resultStarted)
			r.answer("attic", commandStart, resultStarted)
			r.watch("ch-5", "attic", "bed", "den")
			r.settled(op, statusFailed, reasonTimeout)
		},
		"the source says nothing about the channel": func(r *rooms, op *operation) {
			r.stopped("den", "attic")
			viewing := r.command("bed", commandTune).PlaybackAttemptID
			r.after(startupMS, "bed")
			if stop := r.command("bed", commandStop); stop.SessionID != viewing {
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
			r.report("bed", uuid.NewString(), "ch-9")
			r.watch("ch-9", "bed")
			r.settled(op, statusFailed, reasonSourceChanged, "attic", "den")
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
			second := r.tune("ch-8")
			if r.command("bed", commandTune).ChannelID != "ch-7" {
				r.Fatal("the source lost the command it is carrying out")
			}
			r.answer("bed", commandTune, resultStarted)
			if d := r.Devices["bed"]; d.ChannelID != "ch-7" || d.ChannelName != "News ch-7" {
				r.Fatalf("in between it plays %+v", d.RemoteDevice)
			}
			finish(r, first, second)
		},
		"while the source is refused": func(r *rooms, first *operation) {
			r.stopped("den", "attic")
			second := r.tune("ch-8")
			r.fail("bed", commandTune, r.Devices["bed"].SessionID, reasonChannel)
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
	t.Run("a room that plays something else is left alone", func(t *testing.T) {
		r := newTuneRooms(t)
		r.T = t
		r.tune("ch-7")
		r.stopped("den", "attic")
		r.report("den", uuid.NewString(), "ch-1")
		r.tune("ch-8")
		if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 0 {
			t.Fatalf("its viewer is interrupted: %+v", cmds)
		}
	})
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

func TestStopEverywhereDuringATune(t *testing.T) {
	for name, source := range map[string]func(*rooms){
		"before the source changes": func(r *rooms) { r.stopped("bed") },
		"while the source changes": func(r *rooms) {
			r.stopped("den", "attic")
			r.must(r.ask(actionStopAll, "bed"))
			r.must(r.ask(actionStopAll, "bed")) // Pressed twice.
			if err := r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: "bed", SessionID: r.Devices["bed"].SessionID, ChannelID: "ch-8"}, r.now); !errors.Is(err, ErrConflict) {
				r.Fatalf("a screen about to stop changes channel: %v", err)
			}
			r.answer("bed", commandTune, resultStarted)
			r.stopped("bed")
		},
		"and the source never answers": func(r *rooms) {
			r.stopped("den", "attic")
			r.must(r.ask(actionStopAll, "bed"))
			r.after(startupMS, "bed", "den", "attic")
			r.stopped("bed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTuneRooms(t)
			r.T = t
			r.tune("ch-7")
			if name == "before the source changes" {
				r.must(r.ask(actionStopAll, "bed"))
				r.stopped("den", "attic")
			}
			if err := r.ask(actionPause, "bed"); name != "before the source changes" && !errors.Is(err, ErrConflict) {
				t.Fatalf("a pause in the middle of a channel change: %v", err)
			}
			source(r)
			for _, id := range []string{"bed", "den", "attic"} {
				r.idles(id)
			}
			for _, op := range r.Operations {
				if op.State.Status == statusPending {
					t.Errorf("unsettled: %+v", op.State)
				}
			}
		})
	}
}

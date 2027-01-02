package remote

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The bedroom watches channel 5 and every app knows channels.
func newChannelRooms(t *testing.T) *rooms {
	r := newRooms(t)
	for _, d := range r.Devices {
		d.Channels = true
	}
	r.Devices["phone"].RemotePlayback = RemotePlayback{}
	r.report("bed", "bed", "ch-5")
	return r
}

// report syncs a screen that plays a channel, or nothing.
func (r *rooms) report(id, viewing, channel string) {
	r.Helper()
	r.expire(r.now)
	req := SyncRequest{SessionID: viewing, ChannelID: channel, Revision: r.heard[id]}
	if channel != "" {
		req.Channel = &Channel{ID: channel, Name: "News " + channel, Number: "5"}
	}
	r.must(r.room.report(context.Background(), nil, Actor{}, r.Devices[id], req, r.now))
	r.receive(id)
}

// unheard syncs a screen that no snapshot has reached since the last time.
func (r *rooms) unheard(id, viewing, channel string) {
	r.Helper()
	heard := r.heard[id]
	r.report(id, viewing, channel)
	r.heard[id] = heard
}

// overtaken delivers a sync that was sent when the screen knew an older
// revision, after the ones that followed it.
func (r *rooms) overtaken(id, viewing, channel string, revision int64) {
	r.Helper()
	heard := r.heard[id]
	r.heard[id] = revision
	r.report(id, viewing, channel)
	r.heard[id] = heard
}

func (r *rooms) command(id, want string) RemoteCommand {
	r.Helper()
	cmds := r.receive(id).Commands
	if len(cmds) != 1 || cmds[0].Action != want {
		r.Fatalf("%s expected %s, got %+v", id, want, cmds)
	}
	return cmds[0]
}

func (r *rooms) idles(id string) {
	r.Helper()
	if cmds := r.snapshot(id, r.now).Commands; len(cmds) != 0 || r.Devices[id].SessionID != "" {
		r.Fatalf("%s is not idle: %+v, told %+v", id, r.Devices[id].RemotePlayback, cmds)
	}
}

func (r *rooms) ended(status, reason string) {
	r.Helper()
	if op := r.Operations[0].State; op.Status != status || op.Reason != reason {
		r.Fatalf("the request ended as %+v, want %s %s", op, status, reason)
	}
}

// after lets time pass up to a deadline. Screens named report nothing playing.
func (r *rooms) after(ms int64, idle ...string) {
	r.Helper()
	for left := ms; left > 0; left -= 5000 {
		r.now += min(left, 5000)
		for _, id := range idle {
			r.report(id, "", "")
		}
	}
	r.expire(r.now)
}

func TestMoveOfAChannelSurvivesLostReplies(t *testing.T) {
	starting := func(r *rooms) string {
		r.answer("den", commandOffer, resultReady)
		r.answer("bed", commandYield, resultEnded)
		return r.command("den", commandStart).PlaybackAttemptID
	}
	for name, test := range map[string]func(*rooms){
		"the source stopped": func(r *rooms) {
			r.answer("den", commandOffer, resultReady)
			r.after(commandMS-1, "bed")
			r.command("bed", commandYield) // A sync alone settles nothing early.
			r.after(1)
			r.command("den", commandStart)
		},
		"the source plays on": func(r *rooms) {
			r.answer("den", commandOffer, resultReady)
			r.report("bed", "bed", "ch-5")
			r.after(commandMS)
			r.idles("den")
			r.ended(statusFailed, reasonTimeout)
			if r.Devices["bed"].SessionID != "bed" {
				r.Fatal("the source is forgotten while it plays")
			}
		},
		"the destination started": func(r *rooms) {
			viewing := starting(r)
			r.now += commandMS
			r.report("den", viewing, "ch-5")
			r.command("den", commandStart)
			r.after(startupMS)
			r.ended(statusCompleted, "")
			if d := r.Devices["den"]; d.SessionID != viewing || d.ChannelName != "News ch-5" {
				r.Fatalf("the den plays %+v", d.RemoteDevice)
			}
			r.idles("bed")
		},
		"the destination's older sync comes last": func(r *rooms) {
			before := r.heard["den"]
			viewing := starting(r)
			r.after(startupMS-5000, "den")
			r.report("den", viewing, "ch-5")
			r.overtaken("den", "", "", before)
			r.overtaken("den", "", "", r.heard["den"]) // Sent while it was opening.
			r.after(5000)
			r.ended(statusCompleted, "")
			if d := r.Devices["den"]; d.SessionID != viewing {
				r.Fatalf("the den plays %+v", d.RemotePlayback)
			}
		},
		"the source plays something else meanwhile": func(r *rooms) {
			starting(r)
			r.after(startupMS, "den")
			r.report("bed", "other", "ch-9")
			r.must(r.ask(actionAdd, "bed", "attic"))
			r.command("attic", commandStart)
			r.answer("den", commandStop, resultEnded)
			r.ended(statusFailed, reasonTimeout)
			if cmds := r.snapshot("bed", r.now).Commands; len(cmds) != 0 || r.Devices["bed"].ChannelID != "ch-9" {
				r.Fatalf("the source is taken off what its viewer chose: %+v", cmds)
			}
		},
		"the destination never started": func(r *rooms) {
			viewing := starting(r)
			r.after(startupMS, "den")
			r.idles("bed")
			if stop := r.command("den", commandStop); stop.SessionID != viewing || stop.ExpiresAtMS != r.now+commandMS {
				r.Fatalf("it may still open %s, and is told %+v", viewing, stop)
			}
			for _, action := range []string{actionAdd, actionLaunch} {
				req := OperationRequest{ID: uuid.NewString(), Action: action, TargetIDs: []string{"bed"}, ChannelID: "ch-5"}
				if action == actionAdd {
					r.report("attic", "attic", "ch-1")
					req.SourceID, req.SessionID, req.ChannelID = "attic", "attic", ""
				}
				if err := r.operate("phone", req, r.now); !errors.Is(err, ErrConflict) {
					r.Errorf("%s: the source is about to get its channel back: %v", action, err)
				}
			}
			r.report("den", viewing, "ch-5") // Its picture came after all.
			r.answer("den", commandStop, resultEnded)
			r.command("bed", commandRestore)
		},
		"nor did it say that it let go": func(r *rooms) {
			starting(r)
			r.after(startupMS, "den")
			r.after(commandMS, "den")
			r.idles("den")
			restored := r.command("bed", commandRestore).PlaybackAttemptID
			r.report("bed", restored, "ch-5")
			r.after(startupMS)
			r.ended(statusFailed, "restored")
			if r.Devices["bed"].SessionID != restored {
				r.Fatal("the source came back unnoticed")
			}
		},
		"the destination falls silent": func(r *rooms) {
			starting(r)
			r.after(startupMS-5000, "den")
			r.after(5000)      // Another device's sync brings the deadline.
			r.after(commandMS) // What it said before the stop does not answer it.
			r.ended(statusFailed, reasonTimeout)
			if len(r.snapshot("bed", r.now).Commands) != 0 {
				r.Fatal("both screens may play now")
			}
		},
		"the destination never hears of the stop": func(r *rooms) {
			starting(r)
			r.after(startupMS-1, "den")
			for range 3 { // Every answer with the stop is lost on the way.
				heard := r.heard["den"]
				r.now += 5000
				r.report("den", "", "")
				r.heard["den"] = heard
			}
			r.after(commandMS)
			r.ended(statusFailed, reasonTimeout)
			if len(r.snapshot("bed", r.now).Commands) != 0 {
				r.Fatal("the source starts while the destination may still open")
			}
		},
		"the destination reports the viewing on another channel": func(r *rooms) {
			viewing := starting(r)
			r.report("den", viewing, "ch-9")
			r.after(startupMS)
			r.command("bed", commandRestore)
		},
		"the destination is gone": func(r *rooms) {
			starting(r)
			r.Devices["den"].Until = r.now + 1000
			r.after(1000)
			r.idles("bed") // The den may play the channel out of reach.
			r.ended(statusFailed, reasonTimeout)
		},
		"the destination is gone before it lets go": func(r *rooms) {
			starting(r)
			r.after(startupMS, "den")
			r.Devices["den"].Until = r.now + 1000
			r.after(commandMS)
			r.idles("bed")
			r.ended(statusFailed, reasonTimeout)
		},
		"the destination only reported before it had the start": func(r *rooms) {
			before := r.heard["den"]
			viewing := starting(r)
			r.overtaken("den", "other", "ch-9", before)
			r.after(startupMS)
			r.idles("bed")
			if stop := r.command("den", commandStop); stop.SessionID != viewing {
				r.Fatalf("the den may still open the channel, and is told %+v", stop)
			}
		},
		"the destination plays something else": func(r *rooms) {
			starting(r)
			r.report("den", uuid.NewString(), "ch-9")
			r.after(startupMS)
			r.command("bed", commandRestore)
		},
		"the destination has no stream": func(r *rooms) {
			starting(r)
			refusal := response(r.command("den", commandStart), statusFailed)
			refusal.Reason = reasonStreamLimit
			r.must(r.respond("den", refusal, "", r.now))
			r.answer("bed", commandRestore, resultStarted)
			r.ended(statusFailed, reasonStreamLimit)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChannelRooms(t)
			r.must(r.ask(actionMove, "bed", "den"))
			test(r)
		})
	}
}

// No reservation ends a channel that is still opening, so it takes a stop.
func TestGivenUpChannelStartIsStopped(t *testing.T) {
	for name, begin := range map[string]func(*rooms){
		"add": func(r *rooms) {
			r.must(r.ask(actionAdd, "bed", "den"))
		},
		"launch": func(r *rooms) {
			r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionLaunch, TargetIDs: []string{"den"}, ChannelID: "ch-5"}, r.now))
			r.answer("den", commandOffer, resultReady)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChannelRooms(t)
			begin(r)
			start := r.command("den", commandStart)
			r.after(startupMS, "den")
			r.ended(statusFailed, reasonTimeout)
			late := response(start, resultStarted)
			if err := r.respond("den", late, start.PlaybackAttemptID, r.now); !errors.Is(err, ErrNotFound) {
				t.Errorf("a late start counts: %v", err)
			}
			if stop := r.command("den", commandStop); stop.SessionID != start.PlaybackAttemptID {
				t.Errorf("the channel opens later: %+v", stop)
			}
			r.answer("den", commandStop, resultEnded)
			r.idles("den")
		})
	}
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den"))
	start := r.command("den", commandStart)
	r.must(r.ask(actionStopAll, "bed"))
	if stop := r.command("den", commandStop); stop.SessionID != start.PlaybackAttemptID {
		t.Errorf("Stop Everywhere leaves the den opening: %+v", stop)
	}
}

func TestOnlyScreensOnTheSameChannelPlayTogether(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den", "attic"))
	r.answer("den", commandStart, resultStarted)
	r.group("bed", "den")
	r.report("bed", uuid.NewString(), "ch-9") // With its own remote.
	if r.Devices["bed"].GroupID != "" || r.Devices["den"].GroupID != "" {
		t.Fatal("a screen that changed channel stays in the group")
	}
	r.answer("attic", commandStart, resultStarted)
	r.group("attic", "den")
}

func TestRoomJoinsAPausedChannel(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionPause, "bed"))
	r.answer("bed", actionPause, resultApplied)
	r.must(r.ask(actionAdd, "bed", "den"))
	if r.command("den", commandStart).Paused {
		t.Fatal("a channel cannot open paused")
	}
	r.answer("den", commandStart, resultStarted)
	r.answer("den", actionPause, resultApplied)
	r.report("den", "", "") // Its player restarts.
	r.report("den", uuid.NewString(), "ch-5")
	r.group("bed", "den")
	r.command("den", actionPause)
}

// A screen is told to stop what it plays, which the source may have left.
func TestStopNamesWhatTheScreenPlays(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den"))
	start := r.command("den", commandStart)
	r.detach(r.Devices["bed"], r.now)
	r.Devices["bed"].RemotePlayback = RemotePlayback{SessionID: "film", FileID: "1", ContentID: "film", Position: 60}
	r.must(r.ask(actionStopAll, "bed"))
	if stop := r.command("den", commandStop); stop.SessionID != start.PlaybackAttemptID || stop.ChannelID != "ch-5" || stop.ContentID != "" || stop.FileID != "" {
		t.Errorf("the den opens a channel and is told %+v", stop.RemotePlayback)
	}
	if stop := r.command("bed", commandStop); stop.ContentID != "film" || stop.ChannelID != "" {
		t.Errorf("the bedroom plays a film and is told %+v", stop.RemotePlayback)
	}
}

// The group it left a moment ago goes on to the next episode without it.
func TestLaunchedChannelStaysWhenTheLastGroupMovesOn(t *testing.T) {
	r := newRooms(t)
	r.join("bed", "den")
	r.Devices["den"].Channels = true
	r.leave(r.Devices["den"], r.now)
	r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionLaunch, TargetIDs: []string{"den"}, ChannelID: "ch-5"}, r.now))
	r.answer("den", commandOffer, resultReady)
	r.answer("den", commandStart, resultStarted)
	bed := r.Devices["bed"]
	r.leave(bed, r.now)
	was := *bed.Was
	bed.RemotePlayback = RemotePlayback{SessionID: "bed-2", ContentID: "sequel"}
	r.follow(bed, was, r.now)
	if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 0 || r.Devices["den"].GroupID != "" {
		t.Fatalf("the den is taken off its channel: %+v", cmds)
	}
}

// A sync from before the server took a screen's answer can arrive after it. It
// says nothing about what the screen plays now.
func TestSyncFromBeforeAnAnswerChangesNothing(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den"))
	viewing := r.command("den", commandStart).PlaybackAttemptID
	opening := r.heard["den"]
	r.answer("den", commandStart, resultStarted)
	r.overtaken("den", "", "", opening)
	r.group("bed", "den")
	r.must(r.ask(actionRemove, "bed", "den"))
	r.command("den", commandStop)
	stopping := r.heard["den"]
	r.answer("den", commandStop, resultEnded)
	r.overtaken("den", viewing, "ch-5", stopping)
	r.idles("den")
	r.receive("den")
	r.report("den", "chosen here", "ch-9")
	if r.Devices["den"].ChannelID != "ch-9" {
		t.Fatal("the den's own channel is ignored")
	}
}

func TestSyncFromBeforeAPauseDoesNotUndoIt(t *testing.T) {
	r := newChannelRooms(t)
	before := r.heard["bed"]
	r.must(r.ask(actionPause, "bed"))
	r.answer("bed", actionPause, resultApplied)
	r.overtaken("bed", "bed", "ch-5", before)
	if !r.Devices["bed"].Paused {
		t.Fatal("the bedroom is shown playing")
	}
	r.receive("bed")
	r.report("bed", "bed", "ch-5") // Its viewer resumed.
	if r.Devices["bed"].Paused {
		t.Fatal("the bedroom is shown paused")
	}
}

// The server's own commands leave receipts as well.
func TestReceiptsStayWithinTheirLimit(t *testing.T) {
	r := newChannelRooms(t)
	for range maxReceipts {
		r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionSaveGroup, Name: "Evening", GroupID: groupOf(r), TargetIDs: []string{"bed"}}, r.now))
	}
	r.must(r.ask(actionAdd, "bed", "den", "attic"))
	r.after(startupMS, "den", "attic")
	r.command("den", commandStop)
	r.command("attic", commandStop)
	if n := len(r.Operations); n > maxReceipts {
		t.Fatalf("%d receipts, at most %d", n, maxReceipts)
	}
}

func groupOf(r *rooms) string {
	if len(r.Groups) == 0 {
		return ""
	}
	return r.Groups[0].ID
}

// Whoever left a group for a channel has nothing to do with its next episode.
func TestChannelLeavesTheLastGroupsNextEpisodeAlone(t *testing.T) {
	r := newRooms(t)
	r.Devices["phone"].Channels = true
	r.join("bed", "den")
	bed := r.Devices["bed"]
	r.leave(r.Devices["phone"], r.now)
	r.leave(bed, r.now)
	was := *bed.Was
	bed.RemotePlayback = RemotePlayback{SessionID: "bed-2", ContentID: "sequel"}
	r.follow(bed, was, r.now)
	r.answer("den", commandYield, resultEnded)
	episode := r.command("den", commandRestore)
	r.admitted = map[string]string{"den": "opening"}
	r.report("phone", "news", "ch-5")
	r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionTune, SourceID: "phone", SessionID: "news", ChannelID: "ch-7"}, r.now))
	r.answer("phone", commandTune, resultStarted)
	r.must(r.ask(actionStopAll, "phone"))
	if got := r.command("den", commandRestore); got.ID != episode.ID {
		t.Fatalf("the den is told %+v", got)
	}
	r.command("phone", commandStop)
}

// To an app from before channels a screen on one is idle, and busy when asked.
func TestOlderAppSeesAScreenOnAChannelAsIdle(t *testing.T) {
	r := newChannelRooms(t)
	r.must(r.ask(actionAdd, "bed", "den"))
	r.answer("den", commandStart, resultStarted)
	r.Devices["phone"].Channels = false
	r.Devices["phone"].RemotePlayback = RemotePlayback{SessionID: "phone", FileID: "1", ContentID: "film"}
	for _, d := range r.snapshot("phone", r.now).Devices {
		if want := (RemoteDevice{ID: d.ID, Name: d.Name, Platform: d.Platform}); d.ID != "phone" && d != want {
			t.Errorf("it is shown %+v", d)
		}
	}
	r.must(r.ask(actionAdd, "phone", "bed", "attic"))
	if op := r.Operations[1]; op.State.Status != statusPending || !slices.Equal(op.State.Skipped, []string{"bed"}) {
		t.Errorf("one busy screen decides for the others: %+v", op.State)
	}
	r.answer("attic", commandStart, resultStarted)
	// Being refused changes nothing for the screen that was busy.
	r.Devices["phone"].Channels = true
	r.must(r.ask(actionPause, "bed"))
	r.Devices["phone"].Channels = false
	r.must(r.operate("phone", launchOn("bed"), r.now))
	r.command("bed", actionPause)
	r.detach(r.Devices["attic"], r.now)
	r.must(r.ask(actionMove, "phone", "bed"))
	r.command("bed", actionPause)
	if err := r.ask(actionMove, "phone", "bed", "den"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a move to two screens: %v", err)
	}
}

func TestChannelRequestsThatCannotWork(t *testing.T) {
	r := newChannelRooms(t)
	r.Devices["attic"].Channels = false
	launch := OperationRequest{Action: actionLaunch, TargetIDs: []string{"den"}, ChannelID: "ch-5"}
	for name, test := range map[string]struct {
		change func(*OperationRequest)
		want   error
	}{
		"a title as well":         {func(q *OperationRequest) { q.ContentID, q.FileID = "film", "7" }, ErrInvalid},
		"a position":              {func(q *OperationRequest) { q.Position = new(0.0) }, ErrInvalid},
		"an app without channels": {func(q *OperationRequest) { q.TargetIDs = []string{"attic"} }, ErrConflict},
		"add to one": {func(q *OperationRequest) {
			*q = OperationRequest{Action: actionAdd, SourceID: "bed", SessionID: "bed", TargetIDs: []string{"attic"}}
		}, ErrConflict},
		"tune with targets": {func(q *OperationRequest) {
			*q = OperationRequest{Action: actionTune, SourceID: "bed", SessionID: "bed", ChannelID: "ch-7", TargetIDs: []string{"den"}}
		}, ErrInvalid},
		"tune away from nothing": {func(q *OperationRequest) {
			*q = OperationRequest{Action: actionTune, SourceID: "den", SessionID: "den", ChannelID: "ch-7"}
		}, ErrConflict},
		"seek": {func(q *OperationRequest) {
			*q = OperationRequest{Action: actionSeek, SourceID: "bed", SessionID: "bed", Position: new(3.0)}
		}, ErrInvalid},
	} {
		req := launch
		test.change(&req)
		req.ID = uuid.NewString()
		if err := r.operate("phone", req, r.now); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
}

// The channel holds the account's one stream. Its source lets go before the
// destination starts, so only an add needs another.
func TestChannelMovesOnAOneStreamAccountDB(t *testing.T) {
	ctx := t.Context()
	pool, user, _, _, _, must := transferFixture(t)
	manager := playback.NewSessionManager(1, 0)
	manager.SetOtherStreams(func(context.Context, int) (int, int, error) { return 1, 0, nil })
	api := New(pool, manager)
	office, bedroom := Actor{user, "viewer", uuid.NewString()}, Actor{user, "viewer", uuid.NewString()}
	news := &Channel{ID: "ch-5", Name: "News", Number: "5"}
	idle := SyncRequest{Name: "Office", Platform: platformTVOS, Features: []string{featureChannels}}
	watching := idle
	watching.SessionID, watching.ChannelID, watching.Channel = uuid.NewString(), news.ID, news
	unseen := watching
	unseen.Channel = nil
	if _, err := api.Sync(ctx, office, unseen); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a channel the profile cannot see: %v", err)
	}
	unlisted := watching
	unlisted.Features = nil
	if _, err := api.Sync(ctx, office, unlisted); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a channel on an app that lists none: %v", err)
	}
	dst, err := api.Sync(ctx, bedroom, idle)
	must(err)
	src, err := api.Sync(ctx, office, watching)
	must(err)
	ask := func(action string) RemoteOperation {
		t.Helper()
		snap, err := api.Operate(ctx, office, OperationRequest{ID: uuid.NewString(), Action: action, SourceID: src.SelfID, SessionID: watching.SessionID, TargetIDs: []string{dst.SelfID}})
		must(err)
		return snap.Operations[len(snap.Operations)-1]
	}
	if op := ask(actionAdd); op.Reason != reasonStreamLimit {
		t.Fatalf("a second room was invited without a stream: %+v", op)
	}
	if op := ask(actionMove); op.Status != statusPending {
		t.Fatalf("the move was refused: %+v", op)
	}
	reply := func(a Actor, sync SyncRequest, want, result string) RemoteCommand {
		t.Helper()
		snap, err := api.Sync(ctx, a, sync)
		must(err)
		if len(snap.Commands) != 1 || snap.Commands[0].Action != want {
			t.Fatalf("expected %s: %+v", want, snap.Commands)
		}
		answer := response(snap.Commands[0], result)
		if result == resultStarted {
			answer.SessionID = snap.Commands[0].PlaybackAttemptID
		}
		_, err = api.Respond(ctx, a, answer)
		must(err)
		return snap.Commands[0]
	}
	reply(bedroom, idle, commandOffer, resultReady)
	reply(office, watching, commandYield, resultEnded)
	start := reply(bedroom, idle, commandStart, resultStarted)
	src, err = api.Sync(ctx, office, idle)
	must(err)
	at := slices.IndexFunc(src.Devices, func(d RemoteDevice) bool { return d.ID == dst.SelfID })
	if d := src.Devices[at]; d.SessionID != start.PlaybackAttemptID || d.ChannelID != news.ID || d.ChannelName != news.Name || d.ChannelNumber != news.Number {
		t.Fatalf("the bedroom shows %+v", d)
	}
	var rows int
	must(pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM playback_remote_capacity WHERE user_id=$1)+(SELECT count(*) FROM playback_remote_history WHERE user_id=$1)`, user).Scan(&rows))
	if rows != 0 {
		t.Fatalf("a channel left %d reservations or history entries", rows)
	}
}

// An older app is shown a screen on a channel as idle. It starts nothing
// there, so the screen that is invited still fits the account.
func TestBusyChannelScreenTakesNoStreamFromTheInvitedDB(t *testing.T) {
	ctx := t.Context()
	pool, user, _, title, start, must := transferFixture(t)
	api := New(pool, playback.NewSessionManager(2, 0))
	actor := func() Actor { return Actor{user, "viewer", uuid.NewString()} }
	busy, err := api.Sync(ctx, actor(), SyncRequest{Name: "Office", Platform: platformTVOS, Features: []string{featureChannels}, SessionID: uuid.NewString(), ChannelID: "ch-5", Channel: &Channel{ID: "ch-5", Name: "News"}})
	must(err)
	free, err := api.Sync(ctx, actor(), SyncRequest{Name: "Bedroom", Platform: platformTVOS})
	must(err)
	phone := actor()
	session := start(phone, uuid.NewString())
	src, err := api.Sync(ctx, phone, SyncRequest{Name: "Phone", Platform: "ios", SessionID: session, ContentID: title})
	must(err)
	snap, err := api.Operate(ctx, phone, OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: src.SelfID, SessionID: session, TargetIDs: []string{busy.SelfID, free.SelfID}})
	must(err)
	if op := snap.Operations[0]; op.Status != statusPending || !slices.Equal(op.Skipped, []string{"Office"}) {
		t.Fatalf("the add ended as %+v", op)
	}
}

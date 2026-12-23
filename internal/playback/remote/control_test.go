package remote

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func roomForTest() *room {
	return &room{Devices: map[string]*device{
		"office": {RemoteDevice: RemoteDevice{ID: "office", Name: "Office", RemotePlayback: RemotePlayback{SessionID: "first", FileID: "123", ContentID: "episode", Position: 21, Paused: true}}, Login: "src", Until: 100000},
		"bed":    {RemoteDevice: RemoteDevice{ID: "bed", Name: "Bedroom"}, Login: "dst", Until: 100000},
		"phone":  {RemoteDevice: RemoteDevice{ID: "phone", Name: "Phone"}, Login: "controller", Until: 100000},
	}}
}
func response(c RemoteCommand, result string) ResponseRequest {
	return ResponseRequest{CommandID: c.ID, Result: result}
}

func TestMoveWaitsForTheSourceAndRestoresFailedDestination(t *testing.T) {
	r := roomForTest()
	op := OperationRequest{ID: uuid.NewString(), Action: "move", SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", op, 100); err != nil {
		t.Fatal(err)
	}
	if err := r.operate("phone", op, 150); err != nil {
		t.Fatal(err)
	}
	if len(r.Operations) != 1 || len(r.snapshot("office", 150).Commands) != 0 || len(r.snapshot("phone", 150).Commands) != 0 {
		t.Fatal("sent a command before consent or repeated the move")
	}
	offer := r.snapshot("bed", 150).Commands[0]
	if offer.Action != "offer" || offer.FileID != "123" {
		t.Fatalf("wrong offer %+v", offer)
	}
	if err := r.respond("phone", response(offer, "ready"), "", 200); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong recipient %v", err)
	}
	if err := r.respond("bed", response(offer, "ready"), "", 200); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("bed", response(offer, "ready"), "", 210); err != nil {
		t.Fatal(err)
	}
	yielding := r.snapshot("office", 210).Commands[0]
	if yielding.Action != "yield" || yielding.SessionID != "first" || len(r.snapshot("bed", 210).Commands) > 0 {
		t.Fatal("target started before yield")
	}
	ended := response(yielding, "ended")
	ended.Position = new(27.5)
	if err := r.respond("office", ended, "", 250); err != nil {
		t.Fatal(err)
	}
	start := r.snapshot("bed", 250).Commands[0]
	if start.Action != "start" || !start.Paused || start.Position != 27.5 || start.PlaybackAttemptID == "" || start.SessionID != "" {
		t.Fatalf("incorrect start %+v", start)
	}
	if err := r.respond("bed", response(start, "failed"), "", 300); err != nil {
		t.Fatal(err)
	}
	restore := r.snapshot("office", 300).Commands[0]
	if restore.Action != "restore" || restore.PlaybackAttemptID == start.PlaybackAttemptID || restore.Position != 27.5 {
		t.Fatalf("wrong recovery %+v", restore)
	}
	if err := r.respond("office", response(restore, "started"), "recovered", 350); err != nil {
		t.Fatal(err)
	}
	if r.Devices["office"].SessionID != "recovered" || r.snapshot("phone", 350).Operations[0].Status != "failed" {
		t.Fatal("failed move did not recover")
	}
}

func TestAddAndKeepOneLeaveTheOriginalRunning(t *testing.T) {
	r := roomForTest()
	add := OperationRequest{ID: uuid.NewString(), Action: "add", SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", add, 100); err != nil {
		t.Fatal(err)
	}
	other := add
	other.ID = uuid.NewString()
	if err := r.operate("phone", other, 101); !errors.Is(err, ErrConflict) {
		t.Fatalf("competing add %v", err)
	}
	answer := func(who, kind, result, session string) {
		t.Helper()
		cmds := r.snapshot(who, 110).Commands
		if len(cmds) != 1 || cmds[0].Action != kind {
			t.Fatalf("expected %s got %+v", kind, cmds)
		}
		if err := r.respond(who, response(cmds[0], result), session, 110); err != nil {
			t.Fatal(err)
		}
	}
	answer("bed", "offer", "ready", "")
	answer("bed", "start", "started", "second")
	if !r.Devices["office"].Leader || r.Devices["bed"].GroupID == "" || r.Devices["bed"].Leader {
		t.Fatal("wrong group or writer")
	}
	keep := OperationRequest{ID: uuid.NewString(), Action: "only", SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", keep, 110); err != nil {
		t.Fatal(err)
	}
	answer("office", "stop", "ended", "")
	if r.Devices["bed"].SessionID != "second" || r.Devices["bed"].GroupID != "" || r.Devices["office"].SessionID != "" {
		t.Fatal("keep only changed the wrong screen")
	}
}

func TestMoveCannotYieldToAChangedTarget(t *testing.T) {
	r := roomForTest()
	move := OperationRequest{ID: uuid.NewString(), Action: "move", SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", move, 100); err != nil {
		t.Fatal(err)
	}
	offer := r.snapshot("bed", 101).Commands[0]
	if err := r.respond("bed", response(offer, "ready"), "", 110); err != nil {
		t.Fatal(err)
	}
	r.Devices["bed"].SessionID = "unrelated"
	yield := r.snapshot("office", 112).Commands[0]
	if err := r.respond("office", response(yield, "ended"), "", 120); err != nil {
		t.Fatal(err)
	}
	if len(r.snapshot("bed", 125).Commands) != 0 {
		t.Fatal("replaced a new playback on a previously idle destination")
	}
	src := r.snapshot("office", 125)
	if len(src.Commands) != 1 || src.Commands[0].Action != "restore" {
		t.Fatal("source was not restored")
	}
}

func TestSlowStartAndLateReplies(t *testing.T) {
	r := roomForTest()
	if err := r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: "move", SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}, 100); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("bed", response(r.snapshot("bed", 100).Commands[0], "ready"), "", 120); err != nil {
		t.Fatal(err)
	}
	yield := r.snapshot("office", 125).Commands[0]
	bad := response(yield, "ended")
	bad.SessionID = "another"
	if err := r.respond("office", bad, "", 130); !errors.Is(err, ErrConflict) {
		t.Errorf("mismatched session accepted: %v", err)
		return
	}
	if err := r.respond("office", response(yield, "ended"), "", 140); err != nil {
		t.Fatal(err)
	}
	r.expire(30000)
	cmds := r.snapshot("bed", 30000).Commands
	if len(cmds) != 1 || cmds[0].Action != "start" {
		t.Fatal("start expired before first frame timeout")
	}
	r.expire(95000)
	if err := r.respond("bed", response(cmds[0], "started"), "late", 95001); !errors.Is(err, ErrNotFound) {
		t.Fatalf("late first frame reclaimed playback: %v", err)
	}
	if len(r.snapshot("office", 95001).Commands) > 0 {
		t.Fatal("ambiguous timeout started an extra player")
	}
}

func TestGroupLeaderChangeAndSavedMembership(t *testing.T) {
	r := roomForTest()
	group := OperationRequest{ID: uuid.NewString(), Action: "save_group", Name: "Evening", TargetIDs: []string{"office", "bed"}}
	if err := r.operate("phone", group, 100); err != nil {
		t.Fatal(err)
	}
	for _, d := range r.Devices {
		d.GroupID = "watching"
		d.SessionID = d.ID
	}
	r.Devices["office"].Leader = true
	r.Devices["office"].Until = 101
	r.expire(102)
	if r.Devices["office"] == nil || r.Devices["office"].SessionID != "" || !r.Devices["bed"].Leader || len(r.snapshot("phone", 103).Devices) != 2 {
		t.Fatal("saved offline device or leader election incorrect")
	}
	seek := OperationRequest{ID: uuid.NewString(), Action: "seek", SessionID: "bed", SourceID: "bed", Position: new(0.0), TargetIDs: []string{}}
	if err := r.operate("phone", seek, 110); err != nil {
		t.Fatal(err)
	}
	seek.TargetIDs = nil
	if err := r.operate("phone", seek, 111); err != nil {
		t.Errorf("empty target list changed retry identity: %v", err)
	}
	for _, id := range []string{"bed", "phone"} {
		cmd := r.snapshot(id, 112).Commands[0]
		if cmd.SessionID != id || cmd.Position != 0 || cmd.ExecuteAtMS != 610 {
			t.Fatalf("seek to zero did not share one deadline: %+v", cmd)
		}
	}
}

func TestAddKeepsOtherAcknowledgementsAfterOnePlayerFails(t *testing.T) {
	r := roomForTest()
	req := OperationRequest{Action: actionAdd, ID: uuid.NewString(), SourceID: "office", SessionID: "first", TargetIDs: []string{"bed", "phone"}}
	if err := r.operate("phone", req, 100); err != nil {
		t.Fatal(err)
	}
	for _, id := range req.TargetIDs {
		if err := r.respond(id, response(r.snapshot(id, 110).Commands[0], resultReady), "", 111); err != nil {
			t.Fatal(err)
		}
	}
	start := r.snapshot("bed", 120).Commands[0]
	if err := r.respond("phone", response(r.snapshot("phone", 120).Commands[0], statusFailed), "", 125); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("bed", response(start, resultStarted), "second", 130); err != nil {
		t.Fatal(err)
	}
	group := r.Devices["bed"].GroupID
	if state := r.Operations[0].State; group == "" || group != r.Devices["office"].GroupID ||
		state.Status != statusCompleted || !slices.Equal(state.Skipped, []string{"Phone"}) {
		t.Fatalf("partial group start lost a playing member or hid the missing one: %+v", state)
	}
}

func TestAddStartsReadyScreensWithoutWaitingForTheRest(t *testing.T) {
	r := roomForTest()
	r.Devices["office"].Paused = false
	r.Devices["office"].SampleMS = 100
	for _, id := range []string{"den", "attic"} {
		r.Devices[id] = &device{RemoteDevice: RemoteDevice{ID: id, Name: id}, Login: id, Until: 100000}
	}
	for _, id := range []string{"bed", "den", "attic"} {
		r.Devices[id].Platform = platformTVOS
	}
	add := OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: "office", SessionID: "first", TargetIDs: []string{"bed", "den", "attic"}}
	if err := r.operate("phone", add, 100); err != nil {
		t.Fatal(err)
	}
	command := func(id string, now int64) RemoteCommand {
		t.Helper()
		cmds := r.snapshot(id, now).Commands
		if len(cmds) != 1 {
			t.Fatalf("%s has commands %+v", id, cmds)
		}
		return cmds[0]
	}
	reply := func(id, result, session string, now int64) {
		t.Helper()
		if err := r.respond(id, response(command(id, now), result), session, now); err != nil {
			t.Fatal(err)
		}
	}
	reply("den", resultDeclined, "", 200)
	reply("bed", resultReady, "", 2100)
	// The attic TV is asleep and never answers.
	if start := command("bed", 2100); start.Action != commandStart || start.Position != 23 {
		t.Fatalf("a ready TV waited for the others or lost the live position: %+v", start)
	}
	// Its slow start must not lock the screens already playing.
	pause := OperationRequest{ID: uuid.NewString(), Action: actionPause, SourceID: "office", SessionID: "first"}
	if err := r.operate("phone", pause, 2200); err != nil {
		t.Fatalf("Pause refused while a TV joins: %v", err)
	}
	reply("office", resultApplied, "", 2800)
	reply("bed", resultStarted, "second", 3000)
	if late := command("bed", 3000); late.Action != actionPause || late.SessionID != "second" {
		t.Fatalf("a TV that joined after Pause plays on alone: %+v", late)
	}
	reply("bed", resultApplied, "", 3600)
	r.expire(100 + tvOfferMS)
	state := r.snapshot("phone", 9000).Operations[0]
	if state.Status != statusCompleted || !slices.Equal(state.Skipped, []string{"den", "attic"}) || r.Devices["bed"].GroupID == "" {
		t.Fatalf("the TVs that started were lost with the ones that did not: %+v", state)
	}
}

func TestStopEverywhereCancelsScreensStillJoining(t *testing.T) {
	r := roomForTest()
	add := OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", add, 100); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("bed", response(r.snapshot("bed", 110).Commands[0], resultReady), "", 110); err != nil {
		t.Fatal(err)
	}
	if err := r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionStopAll, SourceID: "office", SessionID: "first"}, 120); err != nil {
		t.Fatal(err)
	}
	if left := r.snapshot("bed", 120).Commands; len(left) != 0 || r.Operations[0].State.Reason != reasonCanceled {
		t.Fatalf("a screen could still start after Stop everywhere: %+v", left)
	}
	if stop := r.snapshot("office", 120).Commands; len(stop) != 1 || stop[0].Action != commandStop {
		t.Fatalf("source not stopped: %+v", stop)
	}
}

// Screens act together and answer one by one. The first follower to answer
// corrects itself by this snapshot.
func TestSnapshotShowsCommandsTheLeaderHasNotAnswered(t *testing.T) {
	r := roomForTest()
	for _, id := range []string{"office", "bed"} {
		d := r.Devices[id]
		d.RemotePlayback = RemotePlayback{SessionID: id, FileID: "123", ContentID: "episode", Position: 50}
		d.GroupID, d.SampleMS = "watching", 1000
	}
	r.Devices["office"].Leader = true
	leader := func(now int64) RemoteDevice {
		devices := r.snapshot("bed", now).Devices
		return devices[slices.IndexFunc(devices, func(d RemoteDevice) bool { return d.ID == "office" })]
	}
	request := func(action string, position *float64, now int64) {
		t.Helper()
		if err := r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: action, SourceID: "office", SessionID: "office", Position: position}, now); err != nil {
			t.Fatal(err)
		}
		if err := r.respond("bed", response(r.snapshot("bed", now).Commands[0], resultApplied), "", now+600); err != nil {
			t.Fatal(err)
		}
	}
	request(actionSeek, new(300.0), 2000)
	if got := leader(3500); got.Position != 301 || got.Paused {
		t.Errorf("follower would seek back to the old position: %+v", got)
	}
	// Pause follows the seek the leader still owes. Neither is lost.
	request(actionPause, nil, 3500)
	if got := leader(9000); got.Position != 301.5 || !got.Paused {
		t.Errorf("follower would resume: %+v", got)
	}
	request(actionPlay, nil, 9000)
	request(actionPause, nil, 9700)
	for _, want := range []string{actionSeek, actionPause} {
		cmds := r.snapshot("office", 10400).Commands
		if len(cmds) != 1 || cmds[0].Action != want {
			t.Fatalf("leader owes %s, got %+v", want, cmds)
		}
		if err := r.respond("office", response(cmds[0], resultApplied), "", 10400); err != nil {
			t.Fatal(err)
		}
	}
	for _, op := range r.Operations {
		if op.State.Status != statusCompleted {
			t.Errorf("unsettled control: %+v", op.State)
		}
	}
}

func TestSleepingScreenDoesNotFailASharedControl(t *testing.T) {
	r := roomForTest()
	for _, id := range []string{"office", "bed"} {
		d := r.Devices[id]
		d.RemotePlayback = RemotePlayback{SessionID: id, FileID: "123", ContentID: "episode"}
		d.GroupID = "watching"
	}
	r.Devices["office"].Leader = true
	if err := r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionPause, SourceID: "office", SessionID: "office"}, 100); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("office", response(r.snapshot("office", 100).Commands[0], resultApplied), "", 700); err != nil {
		t.Fatal(err)
	}
	r.expire(100 + commandMS)
	if state := r.snapshot("phone", 20000).Operations[0]; state.Status != statusCompleted {
		t.Fatalf("Pause worked on the other screen but reports %+v", state)
	}
}

func TestFirstFrameAfterSourceDepartureSettlesAsStandalone(t *testing.T) {
	r := roomForTest()
	req := OperationRequest{Action: actionAdd, ID: uuid.NewString(), SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
	if err := r.operate("phone", req, 100); err != nil {
		t.Fatal(err)
	}
	if err := r.respond("bed", response(r.snapshot("bed", 110).Commands[0], resultReady), "", 111); err != nil {
		t.Fatal(err)
	}
	start := r.snapshot("bed", 120).Commands[0]
	r.detach(r.Devices["office"], 125)
	if err := r.respond("bed", response(start, resultStarted), "second", 130); err != nil {
		t.Fatal(err)
	}
	if r.Devices["bed"].SessionID != "second" || r.Devices["bed"].GroupID != "" || r.Operations[0].State.Reason != reasonSourceChanged || len(r.snapshot("bed", 135).Commands) != 0 {
		t.Fatal("late player still waiting for a group with no source")
	}
}

// The sender reads "declined" only if a person said no, and not if a TV was busy.
func TestOnlyAPersonDeclines(t *testing.T) {
	for _, action := range []string{actionAdd, actionMove} {
		for _, test := range []struct{ platform, result, want string }{
			{"ios", resultDeclined, resultDeclined},
			{"android", resultDeclined, resultDeclined},
			{"ios", statusFailed, statusFailed},
			{platformTVOS, resultDeclined, statusFailed},
			{platformRoku, resultDeclined, statusFailed},
		} {
			r := roomForTest()
			r.Devices["bed"].Platform = test.platform
			ask := OperationRequest{ID: uuid.NewString(), Action: action, SourceID: "office", SessionID: "first", TargetIDs: []string{"bed"}}
			if err := r.operate("phone", ask, 100); err != nil {
				t.Fatal(err)
			}
			if err := r.respond("bed", response(r.snapshot("bed", 100).Commands[0], test.result), "", 200); err != nil {
				t.Fatal(err)
			}
			got := r.snapshot("phone", 200).Operations[0]
			if got.Status != statusFailed || got.Reason != test.want || !slices.Equal(got.Skipped, []string{r.Devices["bed"].Name}) {
				t.Errorf("%s: %s answers %s: %+v, want %s", action, test.platform, test.result, got, test.want)
			}
		}
	}
}

package watchtogether

import (
	"testing"
	"time"
)

// A guest's stall may pause the room, but the room waits where it is: the
// other viewers stay put and only the stalled guest is moved, forward to the
// pause point, which the barrier holds it to.
func TestBufferingPauseMovesOnlyTheStalledMember(t *testing.T) {
	f := newBufferingRoom(t, "ann", "bob")
	f.now = f.now.Add(30 * time.Second)
	expected := f.expected()

	snapshot, err := f.s.HandleBufferingForConnection(t.Context(), f.reg("ann"), f.userID("ann"), "ann",
		StateReport{SessionID: "ann-session", PositionSeconds: expected - 3})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.PlaybackState != RoomPlaybackStateWaiting {
		t.Fatalf("stall did not pause the room: %s", snapshot.PlaybackState)
	}
	anchor := f.repo.room.AnchorPositionSeconds
	if anchor < expected {
		t.Fatalf("stall rewound the room from %v to %v", expected, anchor)
	}
	for _, profile := range []string{"host", "bob"} {
		command := lastTransport(t, f.conns[profile])
		if command.Action != TransportActionPause || command.PositionSeconds != anchor {
			t.Fatalf("%s command = %+v, want pause at %v", profile, command, anchor)
		}
	}
	seek := lastTransport(t, f.conns["ann"])
	if seek.Action != TransportActionSeek || seek.PlaybackState != RoomPlaybackStateWaiting || seek.PositionSeconds != anchor {
		t.Fatalf("stalled member command = %+v, want a waiting seek to %v", seek, anchor)
	}

	f.ready("host", anchor)
	f.ready("bob", anchor)
	if f.ready("ann", expected-3).PlaybackState != RoomPlaybackStateWaiting {
		t.Fatal("the stalled member's old position satisfied the barrier")
	}
	// A rebuilt stream may land a few seconds short; a ready naming the seek
	// proves it ran, and the member nudges the rest once the room plays.
	landed, err := f.s.HandleReadyForConnection(t.Context(), f.reg("ann"), f.userID("ann"), "ann",
		StateReport{SessionID: "ann-session", CommandID: seek.CommandID, PositionSeconds: anchor - 3})
	if err != nil {
		t.Fatal(err)
	}
	if landed.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatal("the room did not resume once the stalled member ran its seek")
	}

	// A stall seek left over from an earlier wait earns no extra tolerance.
	stale := seek
	live0 := f.s.rooms[f.repo.room.ID]
	savedRoom, savedCommand := live0.room, live0.command
	live0.room.PlaybackState = RoomPlaybackStateWaiting
	live0.command = &TransportCommand{CommandID: "next-wait", SelectionRevision: seek.SelectionRevision,
		Action: TransportActionPause, IssuedAt: f.now.Add(time.Minute).Format(time.RFC3339Nano)}
	if isStallSeekLocked(live0, &stale) {
		t.Fatal("a stall seek from an earlier wait counted as this wait's")
	}
	live0.room, live0.command = savedRoom, savedCommand

	// Once the room resumes, its play is the member's command, even when the
	// clock has not moved since the wait began.
	live := f.s.rooms[f.repo.room.ID]
	f.member("ann").waitingCommand = &seek
	if got := f.s.waitingCommandForLocked(live, "ann-session"); got.CommandID != live.command.CommandID || got.Action != TransportActionPlay {
		t.Fatalf("after the resume, waiting command = %+v, want the room's play", got)
	}

	// A reconnect during a later wait gets that wait's command, not this seek.
	live.room.PlaybackState = RoomPlaybackStateWaiting
	live.command = &TransportCommand{CommandID: "later", SelectionRevision: seek.SelectionRevision,
		Action: TransportActionPause, IssuedAt: f.now.Add(time.Minute).Format(time.RFC3339Nano)}
	if got := f.s.waitingCommandForLocked(live, "ann-session"); got.CommandID != "later" {
		t.Fatalf("waiting command = %+v, want the current wait's", got)
	}
}

// The room starts advancing when members run a play, so the anchor is taken at
// the command's execute_at and every command carries that position.
func TestPlayAndResumeAnchorTheRoomAtExecution(t *testing.T) {
	f := newBufferingRoom(t, "guest")
	f.member("guest").lastPingMS = 1200
	position := f.expected()
	f.hostRequest(TransportRequest{Action: TransportActionPause, PositionSeconds: &position})
	f.now = f.now.Add(5 * time.Second)
	f.hostRequest(TransportRequest{Action: TransportActionPlay})
	assertAnchoredAtExecution := func(what string) {
		t.Helper()
		command := lastTransport(t, f.conns["guest"])
		executeAt, err := time.Parse(time.RFC3339Nano, command.ExecuteAt)
		if err != nil {
			t.Fatal(err)
		}
		if !f.repo.room.AnchorUpdatedAt.Equal(executeAt) {
			t.Fatalf("%s anchored at %v, want its execute_at %v", what, f.repo.room.AnchorUpdatedAt, executeAt)
		}
		for _, later := range []time.Duration{0, 3 * time.Second} {
			want := command.PositionSeconds + later.Seconds()
			if got := expectedPosition(f.repo.room, executeAt.Add(later)); got != want {
				t.Fatalf("%s: room at execute_at+%v = %v, want %v", what, later, got, want)
			}
		}
	}
	assertAnchoredAtExecution("play")

	// A seek's barrier resumes the same way.
	f.now = f.now.Add(10 * time.Second)
	target := 500.0
	f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: &target})
	f.now = f.now.Add(2 * time.Second)
	f.resumeAll()
	assertAnchoredAtExecution("resume")

	// The host seeks again while still paused for the seek before. The request
	// can arrive before the scheduled play runs, or just after when it left the
	// host earlier. Either way the room should play at the new target.
	target = 530
	for _, arrival := range []time.Duration{-time.Millisecond, 200 * time.Millisecond} {
		f.now = f.repo.room.AnchorUpdatedAt.Add(arrival)
		f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: &target, IsPaused: true})
		f.now = f.now.Add(2 * time.Second)
		f.resumeAll()
		if command := lastTransport(t, f.conns["guest"]); command.Action != TransportActionPlay || command.PositionSeconds != target {
			t.Fatalf("seek arriving %v from the play resumed with %+v, want play at %v", arrival, command, target)
		}
		target += 30
	}

	// Long after the room's play, a host whose stream re-attaches is paused
	// until its own sync runs, so its seek is no pause for the room either.
	f.now = f.now.Add(10 * time.Second)
	f.s.syncMemberToRoomLocked(f.s.rooms[f.repo.room.ID], "host-session")
	f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: &target, IsPaused: true})
	f.now = f.now.Add(2 * time.Second)
	f.resumeAll()

	// tvOS pauses the room to scrub and resumes with an unpaused seek, which
	// can arrive before the pause has run.
	f.hostRequest(TransportRequest{Action: TransportActionPause})
	f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: &target})
	f.now = f.now.Add(2 * time.Second)
	f.resumeAll()
}

func TestReportNamingItsCommandWaitsForAnUndeliveredRoomCommand(t *testing.T) {
	f := newBufferingRoom(t, "guest")
	f.now = f.now.Add(10 * time.Second)
	f.hostRequest(TransportRequest{Action: TransportActionPlay})
	play := lastTransport(t, f.conns["host"])
	f.now = f.now.Add(10 * time.Second)
	position := f.expected()
	f.hostRequest(TransportRequest{Action: TransportActionPause, PositionSeconds: &position})
	// As if the pause came from another server and was not yet forwarded here.
	host := f.member("host")
	host.lastCommandID, host.lastSentCommandID, host.lastSentPaused = play.CommandID, play.CommandID, false
	host.settleUntil = time.Time{}
	f.now = f.now.Add(500 * time.Millisecond)
	f.stateReport("host", StateReport{SessionID: "host-session", CommandID: play.CommandID, PositionSeconds: position + 0.5})
	if f.repo.room.PlaybackState != RoomPlaybackStatePaused {
		t.Fatalf("a report from before an undelivered pause resumed the room: %s", f.repo.room.PlaybackState)
	}
}

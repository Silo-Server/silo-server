package watchtogether

import (
	"errors"
	"testing"
	"time"
)

func countdownFixture(t *testing.T, legacy bool) (*Service, *liveRoom, *Registration, *Registration, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	r := baseRoom(now)
	r.SelectedFileID = new(9)
	s, _, host, guest := stagedServiceForTest(t, now, r, "next")
	t.Cleanup(s.Close)
	s.files = nil
	s.now = func() time.Time { return now }
	h := registrationFor(r.ID, 7, "host", host)
	g := registrationFor(r.ID, 8, "guest", guest)
	live := s.rooms[r.ID]
	for key, m := range live.members {
		m.sessionID = "previous" + key
		m.preparation = !legacy || m.userID == 7
		m.partyFeatures = true
	}
	s.mu.Lock()
	members := s.buildSnapshotLocked(live, 7, "host").Members
	if err := s.finishEpisodeLocked(t.Context(), live, successor{checked: true, revision: r.SelectionRevision, fileID: *r.SelectedFileID, members: members, choice: &ResolvedSelection{ContentID: "next", FileID: new(10)}}); err != nil {
		t.Fatal(err)
	}
	if live.room.SelectionRevision != 2 || *live.room.SelectedContentID != "next" {
		t.Fatalf("successor not selected: %+v", live.room)
	}
	return s, live, h, g, &now
}

func TestCountdownHoldsPreparedPlayersUntilOneScheduledStart(t *testing.T) {
	s, live, h, g, now := countdownFixture(t, false)
	if live.UpNext == nil || live.room.PlaybackState != RoomPlaybackStateWaiting || live.UpNext.StartsAt.Sub(*now) != 10*time.Second {
		t.Fatal("expected a default countdown")
	}
	start := live.UpNext.StartsAt
	for _, reg := range []*Registration{h, g} {
		m := live.members[reg.memberKey]
		if m.sessionID != "" || m.isReady {
			t.Fatal("new episode inherited readiness")
		}
		m.sessionID = reg.memberKey
		m.isReady = true
	}
	if _, err := s.HandleTransportRequestForConnection(t.Context(), h, 7, "host", TransportRequest{Action: TransportActionPlay}); !errors.Is(err, ErrTransportNotAllowed) {
		t.Fatalf("ungated play: %v", err)
	}
	if _, err := s.HandlePartyControl(t.Context(), g, 8, "guest", PartyControl{Type: "advance_action", TransitionID: live.UpNext.TransitionID, Action: "play_now"}); !errors.Is(err, ErrRoomForbidden) {
		t.Fatal(err)
	}
	if err := s.reconcileRoom(t.Context(), live.room.ID); err != nil || live.command != nil {
		t.Fatalf("early play %v", err)
	}
	*now = start.Add(-s.highestPingLocked(live))
	if err := s.reconcileRoom(t.Context(), live.room.ID); err != nil {
		t.Fatal(err)
	}
	if live.command == nil || live.command.Action != TransportActionPlay || live.command.ExecuteAt != start.Format(time.RFC3339Nano) || live.UpNext != nil {
		t.Fatalf("unexpected release: %+v", live.command)
	}
	id := live.command.CommandID
	if err := s.reconcileRoom(t.Context(), live.room.ID); err != nil || live.command.CommandID != id || live.room.SelectionRevision != 2 {
		t.Fatalf("duplicate release: %v", err)
	}
}

func TestGuestControlsAndAttributedRoomSeek(t *testing.T) {
	now := time.Now().UTC()
	r := baseRoom(now)
	s, _, host, guest := stagedServiceForTest(t, now, r, "next")
	t.Cleanup(s.Close)
	h, g := registrationFor(r.ID, 7, "host", host), registrationFor(r.ID, 8, "guest", guest)
	for key, m := range s.rooms[r.ID].members {
		m.partyFeatures = true
		m.sessionID = key
	}
	grant := PartyControl{Type: "party_options", GuestControlPolicy: GuestControlPolicyGuestPlayPause, GuestsCanSeek: true}
	if _, err := s.HandlePartyControl(t.Context(), g, 8, "guest", grant); !errors.Is(err, ErrRoomForbidden) {
		t.Fatal(err)
	}
	if _, err := s.HandlePartyControl(t.Context(), h, 7, "host", grant); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Snapshot(t.Context(), r.ID, 8, "guest"); err != nil || !got.SelfCanSeek || got.SelfCanManageRoom {
		t.Fatalf("bad guest grant %+v", got)
	}
	seek := TransportRequest{Action: TransportActionSeek, PositionSeconds: new(55.0), Intent: "skip_intro"}
	if _, err := s.HandleTransportRequestForConnection(t.Context(), g, 8, "guest", seek); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, p := range host.payloads {
		if p["type"] == "room_activity" && p["action"] == "skip_intro" && p["actor_name"] == "Guest" {
			count++
		}
	}
	for _, p := range guest.payloads {
		if p["type"] == "room_activity" {
			t.Fatal("echoed own activity")
		}
	}
	if count != 1 {
		t.Fatalf("host got %d notices", count)
	}
	if _, err := s.UpdatePolicy(t.Context(), r.ID, 7, "host", GuestControlPolicyGuestPlayPause); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandleTransportRequestForConnection(t.Context(), g, 8, "guest", seek); !errors.Is(err, ErrTransportNotAllowed) {
		t.Fatal("legacy policy retained seek grant")
	}
}

func TestLimitedGuestCannotRepositionByPausing(t *testing.T) {
	now := time.Now().UTC()
	r := baseRoom(now)
	r.GuestControlPolicy = GuestControlPolicyGuestPlayPause
	s, _, _, guest := stagedServiceForTest(t, now, r, "next")
	t.Cleanup(s.Close)
	reg := registrationFor(r.ID, 8, "guest", guest)
	s.rooms[r.ID].members[reg.memberKey].sessionID = "guest"
	got, err := s.HandleTransportRequestForConnection(t.Context(), reg, 8, "guest", TransportRequest{Action: TransportActionPause, PositionSeconds: new(990.0)})
	if err == nil && got.AnchorPositionSeconds > 100 {
		t.Fatalf("guest with no seek grant paused at %.2f from 20s", got.AnchorPositionSeconds)
	}
}
func TestOnlyTheHostCanStopACountdownByWithdrawingPreparation(t *testing.T) {
	s, live, h, g, _ := countdownFixture(t, false)
	transition := live.UpNext.TransitionID
	withdraw := PartyControl{Type: "party_features"}
	if _, err := s.HandlePartyControl(t.Context(), g, 8, "guest", withdraw); err != nil {
		t.Fatal(err)
	}
	if live.UpNext == nil || live.UpNext.TransitionID != transition || live.room.Phase != RoomPhasePlaying {
		t.Fatal("guest stopped the countdown")
	}
	if got := s.buildSnapshotLocked(live, 8, "guest"); got.Phase != RoomPhaseLobby || got.PreparationPending {
		t.Fatal("the guest who cannot prepare should see the compatibility lobby")
	}
	if _, err := s.HandlePartyControl(t.Context(), h, 7, "host", withdraw); err != nil {
		t.Fatal(err)
	}
	if live.UpNext != nil || live.room.Phase != RoomPhaseLobby {
		t.Fatal("host could not fall back to a manual start")
	}
}

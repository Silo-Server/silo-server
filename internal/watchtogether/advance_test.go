package watchtogether

import (
	"context"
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

func TestCountdownWaitsForUnattachedGuestButRequiresHost(t *testing.T) {
	for _, which := range []string{"host", "guest"} {
		t.Run(which, func(t *testing.T) {
			s, l, h, g, now := countdownFixture(t, false)
			reg := h
			if which == "host" {
				reg = g
			}
			l.members[reg.memberKey].sessionID = "ready"
			l.members[reg.memberKey].isReady = true
			*now = l.UpNext.StartsAt
			if err := s.reconcileRoom(t.Context(), l.room.ID); err != nil {
				t.Fatal(err)
			}
			if n := l.advanceSnapshot(); n == nil || n.ReadyCount != 1 || n.ParticipantCount != 2 {
				t.Fatalf("premature release: %+v", n)
			}
			*now = now.Add(3 * time.Second)
			if err := s.reconcileRoom(t.Context(), l.room.ID); err != nil {
				t.Fatal(err)
			}
			if which == "host" {
				if l.room.Phase != RoomPhaseLobby || l.UpNext != nil {
					t.Fatal("played without host")
				}
			} else if l.room.PlaybackState != RoomPlaybackStatePlaying || !l.members[g.memberKey].ignoreWait {
				t.Fatal("late guest held room")
			}
		})
	}
}
func TestAdvanceCancelAndLegacyRoomStayStaged(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		s, l, h, _, _ := countdownFixture(t, legacy)
		if !legacy {
			msg := PartyControl{Type: "advance_action", Action: "cancel", TransitionID: l.UpNext.TransitionID}
			if _, err := s.HandlePartyControl(t.Context(), h, 7, "host", msg); err != nil {
				t.Fatal(err)
			}
			if _, err := s.HandlePartyControl(t.Context(), h, 7, "host", msg); !errors.Is(err, ErrRoomStateConflict) {
				t.Fatalf("stale cancel %v", err)
			}
		}
		if l.room.Phase != RoomPhaseLobby || l.UpNext != nil || l.ResumePositionSeconds != 0 || *l.room.SelectedContentID != "next" {
			t.Fatal("lost staged episode")
		}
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

func TestStopResumeUsesSharedTimeAndSingleSelectionPG(t *testing.T) {
	repo := NewRepository(selectionPG(t))
	now := time.Now().UTC().Truncate(time.Microsecond)
	r := baseRoom(now)
	r.SelectedFileID = new(7)
	if _, err := repo.CreateRoom(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	s := newServiceForTest(now, &stubRepo{room: r}, nil, nil, nil)
	s.repo = repo
	t.Cleanup(s.Close)
	reg, _, err := s.Connect(t.Context(), r.ID, 7, "host", new(recordingConn))
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := s.StopPlaybackOnce(t.Context(), r.ID, 7, "host")
	if err != nil || stopped.ResumePositionSeconds != 20 {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	msg := PartyControl{Type: "party_start", Resume: true}
	if _, err = s.HandlePartyControl(t.Context(), reg, 7, "host", msg); err != nil {
		t.Fatal(err)
	}
	if _, err = s.HandlePartyControl(t.Context(), reg, 7, "host", msg); !errors.Is(err, ErrRoomStateConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	row, err := repo.GetRoomByID(context.Background(), r.ID)
	if err != nil || row.AnchorPositionSeconds != 20 || row.SelectionRevision != stopped.SelectionRevision+1 {
		t.Fatalf("start: %+v %v", row, err)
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
func TestJoiningBeforeNegotiationHoldsThePlayer(t *testing.T) {
	s, live, _, _, _ := countdownFixture(t, false)
	conn := new(recordingConn)
	reg, got, err := s.Connect(t.Context(), live.room.ID, 8, "guest", conn)
	if err != nil || got.Phase != RoomPhaseLobby || !got.PreparationPending || got.UpNext != nil {
		t.Fatalf("expected a provisional lobby on reconnect: %+v, %v", got, err)
	}
	if _, err := s.HandlePartyControl(t.Context(), reg, 8, "guest", PartyControl{Type: "party_features", Preparation: true}); err != nil {
		t.Fatal(err)
	}
	if len(conn.payloads) == 0 {
		t.Fatal("missing snapshot after negotiation")
	}
	negotiated, ok := conn.payloads[len(conn.payloads)-1]["room"].(Snapshot)
	if !ok || negotiated.Phase != RoomPhasePlaying || negotiated.PreparationPending || negotiated.UpNext == nil {
		t.Fatalf("countdown lost after negotiation: %+v", negotiated)
	}
}
func TestLaterPauseDoesNotExtendCancelWindow(t *testing.T) {
	s, live, h, _, now := countdownFixture(t, false)
	transition := live.UpNext.TransitionID
	*now = live.UpNext.StartsAt
	for k, m := range live.members {
		m.sessionID = k
		m.isReady = true
	}
	if err := s.reconcileRoom(t.Context(), live.room.ID); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(3 * time.Minute)
	if _, err := s.HandleTransportRequestForConnection(t.Context(), h, 7, "host", TransportRequest{Action: TransportActionPause}); err != nil {
		t.Fatal(err)
	}
	_, err := s.HandlePartyControl(t.Context(), h, 7, "host", PartyControl{Type: "advance_action", Action: "cancel", TransitionID: transition})
	if !errors.Is(err, ErrRoomStateConflict) {
		t.Fatalf("room after a stale cancellation: phase %s, err=%v", live.room.Phase, err)
	}
}
func TestSeekIntoLastSecondsWaitsForActualPlayback(t *testing.T) {
	f := newItemEndRoom(t, 100, 90, false)
	s := f.s
	reg := registrationFor(f.repo.room.ID, 7, "host", f.host)
	if _, err := s.HandleTransportRequestForConnection(t.Context(), reg, 7, "host", TransportRequest{Action: TransportActionSeek, PositionSeconds: new(98.2)}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.phase() != RoomPhasePlaying {
		t.Fatalf("98.2s seek before execution immediately took room to %s", f.phase())
	}
}

func TestHostAtEndCanFinishWithPausedReport(t *testing.T) {
	f := newItemEndRoom(t, 100, 90, false)
	s := f.s
	reg := registrationFor(f.repo.room.ID, 7, "host", f.host)
	// Pause with a room command, then resume through native media controls.
	if _, err := s.HandleTransportRequestForConnection(t.Context(), reg, 7, "host", TransportRequest{Action: TransportActionPause}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(5 * time.Second)
	resumed, err := s.HandleStateReportForConnection(t.Context(), reg, 7, "host", StateReport{SessionID: "host-session", PositionSeconds: 90})
	if err != nil || resumed.IsPaused {
		t.Fatalf("native resume was not accepted: %+v, %v", resumed, err)
	}
	f.now = f.now.Add(10 * time.Second)
	if _, err := s.HandleStateReportForConnection(t.Context(), reg, 7, "host", StateReport{SessionID: "host-session", PositionSeconds: 100, IsPaused: true}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(3 * time.Second)
	f.reconcile(t)
	if f.phase() != RoomPhaseLobby {
		t.Fatalf("room remained at %v with %v after natural host end report", f.phase(), f.repo.room.PlaybackState)
	}
}
func TestPreparationNeedsTheCorrectPosition(t *testing.T) {
	s, live, h, _, _ := countdownFixture(t, false)
	m := live.members[h.memberKey]
	m.sessionID = "pending"
	s.syncMemberToRoomLocked(live, m.sessionID)
	if _, err := s.HandleReadyForConnection(t.Context(), h, 7, "host", StateReport{SessionID: "pending", PositionSeconds: 79, IsPaused: true, CommandID: m.waitingCommand.CommandID}); err != nil {
		t.Fatal(err)
	}
	if m.isReady {
		t.Fatal("viewer 79s ahead of target acknowledged preparation")
	}
}
func TestRejoiningHostCannotRestartCountdown(t *testing.T) {
	s, live, h, _, _ := countdownFixture(t, false)
	s.Disconnect(h, false)
	if _, _, err := s.Connect(t.Context(), live.room.ID, 7, "host", new(recordingConn)); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRoom(t.Context(), live.room.ID); err != nil {
		t.Fatal(err)
	}
	if live.UpNext != nil {
		t.Fatal("host reconnect before reconciliation left automatic countdown running")
	}
}

func TestNaturalEndRechecksUncheckedOrStaleSuccessor(t *testing.T) {
	now := time.Now().UTC()
	room := baseRoom(now)
	room.SelectedFileID = new(9)
	s, _, _, _ := stagedServiceForTest(t, now, room, "next")
	t.Cleanup(s.Close)
	live := s.rooms[room.ID]
	for _, candidate := range []successor{{}, {checked: true, fileID: 9, revision: room.SelectionRevision}} {
		s.mu.Lock()
		if err := s.finishEpisodeLocked(t.Context(), live, candidate); err != nil {
			t.Fatal(err)
		}
		if live.room.Phase != RoomPhasePlaying || live.room.SelectionRevision != room.SelectionRevision {
			t.Fatal("an unverified result ended the selection")
		}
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

func TestHostOptionsStayIndependentAcrossRoomsPG(t *testing.T) {
	f := newRoomClusterFixture(t)
	ctx := t.Context()
	// The other device has just saved manual advancement. The open room
	// should update only the setting explicitly changed by its host.
	if _, err := f.repo.pool.Exec(ctx, "INSERT INTO watch_party_host_options VALUES(7,'host',false,false)"); err != nil {
		t.Fatal(err)
	}
	set := func(msg PartyControl) {
		t.Helper()
		msg.Type = "party_options"
		if _, err := f.host.HandlePartyControl(ctx, f.hostReg, 7, "host", msg); err != nil {
			t.Fatal(err)
		}
	}
	check := func(auto, seek bool) {
		t.Helper()
		var a, g bool
		err := f.repo.pool.QueryRow(ctx, "SELECT auto_advance, guests_can_seek FROM watch_party_host_options WHERE user_id=7 AND profile_id='host'").Scan(&a, &g)
		if err != nil || a != auto || g != seek {
			t.Fatalf("saved auto=%v seek=%v, want %v %v: %v", a, g, auto, seek, err)
		}
	}
	set(PartyControl{GuestControlPolicy: GuestControlPolicyGuestPlayPause, GuestsCanSeek: true})
	check(false, true)
	if _, err := f.repo.pool.Exec(ctx, "UPDATE watch_party_host_options SET guests_can_seek=false"); err != nil {
		t.Fatal(err)
	}
	set(PartyControl{AutoAdvance: new(true)})
	check(true, false)
	set(PartyControl{GuestControlPolicy: GuestControlPolicyGuestPlayPause, GuestsCanSeek: true})
	check(true, true)
	if _, err := f.host.UpdatePolicy(ctx, f.roomID, 7, "host", GuestControlPolicyGuestPlayPause); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	if _, err := f.host.UpdatePolicyAndRemember(ctx, f.roomID, 7, "host", GuestControlPolicyGuestPlayPause, true); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	snap, err := f.guest.Snapshot(ctx, f.roomID, 8, "guest")
	if err != nil || !snap.SelfCanSeek {
		t.Fatalf("guest did not receive explicit grant: %v", err)
	}
}

func TestPreparationRollbackStagesTheNextEpisode(t *testing.T) {
	t.Setenv("SILO_WATCH_PARTY_PREPARATION", "false")
	_, live, _, _, _ := countdownFixture(t, false)
	if live.UpNext != nil || live.room.Phase != RoomPhaseLobby {
		t.Fatal("preparation was disabled but a countdown began")
	}
}

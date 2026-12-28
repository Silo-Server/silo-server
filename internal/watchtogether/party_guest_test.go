package watchtogether

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const testGuestID = "3f0c2a52-6f7c-4f0e-9d0e-0a4b1c2d3e4f"

var testGuestProfile = playback.PartyGuestProfileID(testGuestID)

func (f *bufferingRoom) addPartyGuest() {
	conn := new(recordingConn)
	f.conns[testGuestProfile] = conn
	f.s.rooms[f.repo.room.ID].members[guestMemberKey(testGuestID)] = &memberState{
		profileID: testGuestProfile, displayName: "Alex", sessionID: testGuestProfile + "-session", connection: conn,
	}
}

// A guest watches along. Whatever their player reports, nobody waits for it and
// the party's position stays the host's, also while the host has no player
// attached and the guest is the only one who has.
func TestPartyGuestNeverHoldsOrMovesTheRoom(t *testing.T) {
	states := map[string]func(*bufferingRoom){
		"playing": func(*bufferingRoom) {},
		"paused": func(f *bufferingRoom) {
			f.hostRequest(TransportRequest{Action: TransportActionPause, PositionSeconds: new(100.0)})
		},
		"waiting": func(f *bufferingRoom) {
			f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: new(500.0)})
		},
	}
	actions := map[string]func(*bufferingRoom){
		"ready":        func(f *bufferingRoom) { f.ready(testGuestProfile, 900) },
		"buffering":    func(f *bufferingRoom) { f.buffer(testGuestProfile) },
		"state_report": func(f *bufferingRoom) { f.report(testGuestProfile, 900) },
		"paused_report": func(f *bufferingRoom) {
			f.stateReport(testGuestProfile, StateReport{SessionID: testGuestProfile + "-session", PositionSeconds: 900, IsPaused: true})
		},
		"disconnect": func(f *bufferingRoom) { f.s.Disconnect(f.reg(testGuestProfile), false) },
	}
	for state, enter := range states {
		for _, hostAttached := range []bool{true, false} {
			for action, act := range actions {
				name := state + "/host_attached/" + action
				if !hostAttached {
					name = state + "/host_unattached/" + action
				}
				t.Run(name, func(t *testing.T) {
					f := newBufferingRoom(t)
					f.addPartyGuest()
					enter(f)
					if !hostAttached {
						f.member("host").sessionID = ""
					}
					before := f.s.rooms[f.repo.room.ID].room
					act(f)
					if after := f.s.rooms[f.repo.room.ID].room; after != before {
						t.Fatalf("guest changed the room:\n%+v\n%+v", before, after)
					}
				})
			}
		}
	}
}

// A guest's stream starts with everyone's and is often ready just after the
// room resumes. The guest's player says the party went on without them only when
// they then stall.
func TestPartyGuestWhoStartsWithTheRoomIsNotBehind(t *testing.T) {
	f := newBufferingRoom(t)
	f.addPartyGuest()
	f.member(testGuestProfile).sessionID = ""
	f.hostRequest(TransportRequest{Action: TransportActionSeek, PositionSeconds: new(0.0)})
	session := &roomPlaybackSession{ProfileID: testGuestProfile}
	if _, err := f.s.attachSessionForConnection(t.Context(), f.reg(testGuestProfile), 0, testGuestProfile, testGuestProfile+"-session",
		session, &models.MediaFile{ContentID: *f.repo.room.SelectedContentID}); err != nil {
		t.Fatal(err)
	}
	f.ready("host", 0)
	if f.repo.room.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatalf("room is %s, want playing", f.repo.room.PlaybackState)
	}
	behind := func() bool {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		snapshot := f.s.guestSnapshotLocked(f.s.rooms[f.repo.room.ID], testGuestProfile)
		self := slices.IndexFunc(snapshot.Members, func(m GuestMemberSummary) bool { return m.IsSelf })
		return snapshot.SelfIgnoreWait || snapshot.Members[self].IsBuffering
	}
	if behind() {
		t.Fatal("a guest who is still loading is told the party went on without them")
	}
	f.buffer(testGuestProfile)
	if !behind() {
		t.Fatal("a guest who stalls is not told that the party plays on")
	}
}

// A guest who is ready is no reason to run the room without its host.
func TestReadyPartyGuestDoesNotSkipAStalledHost(t *testing.T) {
	f := newBufferingRoom(t)
	f.addPartyGuest()
	f.buffer("host")
	f.ready(testGuestProfile, 100)
	f.now = f.now.Add(waitingResumeDeadline + time.Second)
	f.s.handleWaitingDeadline(f.repo.room.ID, f.s.rooms[f.repo.room.ID].waitingEpoch)
	if f.repo.room.PlaybackState != RoomPlaybackStateWaiting || f.member("host").ignoreWait {
		t.Fatalf("room ran on without its host: %s", f.repo.room.PlaybackState)
	}
}

func TestPartyGuestCannotControlPlayback(t *testing.T) {
	f := newBufferingRoom(t)
	f.addPartyGuest()
	live := f.s.rooms[f.repo.room.ID]
	live.room.GuestControlPolicy = GuestControlPolicyGuestPlayPause
	live.GuestsCanSeek = true
	for _, action := range []TransportAction{TransportActionPause, TransportActionPlay, TransportActionSeek} {
		_, err := f.s.HandleTransportRequestForConnection(t.Context(), f.reg(testGuestProfile), 0, testGuestProfile, TransportRequest{Action: action, PositionSeconds: new(5.0)})
		if !errors.Is(err, ErrTransportNotAllowed) {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

// The next episode starts by itself although the guest's player never prepared
// it, and is chosen for the members who have an account.
func TestPartyGuestDoesNotStopTheNextEpisode(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	room := baseRoom(now)
	room.SelectedFileID = new(9)
	s, _, _, _ := stagedServiceForTest(t, now, room, "next")
	t.Cleanup(s.Close)
	s.files = nil
	live := s.rooms[room.ID]
	for key, member := range live.members {
		member.sessionID, member.preparation, member.partyFeatures = "previous"+key, true, true
	}
	guestConn := new(recordingConn)
	live.members[guestMemberKey(testGuestID)] = &memberState{profileID: testGuestProfile, sessionID: "guest-session", connection: guestConn, ignoreWait: true}
	s.mu.Lock()
	viewers := accountMembers(s.buildSnapshotLocked(live, 7, "host").Members)
	if err := s.finishEpisodeLocked(t.Context(), live, successor{checked: true, revision: room.SelectionRevision, fileID: 9, members: viewers, choice: &ResolvedSelection{ContentID: "next", FileID: new(10)}}); err != nil {
		t.Fatal(err)
	}
	if live.UpNext == nil || live.room.SelectionRevision != 2 || live.room.PlaybackState != RoomPlaybackStateWaiting {
		t.Fatalf("no countdown to the next episode: %+v", live.room)
	}
	if len(viewers) != 2 || slices.Contains(live.Audience, guestMemberKey(testGuestID)) {
		t.Fatalf("guest counted as a viewer: %+v %v", viewers, live.Audience)
	}
}

// A guest learns what the party does and who is there, not which room, account,
// title or file it is.
func TestGuestSnapshotNamesNothingPrivate(t *testing.T) {
	f := newBufferingRoom(t, "second-profile")
	f.addPartyGuest()
	live := f.s.rooms[f.repo.room.ID]
	live.room.HostUserID, live.room.SelectedFileID, live.room.SelectedLibraryID = 7, new(987654), new(876543)
	live.UpNext = &UpNext{TransitionID: "transition", StartsAt: f.now}
	f.member("second-profile").userID = 765432
	f.member("host").displayName, f.member("second-profile").displayName = "Sam", "Kim"
	f.member("host").loginSessionID = "host-login"

	f.s.mu.Lock()
	raw, err := json.Marshal(f.s.guestSnapshotLocked(live, testGuestProfile))
	f.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Members []map[string]any `json:"members"`
	}
	var fields map[string]any
	if err := errors.Join(json.Unmarshal(raw, &snapshot), json.Unmarshal(raw, &fields)); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	want := []string{"anchor_position_seconds", "anchor_updated_at", "attached_session_id", "can_start", "generation", "host_connected",
		"host_name", "is_paused", "members", "phase", "playback_state", "room_id", "selection_revision", "self_ignore_wait", "up_next"}
	if !slices.Equal(keys, want) {
		t.Fatalf("fields %v, want %v", keys, want)
	}
	memberKeys := map[string]bool{"display_name": true, "is_host": true, "is_self": true, "is_guest": true, "is_ready": true, "is_buffering": true}
	for _, member := range snapshot.Members {
		for key := range member {
			if !memberKeys[key] {
				t.Errorf("member field %q", key)
			}
		}
	}
	if len(snapshot.Members) != 3 {
		t.Fatalf("members %+v", snapshot.Members)
	}
	for _, private := range []string{"ROOM1234", "TOKEN1234", "movie-1", "second-profile", "host-session", "host-login", "987654", "876543", "765432", "transition"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("snapshot has %q: %s", private, raw)
		}
	}
}

// Members see the guest under an identity of their own. Clients key members by
// user and profile ID.
func TestMembersSeeThePartyGuest(t *testing.T) {
	f := newBufferingRoom(t)
	alone, err := f.s.Snapshot(t.Context(), f.repo.room.ID, 7, "host")
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(alone); strings.Contains(string(raw), "is_guest") {
		t.Fatalf("party without guests changed: %s", raw)
	}
	f.addPartyGuest()
	snapshot, err := f.s.Snapshot(t.Context(), f.repo.room.ID, 7, "host")
	if err != nil {
		t.Fatal(err)
	}
	guest := memberSummary(t, snapshot, testGuestProfile)
	if !guest.IsGuest || guest.UserID != 0 || guest.DisplayName != "Alex" || guest.IsSyncing {
		t.Fatalf("guest %+v", guest)
	}
}

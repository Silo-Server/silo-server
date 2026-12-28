package watchtogether

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// bufferingRoom is a playing room with a host and guests, each attached to a
// playback session, driven by a clock the test advances.
type bufferingRoom struct {
	t     *testing.T
	s     *Service
	repo  *stubRepo
	now   time.Time
	conns map[string]*recordingConn
}

func newBufferingRoom(t *testing.T, guests ...string) *bufferingRoom {
	t.Helper()
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	room := baseRoom(now)
	room.AnchorUpdatedAt = now
	room.AnchorPositionSeconds = 100
	f := &bufferingRoom{t: t, repo: &stubRepo{room: room}, now: now, conns: make(map[string]*recordingConn)}
	f.s = newServiceForTest(now, f.repo, &stubSessions{}, &stubFiles{}, nil)
	f.s.now = func() time.Time { return f.now }
	t.Cleanup(f.s.Close)
	live := f.s.rooms[room.ID]
	add := func(userID int, profileID string) {
		conn := new(recordingConn)
		f.conns[profileID] = conn
		live.members[buildMemberKey(userID, profileID)] = &memberState{
			userID: userID, profileID: profileID, sessionID: profileID + "-session", connection: conn, isReady: true,
		}
	}
	add(7, "host")
	for i, guest := range guests {
		add(8+i, guest)
	}
	return f
}

func (f *bufferingRoom) userID(profileID string) int {
	return f.member(profileID).userID
}

func (f *bufferingRoom) member(profileID string) *memberState {
	for _, member := range f.s.rooms[f.repo.room.ID].members {
		if member.profileID == profileID {
			return member
		}
	}
	f.t.Fatalf("no member %q", profileID)
	return nil
}

func (f *bufferingRoom) reg(profileID string) *Registration {
	return registrationFor(f.repo.room.ID, f.userID(profileID), profileID, f.conns[profileID])
}

func (f *bufferingRoom) expected() float64 {
	return expectedPosition(f.repo.room, f.now)
}

func expectedAtExecution(t *testing.T, room Room, command TransportCommand) float64 {
	t.Helper()
	executeAt, err := time.Parse(time.RFC3339Nano, command.ExecuteAt)
	if err != nil {
		t.Fatalf("command %s execute_at %q: %v", command.CommandID, command.ExecuteAt, err)
	}
	return expectedPosition(room, executeAt)
}

func (f *bufferingRoom) buffer(profileID string) Snapshot {
	f.t.Helper()
	snapshot, err := f.s.HandleBufferingForConnection(f.t.Context(), f.reg(profileID), f.userID(profileID), profileID, StateReport{
		SessionID: profileID + "-session", PositionSeconds: f.expected(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return snapshot
}

func (f *bufferingRoom) ready(profileID string, position float64) Snapshot {
	f.t.Helper()
	snapshot, err := f.s.HandleReadyForConnection(f.t.Context(), f.reg(profileID), f.userID(profileID), profileID, StateReport{
		SessionID: profileID + "-session", PositionSeconds: position,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return snapshot
}

// hostRequest sends the host's transport request and fails the test on error.
func (f *bufferingRoom) hostRequest(request TransportRequest) {
	f.t.Helper()
	if _, err := f.s.HandleTransportRequestForConnection(f.t.Context(), f.reg("host"), 7, "host", request); err != nil {
		f.t.Fatal(err)
	}
}

func (f *bufferingRoom) report(profileID string, position float64) Snapshot {
	f.t.Helper()
	snapshot, err := f.s.HandleStateReportForConnection(f.t.Context(), f.reg(profileID), f.userID(profileID), profileID, StateReport{
		SessionID: profileID + "-session", PositionSeconds: position,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return snapshot
}

// stateReport sends the member's full state report and fails the test on
// error.
func (f *bufferingRoom) stateReport(profileID string, report StateReport) {
	f.t.Helper()
	if _, err := f.s.HandleStateReportForConnection(f.t.Context(), f.reg(profileID), f.userID(profileID), profileID, report); err != nil {
		f.t.Fatal(err)
	}
}

// resumeAll acknowledges the current barrier for every member.
func (f *bufferingRoom) resumeAll() {
	f.t.Helper()
	position := f.repo.room.AnchorPositionSeconds
	for _, member := range f.s.rooms[f.repo.room.ID].members {
		f.ready(member.profileID, position)
	}
	if f.repo.room.PlaybackState != RoomPlaybackStatePlaying {
		f.t.Fatalf("room did not resume: %s", f.repo.room.PlaybackState)
	}
}

func memberSummary(t *testing.T, snapshot Snapshot, profileID string) MemberSummary {
	t.Helper()
	for _, member := range snapshot.Members {
		if member.ProfileID == profileID {
			return member
		}
	}
	t.Fatalf("snapshot has no member %q", profileID)
	return MemberSummary{}
}

func TestRoomWaitsForAViewerOncePerStallCooldown(t *testing.T) {
	f := newBufferingRoom(t, "guest")
	if snapshot := f.buffer("guest"); snapshot.PlaybackState != RoomPlaybackStateWaiting {
		t.Fatalf("first stall did not pause the room: %+v", snapshot)
	}
	f.resumeAll()

	f.now = f.now.Add(2 * time.Minute)
	generation := f.repo.room.Generation
	snapshot := f.buffer("guest")
	if snapshot.PlaybackState != RoomPlaybackStatePlaying || f.repo.room.Generation != generation {
		t.Fatalf("repeat stall paused the room again: %+v", snapshot)
	}
	if guest := memberSummary(t, snapshot, "guest"); !guest.IsBuffering || guest.IsSyncing {
		t.Fatalf("stalled guest status = %+v", guest)
	}
	if !f.member("guest").ignoreWait {
		t.Fatal("stalled guest is not catching up")
	}

	// Recovery keeps the cooldown: the next stall still does not pause.
	f.ready("guest", f.expected())
	f.now = f.now.Add(time.Minute)
	if snapshot := f.buffer("guest"); snapshot.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatalf("stall after recovery paused the room: %+v", snapshot)
	}

	// Five stall-free minutes restore one wait.
	f.ready("guest", f.expected())
	f.now = f.now.Add(memberStallCooldown)
	if snapshot := f.buffer("guest"); snapshot.PlaybackState != RoomPlaybackStateWaiting {
		t.Fatalf("stall after the cooldown did not pause the room: %+v", snapshot)
	}
}

// Stall cooldowns and buffering spacing live in the shared runtime, so a
// viewer cannot pause the room again by reaching another API server.
func TestStallHistoryIsSharedAcrossNodesPG(t *testing.T) {
	f := newRoomClusterFixture(t)
	// Advance like a running cluster: each node's reconciler renews the leases
	// of the sockets it holds.
	advance := func(d time.Duration) {
		t.Helper()
		for step := 10 * time.Second; d > 0; d -= step {
			f.now = f.now.Add(min(step, d))
			for _, node := range []*Service{f.host, f.guest} {
				if err := node.reconcileRoom(t.Context(), f.roomID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// The fixture's guest joined a playing room, which starts its cooldown.
	advance(memberStallCooldown)
	snapshot, err := f.guest.HandleBufferingForConnection(t.Context(), f.guestReg, 8, "guest", StateReport{SessionID: "guest-session", PositionSeconds: 20})
	if err != nil || snapshot.PlaybackState != RoomPlaybackStateWaiting {
		t.Fatalf("first stall did not pause the room: %+v %v", snapshot, err)
	}
	if _, err = f.host.HandleReadyForConnection(t.Context(), f.hostReg, 7, "host", StateReport{SessionID: "host-session", PositionSeconds: snapshot.AnchorPositionSeconds}); err != nil {
		t.Fatal(err)
	}
	if snapshot, err = f.guest.HandleReadyForConnection(t.Context(), f.guestReg, 8, "guest", StateReport{SessionID: "guest-session", PositionSeconds: snapshot.AnchorPositionSeconds}); err != nil || snapshot.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatalf("room did not resume: %+v %v", snapshot, err)
	}

	advance(bufferingWaitSpacing / 2)
	snapshot, err = f.host.HandleBufferingForConnection(t.Context(), f.hostReg, 7, "host", StateReport{SessionID: "host-session", PositionSeconds: 30})
	if err != nil || snapshot.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatalf("another node ignored the buffering spacing: %+v %v", snapshot, err)
	}

	advance(bufferingWaitSpacing)
	f.host.sessions = &stubSessions{session: &playback.Session{UserID: 8, ProfileID: "guest", MediaFileID: 1}}
	reg, _, err := f.host.Connect(t.Context(), f.roomID, 8, "guest", new(recordingConn), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.host.AttachSessionForConnection(t.Context(), reg, 8, "guest", "guest-session"); err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.host.HandleBufferingForConnection(t.Context(), reg, 8, "guest", StateReport{SessionID: "guest-session", PositionSeconds: 90})
	if err != nil || snapshot.PlaybackState != RoomPlaybackStatePlaying {
		t.Fatalf("reconnecting through another node reset the stall cooldown: %+v %v", snapshot, err)
	}
}

// With nobody ready, running the room would only skip content. A lone viewer
// is waited for past the deadline, and reconnecting finds the room where they
// stalled.
func TestLoneViewerIsWaitedForPastTheDeadline(t *testing.T) {
	f := newBufferingRoom(t)
	f.s.sessions = &stubSessions{session: &playback.Session{UserID: 7, ProfileID: "host", MediaFileID: 1}}
	f.s.files = &stubFiles{file: &models.MediaFile{ContentID: "movie-1"}}
	f.buffer("host")
	f.now = f.now.Add(waitingResumeDeadline + time.Second)
	f.s.handleWaitingDeadline(f.repo.room.ID, f.s.rooms[f.repo.room.ID].waitingEpoch)
	if f.repo.room.PlaybackState != RoomPlaybackStateWaiting || f.member("host").ignoreWait {
		t.Fatalf("deadline ran the room without its only viewer: state=%s", f.repo.room.PlaybackState)
	}

	f.s.Disconnect(f.reg("host"), false)
	conn := new(recordingConn)
	reg, _, err := f.s.Connect(t.Context(), f.repo.room.ID, 7, "host", conn, "")
	if err != nil {
		t.Fatal(err)
	}
	f.conns["host"] = conn
	if _, err = f.s.AttachSessionForConnection(t.Context(), reg, 7, "host", "host-session"); err != nil {
		t.Fatal(err)
	}
	if command := lastTransport(t, conn); command.PlaybackState != RoomPlaybackStateWaiting || command.PositionSeconds != 100 {
		t.Fatalf("reconnected lone viewer target = %+v, want the waiting anchor 100", command)
	}
	f.now = f.now.Add(20 * time.Second)
	if snapshot := f.ready("host", 100); snapshot.PlaybackState != RoomPlaybackStatePlaying || f.repo.room.AnchorPositionSeconds != 100 {
		t.Fatalf("lone viewer's recovery moved the room: %+v", snapshot)
	}
}

package watchtogether

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type filesByID map[int]*models.MediaFile

func (f filesByID) GetByID(_ context.Context, id int) (*models.MediaFile, error) {
	file := f[id]
	if file == nil {
		return nil, errors.New("missing file")
	}
	cp := *file
	return &cp, nil
}

type itemEndRoom struct {
	s        *Service
	repo     *stubRepo
	sessions *stubSessions
	files    filesByID
	host     *recordingConn
	now      time.Time
}

// newItemEndRoom plays file 42 of the given duration with the host attached,
// anchored at the given position.
func newItemEndRoom(t *testing.T, duration int, anchor float64, paused bool) *itemEndRoom {
	t.Helper()
	now := time.Date(2026, 4, 9, 12, 0, 20, 0, time.UTC)
	room := baseRoom(now)
	room.AnchorPositionSeconds, room.IsPaused, room.AnchorUpdatedAt = anchor, paused, now
	if paused {
		room.PlaybackState = RoomPlaybackStatePaused
	}
	f := &itemEndRoom{
		repo:     &stubRepo{room: room},
		sessions: &stubSessions{session: &playback.Session{ID: "host-session", UserID: 7, ProfileID: "host", MediaFileID: 42}},
		files:    filesByID{42: {ID: 42, ContentID: "movie-1", Duration: duration}},
		host:     new(recordingConn),
		now:      now,
	}
	f.s = newServiceForTest(now, f.repo, f.sessions, nil, nil)
	f.s.files = f.files
	f.s.now = func() time.Time { return f.now }
	t.Cleanup(f.s.Close)
	f.s.rooms[room.ID].members[buildMemberKey(7, "host")] = &memberState{
		userID: 7, profileID: "host", sessionID: "host-session", connection: f.host, isReady: true,
	}
	return f
}

func (f *itemEndRoom) reconcile(t *testing.T) {
	t.Helper()
	if err := f.s.reconcileRoom(t.Context(), f.repo.room.ID); err != nil {
		t.Fatal(err)
	}
}

func (f *itemEndRoom) phase() RoomPhase { return f.repo.room.Phase }

func TestPlayingRoomReturnsToTheLobbyOnceItsClockReachesTheEnd(t *testing.T) {
	f := newItemEndRoom(t, 100, 90, false)
	f.now = f.now.Add(5 * time.Second)
	f.reconcile(t)
	if f.phase() != RoomPhasePlaying {
		t.Fatalf("room at 95s of 100s left playing: %s", f.phase())
	}
	f.now = f.now.Add(4 * time.Second)
	f.reconcile(t)
	if f.phase() != RoomPhasePlaying {
		t.Fatal("the clock cut the last second off a playing episode")
	}
	f.now = f.now.Add(2 * time.Second)
	f.reconcile(t)
	if f.phase() != RoomPhaseLobby {
		t.Fatal("expected the lobby after the last frame")
	}
}

func TestAnotherServerFinishesTheItemForEveryonePG(t *testing.T) {
	f := newRoomClusterFixture(t)
	for _, s := range []*Service{f.host, f.guest} {
		s.files = &stubFiles{file: &models.MediaFile{ContentID: "movie-1", Duration: 100}}
	}
	// The host's report at the end paused the room there.
	if _, err := f.repo.pool.Exec(t.Context(), `UPDATE watch_together_rooms SET anchor_position_seconds=100,
 is_paused=true, playback_state='paused', anchor_updated_at=$2 WHERE id=$1`, f.roomID, f.now); err != nil {
		t.Fatal(err)
	}
	// The guest's server finishes the item; the host's repairs from the row.
	for _, s := range []*Service{f.guest, f.host} {
		if err := s.reconcileRoom(t.Context(), f.roomID); err != nil {
			t.Fatal(err)
		}
	}
	room, err := f.repo.GetRoomByID(t.Context(), f.roomID)
	if err != nil || room.Phase != RoomPhaseLobby || room.SelectedContentID == nil || room.SelectionRevision != 2 || room.Generation != 2 {
		t.Fatalf("finished room = %+v, %v; want one stop to the staged lobby", room, err)
	}
	for name, conn := range map[string]*recordingConn{"host": f.hostConn, "guest": f.guestConn} {
		var sawLobby bool
		for _, payload := range conn.payloads {
			if snapshot, ok := payload["room"].(Snapshot); ok && snapshot.Phase == RoomPhaseLobby {
				sawLobby = true
			}
		}
		if !sawLobby {
			t.Fatalf("%s was not sent the lobby", name)
		}
	}
}

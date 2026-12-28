package watchtogether

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A socket renewal re-syncs the member to the room. The room's last command,
// resent after that sync, would be applied on top of it, projected from when
// it first ran.
func TestReconnectSyncSupersedesTheRoomCommand(t *testing.T) {
	now := time.Now().UTC()
	repo := &stubRepo{room: baseRoom(now)}
	s := newServiceForTest(now, repo, &stubSessions{session: &playback.Session{UserID: 8, ProfileID: "guest", MediaFileID: 1}}, &stubFiles{file: &models.MediaFile{ContentID: "movie-1"}}, nil)
	t.Cleanup(s.Close)
	live := s.rooms[repo.room.ID]
	live.command = &TransportCommand{
		CommandID: "room-play", SelectionRevision: repo.room.SelectionRevision,
		Action: TransportActionPlay, PlaybackState: RoomPlaybackStatePlaying,
		ExecuteAt: now.Add(-time.Minute).Format(time.RFC3339Nano), IssuedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
	}
	old := new(recordingConn)
	live.members[buildMemberKey(7, "host")] = &memberState{userID: 7, profileID: "host", sessionID: "host-session", connection: new(recordingConn), isReady: true, lastCommandID: "room-play"}
	live.members[buildMemberKey(8, "guest")] = &memberState{userID: 8, profileID: "guest", sessionID: "guest-session", connection: old, isReady: true, lastCommandID: "room-play"}

	s.Disconnect(registrationFor(repo.room.ID, 8, "guest", old), false)
	conn := new(recordingConn)
	reg, _, err := s.Connect(t.Context(), repo.room.ID, 8, "guest", conn, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AttachSessionForConnection(t.Context(), reg, 8, "guest", "guest-session"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRoom(t.Context(), repo.room.ID); err != nil {
		t.Fatal(err)
	}

	for _, payload := range conn.payloads {
		if command, ok := payload["command"].(TransportCommand); ok && command.CommandID == "room-play" {
			t.Fatal("the room's last command was resent after the reconnect sync")
		}
	}
	if command := lastTransport(t, conn); command.Action != TransportActionPlay || command.SessionID != "guest-session" {
		t.Fatalf("reconnect sync = %+v", command)
	}
}

type attemptLookup struct {
	record *playback.AttemptRecordV3
	err    error
}

func (a attemptLookup) GetAttempt(context.Context, string) (*playback.AttemptRecordV3, error) {
	return a.record, a.err
}

func TestAttachUsesDurablePlaybackOwnership(t *testing.T) {
	now := time.Now().UTC()
	s := newServiceForTest(now, &stubRepo{room: baseRoom(now)}, &stubSessions{}, &stubFiles{file: &models.MediaFile{ContentID: "movie-1"}}, nil)
	t.Cleanup(s.Close)
	reg, _, err := s.Connect(t.Context(), "room-1", 7, "host", new(recordingConn), "")
	if err != nil {
		t.Fatal(err)
	}
	record := &playback.AttemptRecordV3{SessionID: "remote-session", UserID: 7, ProfileID: "host", EffectiveMediaFileID: 1}
	s.SetPlaybackAttemptStore(attemptLookup{record: record})
	if _, err = s.AttachSessionForConnection(t.Context(), reg, 7, "host", record.SessionID); err != nil {
		t.Fatalf("durable session on another node: %v", err)
	}
	record.ProfileID = "someone-else"
	if _, err = s.AttachSessionForConnection(t.Context(), reg, 7, "host", record.SessionID); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("ownership bypass: %v", err)
	}
	record.ProfileID = "host"
	record.StoppedAt = &now
	if _, err = s.AttachSessionForConnection(t.Context(), reg, 7, "host", record.SessionID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("stopped session accepted: %v", err)
	}
}

package watchtogether

import (
	"context"
	"errors"
	"testing"
	"time"
)

func lobbyRoom(now time.Time) Room {
	room := baseRoom(now)
	room.Phase = RoomPhaseLobby
	room.PlaybackState = RoomPlaybackStateIdle
	room.SelectionRevision = 0
	room.SelectedContentID = nil
	room.IsPaused = true
	return room
}

func stagedServiceForTest(t *testing.T, now time.Time, room Room, contentID string) (*Service, *stubRepo, *recordingConn, *recordingConn) {
	t.Helper()
	repo := &stubRepo{room: room}
	service := newServiceForTest(now, repo, nil, nil, &stubSelectionResolver{resolved: &ResolvedSelection{ContentID: contentID, FileID: intPtr(7), LibraryID: intPtr(8)}})
	host := new(recordingConn)
	guest := new(recordingConn)
	service.rooms[room.ID].members[buildMemberKey(7, "host")] = &memberState{userID: 7, profileID: "host", displayName: "Host", connection: host}
	service.rooms[room.ID].members[buildMemberKey(8, "guest")] = &memberState{userID: 8, profileID: "guest", displayName: "Guest", connection: guest, lobbyReady: true}
	return service, repo, host, guest
}

func TestStageRefusals(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 20, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		mutate  func(*Room)
		user    int
		profile string
		want    error
	}{
		{name: "vote room", mutate: func(r *Room) { r.SelectionMode = RoomSelectionModeVote }, user: 7, profile: "host", want: ErrVoteRoomSelection},
		{name: "already playing", mutate: func(r *Room) { r.Phase = RoomPhasePlaying }, user: 7, profile: "host", want: ErrRoomNotInLobby},
		{name: "ended", mutate: func(r *Room) { r.Phase = RoomPhaseEnded }, user: 7, profile: "host", want: ErrRoomClosed},
		{name: "guest", mutate: func(*Room) {}, user: 8, profile: "guest", want: ErrRoomForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room := lobbyRoom(now)
			tc.mutate(&room)
			service, repo, host, _ := stagedServiceForTest(t, now, room, "movie-2")
			_, err := service.StageItem(context.Background(), repo.room.ID, tc.user, tc.profile, SelectItemInput{ContentID: "movie-2"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("StageItem() error = %v, want %v", err, tc.want)
			}
			if len(host.payloads) != 0 {
				t.Fatal("refused stage still broadcast")
			}
		})
	}
	room := lobbyRoom(now)
	service, repo, _, _ := stagedServiceForTest(t, now, room, "movie-2")
	if _, err := service.StageItem(context.Background(), repo.room.ID, 7, "host", SelectItemInput{ContentID: "  "}); !errors.Is(err, ErrInvalidSelection) {
		t.Fatalf("blank content: %v", err)
	}
}

func TestStartRefusals(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 20, 0, time.UTC)

	t.Run("nothing staged", func(t *testing.T) {
		service, repo, _, _ := stagedServiceForTest(t, now, lobbyRoom(now), "movie-2")
		if _, err := service.StartStagedOnce(context.Background(), repo.room.ID, 7, "host"); !errors.Is(err, ErrNoStagedSelection) {
			t.Fatalf("error = %v, want ErrNoStagedSelection", err)
		}
	})
	t.Run("guest", func(t *testing.T) {
		room := lobbyRoom(now)
		room.SelectedContentID = stringPtr("movie-2")
		service, repo, _, _ := stagedServiceForTest(t, now, room, "movie-2")
		if _, err := service.StartStagedOnce(context.Background(), repo.room.ID, 8, "guest"); !errors.Is(err, ErrRoomForbidden) {
			t.Fatalf("error = %v, want ErrRoomForbidden", err)
		}
	})
	t.Run("already playing is a no-op", func(t *testing.T) {
		service, repo, host, _ := stagedServiceForTest(t, now, baseRoom(now), "movie-1")
		snapshot, err := service.StartStagedOnce(context.Background(), repo.room.ID, 7, "host")
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if snapshot.SelectionRevision != 1 || snapshot.Generation != 1 || len(host.payloads) != 0 {
			t.Fatalf("double press restarted playback: %+v (%d payloads)", snapshot, len(host.payloads))
		}
	})
}

func TestSelectionModeSwitchRefusals(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 20, 0, time.UTC)
	t.Run("while playing", func(t *testing.T) {
		service, repo, _, _ := stagedServiceForTest(t, now, baseRoom(now), "movie-1")
		if _, err := service.UpdateSelectionMode(context.Background(), repo.room.ID, 7, "host", RoomSelectionModeVote); !errors.Is(err, ErrRoomNotInLobby) {
			t.Fatalf("error = %v, want ErrRoomNotInLobby", err)
		}
	})
	t.Run("guest", func(t *testing.T) {
		service, repo, _, _ := stagedServiceForTest(t, now, lobbyRoom(now), "movie-1")
		if _, err := service.UpdateSelectionMode(context.Background(), repo.room.ID, 8, "guest", RoomSelectionModeVote); !errors.Is(err, ErrRoomForbidden) {
			t.Fatalf("error = %v, want ErrRoomForbidden", err)
		}
	})
	t.Run("bad mode", func(t *testing.T) {
		service, repo, _, _ := stagedServiceForTest(t, now, lobbyRoom(now), "movie-1")
		if _, err := service.UpdateSelectionMode(context.Background(), repo.room.ID, 7, "host", RoomSelectionMode("dice")); !errors.Is(err, ErrInvalidSelection) {
			t.Fatalf("error = %v, want ErrInvalidSelection", err)
		}
	})
}

func TestStopPlaybackRefusals(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 20, 0, time.UTC)
	t.Run("guest", func(t *testing.T) {
		service, repo, _, _ := stagedServiceForTest(t, now, baseRoom(now), "movie-1")
		if _, err := service.StopPlaybackOnce(context.Background(), repo.room.ID, 8, "guest"); !errors.Is(err, ErrRoomForbidden) {
			t.Fatalf("error = %v, want ErrRoomForbidden", err)
		}
	})
	t.Run("lobby is a no-op", func(t *testing.T) {
		room := lobbyRoom(now)
		room.SelectedContentID = stringPtr("movie-2")
		service, repo, host, _ := stagedServiceForTest(t, now, room, "movie-2")
		snapshot, err := service.StopPlaybackOnce(context.Background(), repo.room.ID, 7, "host")
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if snapshot.Phase != RoomPhaseLobby || snapshot.Generation != room.Generation || len(host.payloads) != 0 {
			t.Fatalf("stop disturbed a lobby: %+v (%d payloads)", snapshot, len(host.payloads))
		}
	})
	t.Run("ended", func(t *testing.T) {
		room := baseRoom(now)
		room.Phase = RoomPhaseEnded
		service, repo, _, _ := stagedServiceForTest(t, now, room, "movie-1")
		if _, err := service.StopPlaybackOnce(context.Background(), repo.room.ID, 7, "host"); !errors.Is(err, ErrRoomClosed) {
			t.Fatalf("error = %v, want ErrRoomClosed", err)
		}
	})
}

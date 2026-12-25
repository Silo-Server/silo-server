package watchtogether

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func selectionPG(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "selection_" + uuid.NewString()
	ident := pgx.Identifier{schema}.Sanitize()
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+ident); err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = schema
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET search_path TO "+ident)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+ident+" CASCADE")
		admin.Close()
	})
	_, err = pool.Exec(t.Context(), `CREATE TABLE watch_together_rooms (
 id text PRIMARY KEY, code text, join_token text, host_user_id integer, host_profile_id text,
 phase text, playback_state text, resume_on_ready boolean, selection_mode text, selection_revision bigint,
 selected_content_id text, selected_file_id integer, selected_library_id integer, guest_control_policy text,
 anchor_position_seconds double precision, is_paused boolean, anchor_updated_at timestamptz,
 generation bigint, created_at timestamptz, closed_at timestamptz)`)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/sql/20260920170519_watch_together_runtime.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, ok := strings.Cut(string(migration), "-- +goose Down")
	if !ok {
		t.Fatal("runtime migration has no down boundary")
	}
	if _, err = pool.Exec(t.Context(), up); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(t.Context(), `CREATE TABLE user_profiles(user_id int,id text,PRIMARY KEY(user_id,id));
		INSERT INTO user_profiles VALUES (7,'host'),(8,'guest'),(7,'kid');
		CREATE TABLE watch_party_host_options(user_id integer, profile_id text, auto_advance boolean, guests_can_seek boolean, PRIMARY KEY (user_id,profile_id))`); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestStartStagedOncePG(t *testing.T) {
	pool := selectionPG(t)
	repo := NewRepository(pool)
	now := time.Now().UTC()
	room := baseRoom(now)
	room.Phase = RoomPhaseLobby
	room.PlaybackState = RoomPlaybackStateIdle
	room.SelectionRevision = 0
	room.SelectedContentID = nil
	if _, err := repo.CreateRoom(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, &stubSelectionResolver{resolved: &ResolvedSelection{ContentID: "movie", FileID: new(7), LibraryID: new(8)}})
	s.repo = repo
	t.Cleanup(s.Close)
	conn := new(recordingConn)
	reg, _, err := s.Connect(t.Context(), room.ID, 7, "host", conn, "")
	if err != nil {
		t.Fatal(err)
	}
	hostReady := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.rooms[room.ID].members[reg.memberKey].lobbyReady
	}

	if _, err := s.StartStagedOnce(t.Context(), room.ID, 7, "host"); !errors.Is(err, ErrNoStagedSelection) {
		t.Fatalf("empty lobby start: %v", err)
	}
	staged, err := s.StageItem(t.Context(), room.ID, 7, "host", SelectItemInput{ContentID: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	if staged.Phase != RoomPhaseLobby || staged.SelectionRevision != 0 || staged.Generation != room.Generation+1 {
		t.Fatalf("stage: %+v", staged)
	}
	if _, err := s.HandleLobbyReadyForConnection(t.Context(), reg, 7, "host", true); err != nil || !hostReady() {
		t.Fatalf("lobby ready: %v ready=%v", err, hostReady())
	}
	started, err := s.StartStagedOnce(t.Context(), room.ID, 7, "host")
	if err != nil {
		t.Fatal(err)
	}
	if started.Phase != RoomPhasePlaying || started.PlaybackState != RoomPlaybackStateWaiting || started.SelectionRevision != 1 || started.Generation != staged.Generation+1 || hostReady() || started.SelectedFileID == nil || *started.SelectedFileID != 7 {
		t.Fatalf("start: %+v ready=%v", started, hostReady())
	}
	again, err := s.StartStagedOnce(t.Context(), room.ID, 7, "host")
	if err != nil || again.Generation != started.Generation || again.SelectionRevision != started.SelectionRevision {
		t.Fatalf("double start: %+v %v", again, err)
	}
	if _, err := s.StartStagedOnce(t.Context(), room.ID, 8, "guest"); !errors.Is(err, ErrRoomForbidden) {
		t.Fatalf("guest start: %v", err)
	}
	if _, err := s.StageItem(t.Context(), room.ID, 7, "host", SelectItemInput{ContentID: "movie"}); !errors.Is(err, ErrRoomNotInLobby) {
		t.Fatalf("stage while playing: %v", err)
	}
}

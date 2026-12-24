package watchtogether

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func historyPG(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := selectionPG(t)
	migration, err := os.ReadFile("../../migrations/sql/20261214033100_watch_party_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, ok := strings.Cut(string(migration), "-- +goose Down")
	if !ok {
		t.Fatal("no down migration")
	}
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE users (id int PRIMARY KEY);
		INSERT INTO users VALUES (7), (8);
		CREATE TABLE media_items (content_id text PRIMARY KEY, episode_labels text);
		CREATE TABLE episodes (content_id text PRIMARY KEY, series_id text, season_number int, episode_number int,
		    file_season_number int, file_episode_number int, unlisted boolean DEFAULT false, metadata_source text);
		CREATE TABLE episode_libraries (episode_id text);
		CREATE TABLE media_files (id int PRIMARY KEY, content_id text, episode_id text, duration bigint DEFAULT 120,
		    multi_episode_start int, multi_episode_end int, missing_since timestamptz, media_folder_id int DEFAULT 3,
		    presentation_part_index int, presentation_part_total int, resolution text);
		INSERT INTO media_items VALUES ('series',NULL);
		INSERT INTO episodes(content_id, series_id, season_number, episode_number) VALUES
		    ('intro','series',0,1),('first','series',1,1),('second','series',1,2),
		    ('third','series',2,1),('fourth','series',2,2),('sixth','series',2,4);
		INSERT INTO media_files(id, episode_id, multi_episode_start, multi_episode_end) VALUES
		    (10,'first',1,2), (11,'third',NULL,NULL), (12,'fourth',NULL,NULL),
		    (13,'sixth',NULL,NULL), (14,'intro',NULL,NULL);
	`+up)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

type historyScopes struct{}

func (historyScopes) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID}, nil
}

func checkpointStoppedHistory(t *testing.T, pool *pgxpool.Pool, s *Service, room Room, runtime roomRuntime, finished bool) {
	ctx := t.Context()
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	op := &roomOperation{tx: tx, itemFinished: finished}
	if err := s.checkpointHistory(context.WithValue(ctx, roomOperationKey{}, op), room, runtime, lobbyRoom(s.now()), roomRuntime{}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSharedHistoryTracksRealViewersAcrossRoomsPG(t *testing.T) {
	pool := historyPG(t)
	ctx := t.Context()
	now := time.Now().UTC()
	room := baseRoom(now)
	room.SelectedContentID, room.SelectedFileID = new("first"), new(10)
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, nil)
	t.Cleanup(s.Close)
	s.repo = NewRepository(pool)
	s.SetHistoryScopeResolver(historyScopes{})
	s.now = func() time.Time { return now }
	members := []MemberSummary{{UserID: 7, ProfileID: "host", Connected: true}, {UserID: 8, ProfileID: "guest", Connected: true}}
	runtime := roomRuntime{SelectionRevision: 1, Members: map[string]runtimeMember{
		"7:host":  {UserID: 7, ProfileID: "host", Connected: true, SessionID: "player-1", PlayedInRoom: true},
		"8:guest": {UserID: 8, ProfileID: "guest", Connected: true, SessionID: "player-2"},
		"7:kid":   {UserID: 7, ProfileID: "kid", Connected: true},
	}}
	assertPick := func(user int, profile, want string, seconds float64) {
		t.Helper()
		got, err := s.SharedHistory(ctx, user, profile, members, catalog.AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && len(got) == 0 {
			return
		}
		if len(got) != 1 || got[0].ContentID != want || got[0].Position != seconds {
			t.Fatalf("%s saw %+v; want %q at %v", profile, got, want, seconds)
		}
	}
	checkpointStoppedHistory(t, pool, s, room, runtime, false)
	assertPick(7, "host", "", 0)
	guest := runtime.Members["8:guest"]
	guest.PlayedInRoom = true
	runtime.Members["8:guest"] = guest
	checkpointStoppedHistory(t, pool, s, room, runtime, false)
	assertPick(7, "host", "first", 20)
	assertPick(8, "guest", "first", 20)
	assertPick(7, "kid", "", 0)
	room.ID = "next-room"
	if seconds, err := s.sharedResume(ctx, room, members); err != nil || seconds != 20 {
		t.Fatalf("resume = %v, %v", seconds, err)
	}
	room.SelectedFileID = new(11)
	if seconds, err := s.sharedResume(ctx, room, members); err != nil || seconds != 0 {
		t.Fatalf("mismatched timeline = %v, %v", seconds, err)
	}
	room.SelectedFileID = new(10)
	// A catalog rematch can reassign the same file to a different episode.
	if _, err := pool.Exec(ctx, "UPDATE media_files SET episode_id='third' WHERE id=10"); err != nil {
		t.Fatal(err)
	}
	if seconds, err := s.sharedResume(ctx, room, members); err != nil || seconds != 0 {
		t.Errorf("rematched source = %v, %v", seconds, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_files SET episode_id='first' WHERE id=10"); err != nil {
		t.Fatal(err)
	}
	if err := s.HideTogether(ctx, 7, "host", "first", true); err != nil {
		t.Fatal(err)
	}
	assertPick(7, "host", "", 0)
	assertPick(8, "guest", "first", 20)
	if err := s.HideTogether(ctx, 7, "host", "first", false); err != nil {
		t.Fatal(err)
	}
	assertPick(7, "host", "first", 20)
	if err := s.HideTogether(ctx, 7, "host", "first", true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Second)
	room.AnchorPositionSeconds, room.AnchorUpdatedAt = 6, now
	checkpointStoppedHistory(t, pool, s, room, runtime, false)
	assertPick(7, "host", "first", 6)
	now = now.Add(114 * time.Second)
	checkpointStoppedHistory(t, pool, s, room, runtime, true)
	assertPick(7, "host", "third", 0)
	// The host continues the same series with a different guest. Staging a
	// replay in the original group should still offer the beginning.
	runtime.Members["7:kid"] = runtimeMember{UserID: 7, ProfileID: "kid", SessionID: "player-3", Connected: true, PlayedInRoom: true}
	delete(runtime.Members, "8:guest")
	now = now.Add(time.Second)
	room.AnchorPositionSeconds, room.AnchorUpdatedAt = 33, now
	checkpointStoppedHistory(t, pool, s, room, runtime, false)
	assertPick(7, "host", "third", 0)
	if seconds, err := s.sharedResume(ctx, room, members); err != nil || seconds != 0 {
		t.Errorf("offered another group's private position = %v, %v", seconds, err)
	}
	assertPick(7, "kid", "first", 33)
	if err := s.HideTogether(ctx, 7, "host", "third", true); err != nil {
		t.Fatal(err)
	}
	assertPick(7, "host", "", 0)
	seedRecentFinales(t, pool, historyGroup(members), now.Add(time.Minute))
	assertPick(8, "guest", "third", 0)
}

// A page of more recent finales without a successor must leave room for
// the older, playable episode on the same group's shelf.
func seedRecentFinales(t *testing.T, pool *pgxpool.Pool, group []byte, at time.Time) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `WITH shows AS (
		INSERT INTO media_items(content_id) SELECT 'show-'||n FROM generate_series(1,50) n RETURNING content_id
	), finales AS (
		INSERT INTO episodes(content_id,series_id,season_number,episode_number)
		SELECT content_id||'-finale',content_id,1,1 FROM shows RETURNING content_id,series_id
	)
	INSERT INTO watch_together_history(user_id,profile_id,unit_id,group_key,content_id,file_id,duration_seconds,position_seconds,completed,updated_at)
	SELECT 8,'guest',series_id,$1,content_id,42,120,120,true,$2 FROM finales`, group, at); err != nil {
		t.Fatal(err)
	}
}

func TestPartySuccessorsRespectGapsAndLibraryScopePG(t *testing.T) {
	pool := historyPG(t)
	ctx := t.Context()
	repo := catalog.NewEpisodeRepository(pool)
	anchors := map[string]int{"first": 10, "third": 11, "fourth": 12, "intro": 14}
	got, err := repo.SuccessorsAfterFiles(ctx, anchors, catalog.AccessFilter{})
	if err != nil || len(got) != 2 || got["first"] != "third" || got["third"] != "fourth" {
		t.Fatalf("successors %v err %v", got, err)
	}
	got, err = repo.SuccessorsAfterFiles(ctx, anchors, catalog.AccessFilter{AllowedLibraryIDs: []int{4}})
	if err != nil || len(got) != 0 {
		t.Fatalf("out of scope successors %v err %v", got, err)
	}
	// In display order, a video spanning S02E02 and S02E05 cannot fill
	// the missing S02E03. Never skip the gap to S02E04.
	if _, err = pool.Exec(ctx, `
		INSERT INTO episodes(content_id, series_id, season_number, episode_number, file_episode_number)
		  VALUES ('later','series',2,5,3);
		UPDATE media_files SET multi_episode_start=2, multi_episode_end=3 WHERE id=12`); err != nil {
		t.Fatal(err)
	}
	got, err = repo.SuccessorsAfterFiles(ctx, anchors, catalog.AccessFilter{})
	if err != nil || got["fourth"] != "" {
		t.Errorf("skipped a gap after a reordered video: %v %v", got, err)
	}
	if _, err = pool.Exec(ctx, "UPDATE media_files SET missing_since=now() WHERE id=11"); err != nil {
		t.Fatal(err)
	}
	got, err = repo.SuccessorsAfterFiles(ctx, anchors, catalog.AccessFilter{})
	if err != nil || got["first"] != "" {
		t.Fatalf("skipped a missing episode: %v %v", got, err)
	}
}

func TestPrivateResumeBelongsToHostUntilPlayback(t *testing.T) {
	now := time.Now().UTC()
	room := lobbyRoom(now)
	room.SelectedContentID = new("chosen")
	s, _, host, guest := stagedServiceForTest(t, now, room, "chosen")
	t.Cleanup(s.Close)
	live := s.rooms[room.ID]
	live.ResumePositionSeconds = 54
	if got := s.buildSnapshotLocked(live, 8, "guest").ResumePositionSeconds; got != 0 {
		t.Errorf("guest saw host's private resume point in the room read: %v", got)
	}
	if got := s.buildSnapshotLocked(live, 7, "host").ResumePositionSeconds; got != 54 {
		t.Errorf("host lost their own resume point in the room read: %v", got)
	}
	s.runDispatches(s.prepareSnapshotDispatchesLocked(live))
	for conn, want := range map[*recordingConn]float64{host: 54, guest: 0} {
		if len(conn.payloads) != 1 {
			t.Fatalf("received %d room messages", len(conn.payloads))
		}
		snap, ok := conn.payloads[0]["room"].(Snapshot)
		if !ok || snap.ResumePositionSeconds != want {
			t.Errorf("socket role %v received resume %v, want %v", snap.SelfRole, snap.ResumePositionSeconds, want)
		}
	}
}

// Staging a title from a library that does not hold it still resumes where the
// group stopped. The resume lookup reads any catalog error as no saved place,
// so passing it the ignored library would lose the place silently.
func TestStagingFromAnotherLibraryKeepsTheGroupsPlacePG(t *testing.T) {
	now := time.Now().UTC()
	ctx := t.Context()
	pool := historyPG(t)
	room := lobbyRoom(now)
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, NewCatalogSelectionResolver(libraryRoomWatchDetail{}))
	t.Cleanup(s.Close)
	repo := NewRepository(pool)
	s.repo = repo
	s.SetHistoryScopeResolver(historyScopes{})
	if _, err := repo.CreateRoom(ctx, room); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Connect(ctx, room.ID, 7, "host", new(recordingConn)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(id,content_id) VALUES(7,'movie-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_together_history(user_id,profile_id,group_key,unit_id,content_id,file_id,duration_seconds,position_seconds,completed,updated_at) VALUES(7,'host',$1,'movie-1','movie-1',7,120,50,false,now())`, historyGroup([]MemberSummary{{UserID: 7, ProfileID: "host"}})); err != nil {
		t.Fatal(err)
	}
	got, err := s.StageItem(ctx, room.ID, 7, "host", SelectItemInput{ContentID: "movie-1", LibraryID: new(2)})
	if err != nil || got.ResumePositionSeconds != 50 {
		t.Fatalf("staged from another library: resume at %g, error = %v; want 50", got.ResumePositionSeconds, err)
	}
}

type unavailablePartyCleanup struct{ *Repository }

func (unavailablePartyCleanup) RemoveHistoryItems(context.Context, int, string, []string, time.Time) error {
	return context.DeadlineExceeded
}

// A committed SQLite removal stays hidden even while its delivery is
// pending in PostgreSQL. The other viewer can still recover their copy.
func TestPendingSQLiteRemovalCannotResurfacePG(t *testing.T) {
	ctx := t.Context()
	pool := historyPG(t)
	repo := NewRepository(pool)
	provider := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()})).WithPartyCleanup(ctx, unavailablePartyCleanup{repo})
	t.Cleanup(func() { _ = provider.Close() })
	repo.SetExternalProfiles(provider)
	for _, member := range []MemberSummary{{UserID: 7, ProfileID: "host"}, {UserID: 7, ProfileID: "guest"}} {
		store, err := provider.ForUser(ctx, member.UserID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateProfile(ctx, userstore.Profile{ID: member.ProfileID, Name: member.ProfileID}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, "DELETE FROM user_profiles"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	room := baseRoom(now)
	room.SelectedContentID, room.SelectedFileID = new("first"), new(10)
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, nil)
	t.Cleanup(s.Close)
	s.repo = repo
	s.SetHistoryScopeResolver(historyScopes{})
	state := roomRuntime{SelectionRevision: 1, Members: map[string]runtimeMember{
		"7:host":  {UserID: 7, ProfileID: "host", Connected: true, SessionID: "player1", PlayedInRoom: true},
		"7:guest": {UserID: 7, ProfileID: "guest", Connected: true, SessionID: "player2", PlayedInRoom: true},
	}}
	checkpointStoppedHistory(t, pool, s, room, state, false)
	host, err := provider.ForUser(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.RemoveHistoryItems(ctx, "host", []string{"first"}, now); err != nil {
		t.Fatal(err)
	}
	if items, err := s.SharedHistory(ctx, 7, "host", nil, catalog.AccessFilter{}); err == nil || len(items) != 0 {
		t.Errorf("picker exposed a removed row: %v %v", items, err)
	}
	if pos, err := s.sharedResume(ctx, room, nil); err == nil || pos != 0 {
		t.Errorf("staging reused a cleared bookmark: %v %v", pos, err)
	}
	if items, err := s.SharedHistory(ctx, 7, "guest", nil, catalog.AccessFilter{}); err != nil || len(items) != 1 {
		t.Errorf("guest lost their copy: %v %v", items, err)
	}
}

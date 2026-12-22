package watchtogether

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

func TestPartyDismissalIsPrivateAndExpiresWithProgressPG(t *testing.T) {
	pool := historyPG(t)
	repo := NewRepository(pool)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	store := &memberStore{progress: map[string]userstore.WatchProgress{}}
	reader := NewMemberStateReader(&memberProvider{stores: map[int]*memberStore{7: store}}, nil, nil)
	s := newServiceForTest(now, &stubRepo{room: baseRoom(now)}, nil, nil, nil)
	t.Cleanup(s.Close)
	s.repo = repo
	s.SetHistoryScopeResolver(historyScopes{})
	hidden := func(profile string, want bool) {
		t.Helper()
		ids, err := s.HiddenPersonal(ctx, 7, profile, reader)
		if err != nil || slices.Contains(ids, "first") != want {
			t.Fatalf("%s hidden = %v, %v", profile, ids, err)
		}
	}
	if err := s.HidePersonal(ctx, 7, "host", "first", true); err != nil {
		t.Fatal(err)
	}
	hidden("host", true)
	hidden("other", false)
	store.progress["first"] = userstore.WatchProgress{MediaItemID: "first", UpdatedAtTime: now.Add(time.Second)}
	hidden("host", false)
	delete(store.progress, "first")
	if err := s.HidePersonal(ctx, 7, "host", "first", false); err != nil {
		t.Fatal(err)
	}
	hidden("host", false)
	if err := s.HidePersonal(ctx, 7, "host", "first", true); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM user_profiles WHERE user_id=7 AND id='host'`); err != nil {
		t.Fatal(err)
	}
	if err := repo.PurgeProfile(ctx, 7, "host"); err != nil {
		t.Fatal(err)
	}
	// A still-connected socket cannot recreate the deleted profile's data.
	_ = s.HidePersonal(ctx, 7, "host", "first", true)
	hidden("host", false)
}

type timedOutScopes struct{}

func (timedOutScopes) Resolve(context.Context, access.ResolveInput) (access.Scope, error) {
	return access.Scope{}, context.DeadlineExceeded
}

func TestVotingRoomSuggestsSuccessorOncePG(t *testing.T) {
	pool := historyPG(t)
	ctx := t.Context()
	now := time.Now().UTC()
	repo := NewRepository(pool)
	room := baseRoom(now)
	room.SelectedContentID, room.SelectedFileID = new("first"), new(10)
	room.SelectionMode = RoomSelectionModeVote
	room.AnchorPositionSeconds = 121
	if _, err := repo.CreateRoom(ctx, room); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		CREATE TABLE watch_together_suggestions(id text PRIMARY KEY,room_id text,suggester_user_id integer,suggester_profile_id text,content_id text,content_type text,title text,subtitle text,poster_url text,note text,vote_count integer,created_at timestamptz);
		CREATE TABLE watch_together_votes(suggestion_id text,voter_user_id integer,voter_profile_id text);
	`); err != nil {
		t.Fatal(err)
	}
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, NewCatalogSelectionResolver(variantRoomWatchDetail{detail: &catalog.WatchDetail{
		ContentID: "third", Type: "episode", Title: "Crossing", SeriesTitle: "Northlight", SeasonNumber: 2, EpisodeNumber: 1,
		Versions: []catalog.FileVersion{{FileID: 11}},
	}}))
	t.Cleanup(s.Close)
	s.repo = repo
	s.files = filesByID{10: {ID: 10, EpisodeID: "first", Duration: 120}}
	s.suggestions = NewSuggestionRepository(pool)
	s.SetHistoryScopeResolver(historyScopes{})
	if _, _, err := s.Connect(ctx, room.ID, 7, "host", new(recordingConn)); err != nil {
		t.Fatal(err)
	}
	// Losing a successor lookup must leave this selection available to
	// reconcile again when the catalog or viewer policy recovers.
	s.SetHistoryScopeResolver(timedOutScopes{})
	if err := s.reconcileRoom(ctx, room.ID); err != nil {
		t.Fatal(err)
	}
	if snap, err := s.Snapshot(ctx, room.ID, 7, "host"); err != nil || snap.Phase != RoomPhasePlaying || snap.SelectionRevision != room.SelectionRevision {
		t.Fatalf("lookup timeout consumed the selection: %+v, %v", snap, err)
	}
	s.SetHistoryScopeResolver(historyScopes{})
	for i := 0; i < 2; i++ {
		if i > 0 {
			if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET phase='playing', playback_state='playing', anchor_position_seconds=121, is_paused=false WHERE id=$1`, room.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Snapshot(ctx, room.ID, 7, "host"); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.reconcileRoom(ctx, room.ID); err != nil {
			t.Fatal(err)
		}
		snap, err := s.Snapshot(ctx, room.ID, 7, "host")
		if err != nil || snap.Phase != RoomPhaseLobby || snap.UpNext != nil {
			t.Fatalf("room bypassed voting: %+v, %v", snap, err)
		}
		picks, err := s.suggestions.ListSuggestions(ctx, room.ID, 7, "host")
		if err != nil || len(picks) != 1 || picks[0].ContentID != "third" || picks[0].VoteCount != 0 {
			t.Fatalf("successor suggestions = %+v, %v", picks, err)
		}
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

type scopedRoomVersions map[int][]catalog.FileVersion

func (v scopedRoomVersions) GetWatchDetail(_ context.Context, id string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	return &catalog.WatchDetail{ContentID: id, Type: "episode", Versions: v[filter.UserID]}, nil
}

// oneLibraryRoomVersions holds its titles in library 1 only.
type oneLibraryRoomVersions struct{ scopedRoomVersions }

func (v oneLibraryRoomVersions) GetWatchDetail(ctx context.Context, id string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	if id == "hidden" || filter.PresentationLibraryID != nil && *filter.PresentationLibraryID != 1 {
		return nil, catalog.ErrItemNotFound
	}
	return v.scopedRoomVersions.GetWatchDetail(ctx, id, filter)
}

func TestPartySuccessorChoosesCommonSourcePG(t *testing.T) {
	now := time.Now().UTC()
	room := baseRoom(now)
	room.SelectedContentID, room.SelectedFileID = new("first"), new(10)
	hd := catalog.FileVersion{FileID: 11, Resolution: "1080p"}
	ultra := catalog.FileVersion{FileID: 15, Resolution: "2160p"}
	other := catalog.FileVersion{FileID: 16, Resolution: "1080p", EditionKey: "directors_cut"}
	versions := scopedRoomVersions{7: {ultra, hd, other}, 8: {hd, other}}
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, NewCatalogSelectionResolver(versions))
	t.Cleanup(s.Close)
	s.repo = NewRepository(historyPG(t))
	s.files = filesByID{10: {ID: 10, EpisodeID: "first", Duration: 120}}
	s.SetHistoryScopeResolver(historyScopes{})
	guest := []MemberSummary{{UserID: 8, ProfileID: "guest"}}
	choice, _, err := s.nextEpisode(t.Context(), room, guest)
	if err != nil || choice == nil || choice.FileID == nil || *choice.FileID != hd.FileID {
		t.Errorf("expected common HD file, got %+v, %v", choice, err)
	}
	versions[8] = []catalog.FileVersion{other}
	choice, _, err = s.nextEpisode(t.Context(), room, guest)
	if err != nil || choice != nil {
		t.Errorf("unexpected switch to another edition: %+v, %v", choice, err)
	}
}

func TestStagingKeepsTheGroupsOriginalFilePG(t *testing.T) {
	now := time.Now().UTC()
	ctx := t.Context()
	pool := historyPG(t)
	room := lobbyRoom(now)
	repo := NewRepository(pool)
	if _, err := repo.CreateRoom(ctx, room); err != nil {
		t.Fatal(err)
	}
	hd := catalog.FileVersion{FileID: 10, Resolution: "1080p"}
	ultra := catalog.FileVersion{FileID: 15, Resolution: "2160p"}
	versions := scopedRoomVersions{7: {ultra, hd}, 8: {hd}}
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, NewCatalogSelectionResolver(oneLibraryRoomVersions{versions}))
	t.Cleanup(s.Close)
	s.repo = repo
	s.SetHistoryScopeResolver(historyScopes{})
	members := []MemberSummary{{UserID: 7, ProfileID: "host"}, {UserID: 8, ProfileID: "guest"}}
	for _, m := range members {
		if _, _, err := s.Connect(ctx, room.ID, m.UserID, m.ProfileID, new(recordingConn)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_together_history(user_id,profile_id,group_key,unit_id,content_id,file_id,duration_seconds,position_seconds,completed,updated_at) VALUES(7,'host',$1,'series','first',10,120,50,false,now())`, historyGroup(members)); err != nil {
		t.Fatal(err)
	}
	stage := func(file *int, wantID int, wantSeconds float64) {
		t.Helper()
		got, err := s.StageItem(ctx, room.ID, 7, "host", SelectItemInput{ContentID: "first", FileID: file})
		if err != nil || got.SelectedFileID == nil || *got.SelectedFileID != wantID || got.ResumePositionSeconds != wantSeconds {
			t.Fatalf("wanted file %d at %g, got %+v, %v", wantID, wantSeconds, got, err)
		}
	}
	stage(nil, 10, 50)
	// A library that does not hold the title must not lose the group's place.
	for _, library := range []int{1, 2} {
		got, err := s.StageItem(ctx, room.ID, 7, "host", SelectItemInput{ContentID: "first", LibraryID: &library})
		if err != nil || got.SelectedFileID == nil || *got.SelectedFileID != 10 || got.ResumePositionSeconds != 50 {
			t.Fatalf("staged from library %d: wanted file 10 at 50, got %+v, %v", library, got, err)
		}
	}
	if _, err := s.StageItem(ctx, room.ID, 7, "host", SelectItemInput{ContentID: "hidden"}); !errors.Is(err, ErrInvalidSelection) {
		t.Fatalf("staging a title the host cannot see: %v, want an invalid selection", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_together_history SET position_seconds=75 WHERE user_id=7`); err != nil {
		t.Fatal(err)
	}
	stage(nil, 10, 75)
	if _, err := pool.Exec(ctx, `DELETE FROM watch_together_history WHERE user_id=7`); err != nil {
		t.Fatal(err)
	}
	stage(new(10), 10, 0)
	stage(new(15), 15, 0)
	versions[8] = []catalog.FileVersion{ultra}
	stage(nil, 15, 0)
}

// The remove request starts while a checkpoint is still uncommitted. It
// must wait for that checkpoint and delete just the requesting viewer's row.
func TestPartyHistoryRemovalOrdersPendingCheckpointPG(t *testing.T) {
	pool := historyPG(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	room := baseRoom(now)
	room.SelectedContentID, room.SelectedFileID = new("first"), new(10)
	s := newServiceForTest(now, &stubRepo{room: room}, nil, nil, nil)
	t.Cleanup(s.Close)
	repo := NewRepository(pool)
	s.repo = repo
	s.SetHistoryScopeResolver(historyScopes{})
	state := roomRuntime{SelectionRevision: 1, Members: map[string]runtimeMember{
		"7:host":  {UserID: 7, ProfileID: "host", Connected: true, SessionID: "player1", PlayedInRoom: true},
		"8:guest": {UserID: 8, ProfileID: "guest", Connected: true, SessionID: "player2", PlayedInRoom: true},
	}}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := s.checkpointHistory(context.WithValue(ctx, roomOperationKey{}, &roomOperation{tx: tx}), room, state, lobbyRoom(now), roomRuntime{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- repo.RemoveHistoryItems(ctx, 7, "host", []string{"first"}, now) }()
	waitForHistoryWriter(t, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var kept string
	if err := pool.QueryRow(ctx, `SELECT string_agg(profile_id,',') FROM watch_together_history`).Scan(&kept); err != nil || kept != "guest" {
		t.Fatalf("retained=%q err=%v", kept, err)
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

func waitForHistoryWriter(t *testing.T, tx pgx.Tx, done <-chan error) {
	t.Helper()
	ctx := t.Context()
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		if err := tx.QueryRow(waitCtx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND locktype='advisory' AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("second write passed an uncommitted change: %v", err)
		default:
		}
	}
}

// Two sockets for one profile in different rooms can hide items at the
// same time. The second trim must see the first uncommitted insertion.
func TestConcurrentPersonalDismissalsPG(t *testing.T) {
	pool := historyPG(t)
	ctx := t.Context()
	now := time.Now().UTC()
	s := newServiceForTest(now, &stubRepo{}, nil, nil, nil)
	t.Cleanup(s.Close)
	s.repo = NewRepository(pool)
	if _, err := pool.Exec(ctx, `INSERT INTO watch_together_dismissals(user_id,profile_id,content_id,hidden_at)
        SELECT 7,'host','item-'||n,$1::timestamptz-n*interval '1 minute'
        FROM generate_series(1,199) n`, now); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	first := context.WithValue(ctx, roomOperationKey{}, &roomOperation{tx: tx})
	if err := s.HidePersonal(first, 7, "host", "first", true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.HidePersonal(ctx, 7, "host", "second", true) }()
	waitForHistoryWriter(t, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var total, newest, oldest int
	if err := pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE content_id IN ('first','second')),
        count(*) FILTER (WHERE content_id='item-199') FROM watch_together_dismissals
        WHERE user_id=7 AND profile_id='host'`).Scan(&total, &newest, &oldest); err != nil ||
		total != 200 || newest != 2 || oldest != 0 {
		t.Fatalf("total=%d new=%d oldest=%d, err=%v", total, newest, oldest, err)
	}
}

package metadata

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// When an order change makes two episodes trade numbers, each row takes the
// other's numbers and keeps its content ID, so a profile's watch progress and
// anything else holding the ID stay on the episode they were recorded for.
// The episodes' availability records trade keys with them and stay released,
// as Next Up reads them.
func TestApplyEpisodeRenumberDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	episodes := catalog.NewEpisodeRepository(pool)
	seasons := catalog.NewSeasonRepository(pool)

	series, tvdb, nonce := insertRenumberTestSeries(t, pool, 610_000_000, "Renumbered show")
	mustID := func(id string, ok bool) string {
		t.Helper()
		if !ok {
			t.Fatal("content id did not compose")
		}
		return id
	}
	if err := seasons.Upsert(ctx, &models.Season{
		ContentID: mustID(contentid.ForSeason(series, 1)), SeriesID: series, SeasonNumber: 1,
		DefaultMetadataLanguage: "en", MetadataSource: "provider",
	}); err != nil {
		t.Fatal(err)
	}
	pilot := mustID(contentid.ForEpisode(series, 1, 1))
	second := mustID(contentid.ForEpisode(series, 1, 2))
	for _, e := range []struct {
		id, tvdbID, title string
		number            int
	}{{pilot, "t1", "Pilot", 1}, {second, "t2", "Second", 2}} {
		if err := episodes.Upsert(ctx, &models.Episode{
			ContentID: e.id, SeriesID: series, SeasonNumber: 1, EpisodeNumber: e.number, TvdbID: e.tvdbID + tvdb,
			Title: e.title, DefaultMetadataLanguage: "en", MetadataSource: "provider",
		}); err != nil {
			t.Fatal(err)
		}
	}

	userID := insertRenumberTestProgress(t, pool, "renumber", nonce, pilot, 500, 3600)
	folder := insertTestFolder(t, pool, "series")
	pilotSince := insertRenumberTestAvailability(t, pool, folder, series, pilot, 1, 1)
	secondSince := insertRenumberTestAvailability(t, pool, folder, series, second, 1, 2)
	if _, err := pool.Exec(ctx, `UPDATE episode_availability SET released_at = available_at WHERE library_id = $1`, folder); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := applyEpisodeRenumber(ctx, tx, series, []episodeMove{
		{ContentID: pilot, FromSeason: 1, FromEpisode: 1, ToSeason: 1, ToEpisode: 2},
		{ContentID: second, FromSeason: 1, FromEpisode: 2, ToSeason: 1, ToEpisode: 1},
	}); err != nil {
		t.Fatalf("applyEpisodeRenumber = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		id, title string
		number    int
		since     time.Time
	}{{pilot, "Pilot", 2, pilotSince}, {second, "Second", 1, secondSince}} {
		var title string
		var number int
		if err := pool.QueryRow(ctx, `SELECT title, episode_number FROM episodes WHERE content_id = $1`, want.id).
			Scan(&title, &number); err != nil {
			t.Fatalf("episode %s: %v", want.id, err)
		}
		if title != want.title || number != want.number {
			t.Fatalf("episode %s = %q E%d, want %q E%d", want.id, title, number, want.title, want.number)
		}
		var key int
		var since time.Time
		var released *time.Time
		if err := pool.QueryRow(ctx, `SELECT episode_key, available_at, released_at FROM episode_availability
			WHERE library_id = $1 AND episode_id = $2`, folder, want.id).Scan(&key, &since, &released); err != nil {
			t.Fatalf("availability of %s: %v", want.id, err)
		}
		if key != 1_000_000+want.number || !since.Equal(want.since) || released == nil || !released.Equal(want.since) {
			t.Fatalf("availability of %s = key %d since %v released %v, want key %d since and released %v",
				want.id, key, since, released, 1_000_000+want.number, want.since)
		}
	}
	var position int
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = $2`,
		userID, pilot).Scan(&position); err != nil || position != 500 {
		t.Fatalf("pilot's progress on %s = %d (%v), want 500", pilot, position, err)
	}
}

// Bleach after the blend: the old TMDB-numbered S1E21 row is the same
// episode as TVDB's S2E1 row. The provider merge moves the duplicate first,
// then the file relink retires a placeholder on a second copy. Exercise both
// against a stop and a show removal in the same renumber transaction.
func TestApplyEpisodeMergesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	episodes := catalog.NewEpisodeRepository(pool)
	seasons := catalog.NewSeasonRepository(pool)

	series, tvdb, nonce := insertRenumberTestSeries(t, pool, 620_000_000, "Bleach")
	for _, n := range []int{1, 2} {
		id, _ := contentid.ForSeason(series, n)
		if err := seasons.Upsert(ctx, &models.Season{
			ContentID: id, SeriesID: series, SeasonNumber: n, DefaultMetadataLanguage: "en", MetadataSource: "provider",
		}); err != nil {
			t.Fatal(err)
		}
	}
	keep, _ := contentid.ForEpisode(series, 2, 1)
	duplicate, _ := contentid.ForEpisode(series, 1, 21)
	placeholder, _ := contentid.ForEpisode(series, 2, 22)
	for _, e := range []struct {
		id                     string
		season, number         int
		tvdbID, tmdbID, source string
	}{{keep, 2, 1, "t21" + tvdb, "", "provider"}, {duplicate, 1, 21, "", "m21" + tvdb, "provider"},
		{placeholder, 2, 22, "", "", "scanner_fallback"}} {
		if err := episodes.Upsert(ctx, &models.Episode{
			ContentID: e.id, SeriesID: series, SeasonNumber: e.season, EpisodeNumber: e.number,
			TvdbID: e.tvdbID, TmdbID: e.tmdbID, Title: "Enter!", DefaultMetadataLanguage: "en", MetadataSource: e.source,
		}); err != nil {
			t.Fatal(err)
		}
	}
	folder := insertTestFolder(t, pool, "series")
	fileOn := func(ep string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
			VALUES ($1, $2, 1, $3, $4, 1, 21) RETURNING id`,
			folder, fmt.Sprintf("/tv/Bleach-%d/%s/Bleach - S01E21.mkv", nonce, ep), series, ep).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE id = $1`, id) })
		return id
	}
	fileID, otherFile := fileOn(duplicate), fileOn(placeholder)

	userID := insertRenumberTestProgress(t, pool, "merge", nonce, duplicate, 700, 1440)
	// An admin's German description on the duplicate goes with it.
	if _, err := pool.Exec(ctx, `INSERT INTO episode_localizations (episode_content_id, language, title, overview, overview_source)
		VALUES ($1, 'de', 'Los!', 'Meine Beschreibung', 'manual')`, duplicate); err != nil {
		t.Fatal(err)
	}

	// Stop one play while another is already in the log. A stop holds
	// the file for share until it has written its session.
	const record = `INSERT INTO admin_playback_history
		(session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
		VALUES ($1, $2, 'viewer', (SELECT episode_id FROM media_files WHERE id = $3 FOR SHARE),
			$3, 'direct_play', now() - interval '1 hour', now())`
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM admin_playback_history WHERE user_id = $1`, userID)
	})
	if _, err := pool.Exec(ctx, record, duplicate, userID, fileID); err != nil {
		t.Fatal(err)
	}
	first := "a-" + placeholder
	if _, err := pool.Exec(ctx, record, first, userID, otherFile); err != nil {
		t.Fatal(err)
	}
	// Before per-file cutoffs, the linked episode alone hid a play
	// recorded against the series. Both links are about to change.
	if _, err := pool.Exec(ctx, `
		WITH cutoffs AS (
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
			VALUES ($1, 'old', $2, now() - interval '30 minutes'), ($1, 'old', $3, now() - interval '30 minutes')
		)
		INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
		VALUES ('old-' || $2, $1, 'old', $4, $5, 'direct_play', now() - interval '1 hour', now()),
		       ('old-' || $3, $1, 'old', $4, $6, 'direct_play', now() - interval '1 hour', now()),
		       ('new-' || $3, $1, 'old', $4, $6, 'direct_play', now() - interval '1 minute', now())`,
		userID, duplicate, placeholder, series, fileID, otherFile); err != nil {
		t.Fatal(err)
	}
	removal, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Rollback(context.Background()) }()
	if _, err := removal.Exec(ctx, `SELECT 1 FROM admin_playback_history WHERE session_id = $1 FOR NO KEY UPDATE`, first); err != nil {
		t.Fatal(err)
	}
	stop, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stop.Rollback(context.Background()) }()
	if _, err := stop.Exec(ctx, record, "late-"+duplicate, userID, fileID); err != nil {
		t.Fatal(err)
	}
	merged := make(chan error, 1)
	go func() {
		svc := &MetadataService{dbPool: pool, folderRepo: catalog.NewFolderRepository(pool)}
		order := withEpisodeStructure(ctx, episodeStructure{provider: "tvdb", fileNumbers: true})
		merged <- svc.renumberSeriesEpisodes(order, series, nil, []EpisodeResult{{
			SeasonNumber: 2, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 21,
			ProviderIDs: map[string]string{"tvdb": "t21" + tvdb, "tmdb": "m21" + tvdb},
		}}, "tvdb")
	}()
	waitForMerge := func(blocker pgx.Tx) {
		t.Helper()
		for waiting := false; !waiting; {
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker.Conn().PgConn().PID()).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-merged:
				t.Fatalf("merge finished before the blocker committed: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	// A repeated stop must be able to lock its session while holding the
	// file. Skip a locked session here instead of causing a deadlock.
	// The whole-show removal holds the earliest session on the placeholder.
	// It too must still be able to lock this later session on the duplicate.
	for _, blocker := range []pgx.Tx{stop, removal} {
		waitForMerge(blocker)
		if tag, err := blocker.Exec(ctx, `SELECT 1 FROM admin_playback_history
			WHERE session_id = $1 FOR UPDATE SKIP LOCKED`, duplicate); err != nil || tag.RowsAffected() != 1 {
			t.Errorf("could not lock the duplicate's session: %v", err)
		}
		if err := blocker.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-merged; err != nil {
		t.Fatal(err)
	}

	var plays int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM admin_playback_history WHERE user_id = $1 AND media_item_id = $2`,
		userID, keep).Scan(&plays); err != nil || plays != 3 {
		t.Errorf("plays on %s = %d (%v), want the placeholder and both stops", keep, plays, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM admin_playback_history
		WHERE user_id = $1 AND media_item_id = $2 AND history_removed = (session_id LIKE 'old-%')`,
		userID, series).Scan(&plays); err != nil || plays != 3 {
		t.Errorf("series plays with correct removal state = %d (%v), want both removals and the later play", plays, err)
	}
	var gone int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episodes WHERE content_id = $1`, duplicate).Scan(&gone); err != nil || gone != 0 {
		t.Fatalf("duplicate rows left = %d (%v), want 0", gone, err)
	}
	var position int
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = $2`,
		userID, keep).Scan(&position); err != nil || position != 700 {
		t.Fatalf("progress on %s = %d (%v), want 700", keep, position, err)
	}
	var episodeID string
	var season, number int
	if err := pool.QueryRow(ctx, `SELECT episode_id, season_number, episode_number FROM media_files WHERE id = $1`, fileID).
		Scan(&episodeID, &season, &number); err != nil {
		t.Fatal(err)
	}
	// The file keeps the numbers its name gives; only its link moves.
	if episodeID != keep || season != 1 || number != 21 {
		t.Fatalf("file linked to %s S%dE%d, want %s with its own S1E21", episodeID, season, number, keep)
	}
	var overview, source string
	if err := pool.QueryRow(ctx, `SELECT overview, overview_source FROM episode_localizations
		WHERE episode_content_id = $1 AND language = 'de'`, keep).Scan(&overview, &source); err != nil ||
		overview != "Meine Beschreibung" || source != "manual" {
		t.Fatalf("German localization on %s = %q (%s, %v), want the admin's", keep, overview, source, err)
	}
}

// An order inserts a new episode before the pilot: the pilot shifts to S1E2
// keeping its ID, so the ID the new S1E1 composes from its numbers is the
// pilot's. The new episode takes a generated ID instead, and the pilot's
// availability record moves off S1E1's key, so the new episode is recorded
// as available when its file arrives.
func TestApplyEpisodeRenumberShiftDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	episodes := catalog.NewEpisodeRepository(pool)

	series, tvdb, nonce := insertRenumberTestSeries(t, pool, 630_000_000, "Shifted show")
	pilot, _ := contentid.ForEpisode(series, 1, 1)
	if err := episodes.Upsert(ctx, &models.Episode{
		ContentID: pilot, SeriesID: series, SeasonNumber: 1, EpisodeNumber: 1, TvdbID: "t1" + tvdb,
		Title: "Pilot", DefaultMetadataLanguage: "en", MetadataSource: "provider",
	}); err != nil {
		t.Fatal(err)
	}
	userID := insertRenumberTestProgress(t, pool, "shift", nonce, pilot, 300, 1440)
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, pilot, folder); err != nil {
		t.Fatal(err)
	}
	insertRenumberTestAvailability(t, pool, folder, series, pilot, 1, 1)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := applyEpisodeRenumber(ctx, tx, series, []episodeMove{
		{ContentID: pilot, FromSeason: 1, FromEpisode: 1, ToSeason: 1, ToEpisode: 2},
	}); err != nil {
		t.Fatalf("applyEpisodeRenumber = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	item := &models.MediaItem{ContentID: series, Type: "series", Title: "Shifted show"}
	svc := &MetadataService{
		dbPool: pool, seasonRepo: catalog.NewSeasonRepository(pool), episodeRepo: episodes,
		seasonLocalizationRepo:  catalog.NewSeasonLocalizationRepository(pool),
		episodeLocalizationRepo: catalog.NewEpisodeLocalizationRepository(pool),
	}
	if _, _, err := svc.persistSeasonAndEpisodeRows(ctx, item, nil, "en", "en",
		[]SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
		[]EpisodeResult{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Prologue", ProviderIDs: map[string]string{"tvdb": "t0" + tvdb}},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot", ProviderIDs: map[string]string{"tvdb": "t1" + tvdb}},
		}, MergeFillEmpty); err != nil {
		t.Fatalf("persistSeasonAndEpisodeRows: %v", err)
	}

	var prologue, atTwo string
	if err := pool.QueryRow(ctx, `SELECT content_id FROM episodes WHERE series_id = $1 AND season_number = 1 AND episode_number = 1`,
		series).Scan(&prologue); err != nil {
		t.Fatalf("no row at S1E1: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT content_id FROM episodes WHERE series_id = $1 AND season_number = 1 AND episode_number = 2`,
		series).Scan(&atTwo); err != nil {
		t.Fatalf("no row at S1E2: %v", err)
	}
	if prologue == pilot || atTwo != pilot {
		t.Fatalf("S1E1 = %s, S1E2 = %s; want a new id at S1E1 and the pilot's %s at S1E2", prologue, atTwo, pilot)
	}
	var position int
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = $2`,
		userID, pilot).Scan(&position); err != nil || position != 300 {
		t.Fatalf("pilot's progress on %s = %d (%v), want 300", pilot, position, err)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, prologue, folder); err != nil {
		t.Fatal(err)
	}
	inserted, _, err := notifications.NewReleaseRepository(pool).RecordAvailabilityForLibrary(ctx, folder, false)
	if err != nil || inserted != 1 {
		t.Fatalf("RecordAvailabilityForLibrary = %d (%v), want the new S1E1 recorded", inserted, err)
	}
}

// After an order change and back, S02E01.mkv rode its row to S17E1 and a
// placeholder row held S03E22.mkv. Relinking puts each file on the episode
// its name gives, moves library membership with it, and retires the emptied
// placeholder into the real episode with its watch progress. S01E05.mkv
// stays on its episode, which the file order lacks (file numbers -1): no
// link pass could find that episode for it again. S01E06.mkv leaves the
// episode an earlier order filed there, which the order no longer lists, for
// the listed episode at S1E6.
func TestRelinkSeriesFilesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	episodes := catalog.NewEpisodeRepository(pool)
	svc := &MetadataService{folderRepo: catalog.NewFolderRepository(pool)}

	series, _, nonce := insertRenumberTestSeries(t, pool, 640_000_000, "Bleach")
	s2e1, _ := contentid.ForEpisode(series, 2, 1)
	s17e1, _ := contentid.ForEpisode(series, 17, 1)
	s3e22, _ := contentid.ForEpisode(series, 3, 22)
	placeholder, _ := contentid.ForEpisode(series, 3, 42)
	unplaced, _ := contentid.ForEpisode(series, 1, 5)
	dropped, _ := contentid.ForEpisode(series, 1, 8)
	listed, _ := contentid.ForEpisode(series, 1, 6)
	for _, e := range []struct {
		id, source     string
		season, number int
	}{{s2e1, "provider", 2, 1}, {s17e1, "provider", 17, 1}, {s3e22, "provider", 3, 22}, {placeholder, "scanner_fallback", 3, 42},
		{unplaced, "provider", 1, 5}, {dropped, "provider", 1, 8}, {listed, "provider", 1, 6}} {
		if err := episodes.Upsert(ctx, &models.Episode{
			ContentID: e.id, SeriesID: series, SeasonNumber: e.season, EpisodeNumber: e.number,
			Title: "E", DefaultMetadataLanguage: "en", MetadataSource: e.source,
		}); err != nil {
			t.Fatal(err)
		}
	}
	folder := insertTestFolder(t, pool, "series")
	fileOn := func(name, episodeID string, season, number int) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
			VALUES ($1, $2, 1, $3, $4, $5, $6) RETURNING id`,
			folder, fmt.Sprintf("/tv/Bleach-%d/%s", nonce, name), series, episodeID, season, number).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, episodeID, folder); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE id = $1`, id) })
		return id
	}
	rode := fileOn("Season 02/Bleach - S02E01.mkv", s17e1, 17, 1)
	parked := fileOn("Season 03/Bleach - S03E22.mkv", placeholder, 3, 42)
	kept := fileOn("Season 01/Bleach - S01E05.mkv", unplaced, 1, 5)
	taken := fileOn("Season 01/Bleach - S01E06.mkv", dropped, 1, 6)
	if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = -1, file_episode_number = -1 WHERE content_id = $1`,
		unplaced); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 1, file_episode_number = 6, unlisted = true WHERE content_id = $1`,
		dropped); err != nil {
		t.Fatal(err)
	}

	userID := insertRenumberTestProgress(t, pool, "relink", nonce, placeholder, 300, 1440)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	relinked, retired, err := svc.relinkSeriesFiles(ctx, tx, series, false)
	if err != nil {
		t.Fatalf("relinkSeriesFiles = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if relinked != 3 || retired != 1 {
		t.Fatalf("relinked %d, retired %d; want 3, 1", relinked, retired)
	}
	for _, want := range []struct {
		file    int
		episode string
	}{{rode, s2e1}, {parked, s3e22}, {kept, unplaced}, {taken, listed}} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT episode_id FROM media_files WHERE id = $1`, want.file).Scan(&got); err != nil || got != want.episode {
			t.Fatalf("file %d on %q (%v), want %s", want.file, got, err, want.episode)
		}
	}
	var members []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(episode_id ORDER BY episode_id) FROM episode_libraries WHERE media_folder_id = $1`,
		folder).Scan(&members); err != nil {
		t.Fatal(err)
	}
	want := []string{s2e1, s3e22, unplaced, listed}
	sort.Strings(want)
	if fmt.Sprint(members) != fmt.Sprint(want) {
		t.Fatalf("library members = %v, want %v", members, want)
	}
	var position int
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = $2`,
		userID, s3e22).Scan(&position); err != nil || position != 300 {
		t.Fatalf("placeholder progress on %s = %d (%v), want 300", s3e22, position, err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episodes WHERE content_id = $1`, placeholder).Scan(&left); err != nil || left != 0 {
		t.Fatalf("placeholder rows left = %d (%v), want 0", left, err)
	}
}

// Trying the absolute layout empties every regular season but one. The empty
// seasons go, except one an admin locked a field of: switching back would
// not bring that work back.
func TestPruneVacatedSeasonsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	seasons := catalog.NewSeasonRepository(pool)

	series, _, _ := insertRenumberTestSeries(t, pool, 670_000_000, "Absolute show")
	for _, n := range []int{1, 2, 3} {
		id, _ := contentid.ForSeason(series, n)
		if err := seasons.Upsert(ctx, &models.Season{
			ContentID: id, SeriesID: series, SeasonNumber: n, DefaultMetadataLanguage: "en", MetadataSource: "provider",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE seasons SET locked_fields = '{1}' WHERE series_id = $1 AND season_number = 2`, series); err != nil {
		t.Fatal(err)
	}

	var pruned int64
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		pruned, err = pruneVacatedSeasons(ctx, tx, series, []int32{0, 1})
		return err
	}); err != nil {
		t.Fatalf("pruneVacatedSeasons = %v", err)
	}
	var left []int
	rows, err := pool.Query(ctx, `SELECT season_number FROM seasons WHERE series_id = $1 ORDER BY season_number`, series)
	if err == nil {
		left, err = pgx.CollectRows(rows, pgx.RowTo[int])
	}
	if err != nil || pruned != 1 || fmt.Sprint(left) != "[1 2]" {
		t.Fatalf("pruned %d, seasons left %v (%v); want season 3 pruned and the locked season 2 kept", pruned, left, err)
	}
}

// An arrangement saves as the series' custom layout and reads back as stored:
// seasons with the admin's titles, episodes at the positions given. A save
// based on an older revision is refused, so a second admin's arrangement is
// not overwritten unseen; regular seasons must run 1…N.
func TestSaveCustomSeasonsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	items := catalog.NewItemRepository(pool)
	svc := &MetadataService{itemRepo: items, dbPool: pool}

	series, _, _ := insertRenumberTestSeries(t, pool, 650_000_000, "Arranged show")
	save := CustomSeasonsSave{
		Settings: EpisodeOrderSettings{Provider: "tvdb"},
		Seasons: []CustomSeasonsSeason{
			{Number: 1, Title: "Arc one", Episodes: []CustomSeasonsEpisode{{Key: "tvdb:c"}, {Key: "tvdb:a"}}},
			{Number: 2, Overview: "Mine", Episodes: []CustomSeasonsEpisode{{Key: "tvdb:b"}}},
			{Number: 0, Episodes: []CustomSeasonsEpisode{{Key: "tvdb:x"}}},
		},
	}
	zero := int64(0)
	revision, err := svc.SaveCustomSeasons(ctx, series, save, &zero, 0)
	if err != nil {
		t.Fatalf("SaveCustomSeasons = %v", err)
	}
	layout, ok, err := loadCustomLayout(ctx, pool, series)
	if err != nil || !ok {
		t.Fatalf("loadCustomLayout = %v, %v", ok, err)
	}
	wantSlots := map[string]episodeSlot{"tvdb:c": {1, 1}, "tvdb:a": {1, 2}, "tvdb:b": {2, 1}, "tvdb:x": {0, 1}}
	if fmt.Sprint(layout.Slots) != fmt.Sprint(wantSlots) {
		t.Fatalf("slots = %v, want %v", layout.Slots, wantSlots)
	}
	if want := []customSeason{{Number: 1, Title: "Arc one"}, {Number: 2, Overview: "Mine"}}; fmt.Sprint(layout.Seasons) != fmt.Sprint(want) {
		t.Fatalf("seasons = %+v, want %+v", layout.Seasons, want)
	}
	order, err := svc.seriesEpisodeOrder(ctx, series)
	if err != nil || order.Layout != episodeLayoutCustom || order.Custom == nil || order.Provider != "tvdb" {
		t.Fatalf("seriesEpisodeOrder = %+v, %v; want the custom layout", order, err)
	}

	if _, err := svc.SaveCustomSeasons(ctx, series, save, &zero, 0); !errors.Is(err, ErrEpisodeOrderConflict) {
		t.Fatalf("save on a stale revision = %v, want ErrEpisodeOrderConflict", err)
	}
	gap := save
	gap.Seasons = []CustomSeasonsSeason{{Number: 1}, {Number: 3}}
	if _, err := svc.SaveCustomSeasons(ctx, series, gap, &revision, 0); !errors.Is(err, ErrEpisodeOrderInvalid) {
		t.Fatalf("save with a season gap = %v, want ErrEpisodeOrderInvalid", err)
	}

	// A season poster is named by an upload recorded for this series; a save
	// cannot point a season at any other image.
	foreign := save
	foreign.Seasons = []CustomSeasonsSeason{{Number: 1, Poster: CustomSeasonPoster{Source: "upload://sha256:not-ours"},
		Episodes: []CustomSeasonsEpisode{{Key: "tvdb:a"}}}}
	if _, err := svc.SaveCustomSeasons(ctx, series, foreign, &revision, 0); !errors.Is(err, ErrEpisodeOrderInvalid) {
		t.Fatalf("save with a poster not uploaded for the series = %v, want ErrEpisodeOrderInvalid", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO series_custom_season_uploads (series_id, source, path, thumbhash)
		VALUES ($1, 'upload://sha256:ours', 'series/x/poster/original.ab.webp', 'th')`, series); err != nil {
		t.Fatal(err)
	}
	ours := foreign
	ours.Seasons = []CustomSeasonsSeason{{Number: 1, Poster: CustomSeasonPoster{Source: "upload://sha256:ours"},
		Episodes: []CustomSeasonsEpisode{{Key: "tvdb:a"}}}}
	if _, err := svc.SaveCustomSeasons(ctx, series, ours, &revision, 0); err != nil {
		t.Fatalf("save with the series' own upload = %v", err)
	}
	layout, _, err = loadCustomLayout(ctx, pool, series)
	if err != nil || layout.Seasons[0].Poster.Path != "series/x/poster/original.ab.webp" {
		t.Fatalf("stored poster = %+v (%v), want the upload's stored path", layout.Seasons, err)
	}
	// The artwork GC and storage sweep keep an upload the arrangement holds,
	// although no season row shows it.
	held, err := referencedArtworkPaths(ctx, pool, []string{"series/x/poster/original.ab.webp"})
	if _, ok := held["series/x/poster/original.ab.webp"]; err != nil || !ok {
		t.Fatalf("referenced artwork = %v (%v), want the arranged season's upload", held, err)
	}

	// A refresh lets go of uploads nothing names any more, once they are a
	// day old: a fresh one may wait in an open arranger.
	if _, err := pool.Exec(ctx, `INSERT INTO series_custom_season_uploads (series_id, source, path, uploaded_at) VALUES
		($1, 'upload://sha256:replaced', 'series/x/poster/original.old.webp', now() - interval '2 days'),
		($1, 'upload://sha256:pending', 'series/x/poster/original.new.webp', now())`, series); err != nil {
		t.Fatal(err)
	}
	svc.pruneCustomSeasonUploads(ctx, series)
	var kept []string
	rows, err := pool.Query(ctx, `SELECT source FROM series_custom_season_uploads WHERE series_id = $1 ORDER BY source`, series)
	if err == nil {
		kept, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if err != nil || fmt.Sprint(kept) != "[upload://sha256:ours upload://sha256:pending]" {
		t.Fatalf("uploads after a refresh = %v (%v), want the named and the fresh one", kept, err)
	}

	// Switching back to the arrangement keeps the provider its episode keys
	// belong to: another provider's keys would match none of its slots.
	other := EpisodeOrderSettings{Provider: "tmdb", Layout: episodeLayoutCustom}
	if _, err := svc.SaveEpisodeOrder(ctx, series, other, nil, 0); !errors.Is(err, ErrEpisodeOrderInvalid) {
		t.Fatalf("custom layout on another provider = %v, want ErrEpisodeOrderInvalid", err)
	}
	if _, err := svc.SaveEpisodeOrder(ctx, series, EpisodeOrderSettings{Layout: episodeLayoutCustom}, nil, 0); err != nil {
		t.Fatalf("custom layout on the library's provider = %v", err)
	}
	if order, err := svc.seriesEpisodeOrder(ctx, series); err != nil || order.Provider != "tvdb" {
		t.Fatalf("seriesEpisodeOrder = %+v, %v; want the arrangement's provider", order, err)
	}
}

// insertRenumberTestSeries stores a matched series titled title under a TVDB
// ID made unique from base, and removes it when the test ends. It returns the
// series' content ID, its TVDB ID and the nonce in that ID.
func insertRenumberTestSeries(t *testing.T, pool *pgxpool.Pool, base int64, title string) (series, tvdb string, nonce int64) {
	t.Helper()
	nonce = time.Now().UnixNano() % 100_000_000
	tvdb = strconv.FormatInt(base+nonce, 10)
	series = "series-tvdb-" + tvdb
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	if err := catalog.NewItemRepository(pool).Upsert(t.Context(), &models.MediaItem{
		ContentID: series, Type: "series", Title: title, Status: "matched", TvdbID: tvdb,
		DefaultMetadataLanguage: "en",
		Studios:                 []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	return series, tvdb, nonce
}

// insertRenumberTestAvailability records episodeID as available in folder
// since a few days ago at the key of season, number, removes the folder's
// availability rows when the test ends, and returns when it became
// available.
func insertRenumberTestAvailability(t *testing.T, pool *pgxpool.Pool, folder int, series, episodeID string, season, number int) time.Time {
	t.Helper()
	var since time.Time
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at)
		VALUES ($1, $2, $3, $4, $5, $4 * 1000000 + $5, now() - interval '3 days') RETURNING available_at`,
		folder, episodeID, series, season, number).Scan(&since); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM episode_availability WHERE library_id = $1`, folder)
	})
	return since
}

// insertRenumberTestProgress makes a user named after prefix and nonce with
// watch progress on mediaItemID, removes both when the test ends, and
// returns the user's ID.
func insertRenumberTestProgress(t *testing.T, pool *pgxpool.Pool, prefix string, nonce int64, mediaItemID string, position, duration int) int {
	t.Helper()
	ctx := t.Context()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("%s-user-%d", prefix, nonce)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM user_watch_progress WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})
	profileID := fmt.Sprintf("00000000-0000-4000-8000-%012d", nonce)
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())`, userID, profileID, mediaItemID, position, duration); err != nil {
		t.Fatal(err)
	}
	return userID
}

// Regression for #7274: when file-order anchor a is displayed second (S01E02)
// and covered episode z is displayed first (S01E01), applyEpisodeRenumber parks
// in display order (z then a) while a concurrent multi-episode media_files
// bitrate update refreshes in ascending (media_folder_id, episode_id) order
// (a then z). Pre-locking the series' episode_catalog_entries in ascending
// (media_folder_id, episode_id) order inside applyEpisodeRenumber keeps both
// transactions on the same lock order and avoids SQLSTATE 40P01.
func TestApplyEpisodeRenumberNoDeadlockWithSharedFileUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 675_000_000, "Shared Lock Order Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("renumber-shared-lock-%d", nonce)).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder); err != nil {
			t.Errorf("cleanup folder %d: %v", folder, err)
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}
	epA := series + "-a-anchor"
	epZ := series + "-z-covered"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, metadata_source)
		  VALUES ($1, $3, 1, 2, 1, 1, 'Anchor Displayed Second', 'provider'),
		         ($2, $3, 1, 1, 1, 2, 'Covered Displayed First', 'provider')`, []any{epA, epZ, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
		  VALUES ($1, $3, NOW()), ($2, $3, NOW())`, []any{epA, epZ, folder}},
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, multi_episode_start, multi_episode_end)
		  VALUES ($1, $2, $3, $4, '1080p', 4000, 1, 2)`, []any{series, epA, folder, "/" + series + "/S01E01-E02.mkv"}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	// Gate applyEpisodeRenumber right as it attempts to park epA (its second
	// display-order move) so a concurrent shared-file bitrate update is
	// guaranteed to arrive and block on the renumber transaction before epA is
	// parked.
	lockKey := int64(727490000) + int64(folder)
	suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
	gateFn := "test_7274_ren_gate_" + suffix
	gateTrig := "trg_test_7274_ren_gate_" + suffix
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON public.episodes`, gateTrig))
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP FUNCTION IF EXISTS public.%s()`, gateFn))
	})
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION public.%s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%d);
			RETURN NEW;
		END;
		$$`, gateFn, lockKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE UPDATE ON public.episodes
		FOR EACH ROW
		WHEN (NEW.content_id = '%s' AND NEW.episode_number < 0)
		EXECUTE FUNCTION public.%s()`, gateTrig, epA, gateFn)); err != nil {
		t.Fatal(err)
	}

	gateTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gateTx.Rollback(context.Background()) }()
	var gatePID int
	if err := gateTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		t.Fatal(err)
	}

	renPIDCh := make(chan int, 1)
	renDone := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			renDone <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			renDone <- err
			return
		}
		renPIDCh <- pid
		moves := []episodeMove{
			{ContentID: epZ, FromSeason: 1, FromEpisode: 1, ToSeason: 1, ToEpisode: 3},
			{ContentID: epA, FromSeason: 1, FromEpisode: 2, ToSeason: 1, ToEpisode: 4},
		}
		if err := applyEpisodeRenumber(ctx, tx, series, moves); err != nil {
			renDone <- err
			return
		}
		renDone <- tx.Commit(ctx)
	}()

	var renPID int
	select {
	case renPID = <-renPIDCh:
	case err := <-renDone:
		t.Fatalf("renumber exited before reporting PID: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for renumber PID")
	}

	// Wait until renumber has parked epZ and is blocked on gateTx before parking epA.
	waitBlocked := func(waiterPID, blockerPID int, label string, done <-chan error) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked bool
			if err := pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE pid = $1 AND state = 'active' AND $2 = ANY(pg_blocking_pids(pid))
				)`, waiterPID, blockerPID).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s to block", label)
			}
			select {
			case err := <-done:
				t.Fatalf("%s exited before blocking: %v", label, err)
			case <-ctx.Done():
				t.Fatalf("context cancelled waiting for %s: %v", label, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	waitBlocked(renPID, gatePID, "renumber gate", renDone)

	// Start concurrent shared-file bitrate update on anchor epA.
	filePIDCh := make(chan int, 1)
	fileDone := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			fileDone <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			fileDone <- err
			return
		}
		filePIDCh <- pid
		if _, err := tx.Exec(ctx, `UPDATE media_files SET bitrate = 6000 WHERE episode_id = $1`, epA); err != nil {
			fileDone <- err
			return
		}
		fileDone <- tx.Commit(ctx)
	}()

	var filePID int
	select {
	case filePID = <-filePIDCh:
	case err := <-fileDone:
		t.Fatalf("file update exited before reporting PID: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for file update PID")
	}
	waitBlocked(filePID, renPID, "shared-file bitrate update", fileDone)

	// Release gate so renumber parks epA, moves both rows, and commits.
	if err := gateTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-renDone; err != nil {
		t.Fatalf("applyEpisodeRenumber failed (possible 40P01): %v", err)
	}
	if err := <-fileDone; err != nil {
		t.Fatalf("concurrent shared-file bitrate update failed (possible 40P01): %v", err)
	}

	for _, ep := range []string{epA, epZ} {
		var bitrate int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&bitrate); err != nil {
			t.Fatalf("read max_bitrate for %s: %v", ep, err)
		}
		if bitrate != 6000 {
			t.Fatalf("episode %s max_bitrate = %d, want 6000", ep, bitrate)
		}
	}
}

package metadata

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// recordedSQLContaining returns the first statement the recorder saw that
// contains marker, or "" when none did.
func recordedSQLContaining(recorder *skippedRootQueryRecorder, marker string) string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	for _, query := range recorder.queries {
		if strings.Contains(query, marker) {
			return query
		}
	}
	return ""
}

// seedSeriesRootPlanFolder adds an enabled series folder with 10,000 eligible
// files, 50 under each of 200 roots, and analyzes media_files so the planner
// weighs the path index against a folder-wide scan.
func seedSeriesRootPlanFolder(t *testing.T, pool *pgxpool.Pool) (folderID int, base string) {
	t.Helper()
	ctx := t.Context()
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (name, type, enabled)
		VALUES ($1, 'series', true)
		RETURNING id
	`, fmt.Sprintf("series-root-scope-plan-%d", time.Now().UnixNano())).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	base = fmt.Sprintf("/series-root-scope-plan-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size)
		SELECT $1,
			$2 || '/show-' || (g / 50) || '/Season 01/episode-' || g || '.mkv',
			$2 || '/show-' || (g / 50),
			1024
		FROM generate_series(0, 9999) g
	`, folderID, base); err != nil {
		t.Fatalf("seed folder files: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatalf("analyze media_files: %v", err)
	}
	return folderID, base
}

// TestSeriesRootSyncInScopeUsesPathRangeUnderGenericPlanDB pins the generic
// query plan of the scoped series root upsert. Under a generic prepared plan
// a path test that only LIKE and equality express cannot use
// idx_media_files_folder_file_path_pattern, and the statement reads every
// active file of the folder; bytewise ~>=~ / ~<~ bounds keep root discovery
// on the path index, so a call reads the scope's files.
// It takes more than a second because the planner needs analyzed statistics on
// a folder large enough that a folder-wide scan costs more than the index
// (10,000 files, as in TestUpsertObservedFileUsesPathRangeUnderGenericPlanDB).
func TestSeriesRootSyncInScopeUsesPathRangeUnderGenericPlanDB(t *testing.T) {
	ctx := t.Context()
	pool, recorder := openSkippedRootPlanPool(t)
	folderID, base := seedSeriesRootPlanFolder(t, pool)
	repo := NewSeriesRootMatchQueueRepository(pool)

	recorder.reset()
	if err := repo.SyncInScope(ctx, folderID, base+"/show-7/Season 01"); err != nil {
		t.Fatalf("sync series roots in scope: %v", err)
	}
	// The recorder also holds the transaction's begin and commit and the
	// stale-row DELETE; only the upsert reads files to discover roots.
	upsertSQL := recordedSQLContaining(recorder, "in_scope_roots")
	if upsertSQL == "" {
		t.Fatal("query recorder captured no in_scope_roots SQL for SyncInScope")
	}

	requireSkippedRootPathRangeIndexed(t, pool, upsertSQL)
	requireSkippedRootPathRangeIndexed(t, pool, recordedSQLContaining(recorder, "scoped_files AS"))
}

// seriesRootScopeFile is one eligible file: a path relative to its root.
type seriesRootScopeFile struct {
	root string
	rel  string
}

func seedSeriesRootScopeFiles(t *testing.T, pool *pgxpool.Pool, folderID int, files []seriesRootScopeFile) {
	t.Helper()
	for _, f := range files {
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size)
			VALUES ($1, $2, $3, 1024)
		`, folderID, f.root+"/"+f.rel, f.root); err != nil {
			t.Fatalf("seed file %q under %q: %v", f.rel, f.root, err)
		}
	}
}

// TestSeriesRootSyncInScopeQueuesRootsUnderScopeDB pins which roots a scoped
// sync queues: those with an eligible file at or under the scope. The scopes
// are a file, a season directory under a root, and the parent of two roots.
func TestSeriesRootSyncInScopeQueuesRootsUnderScopeDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)

	base := fmt.Sprintf("/series-root-scope-%d", time.Now().UnixNano())
	showA := base + "/Group/Show A (2001)"
	showB := base + "/Group/Show B (2002)"
	showC := base + "/Other/Show C (2003)"
	files := []seriesRootScopeFile{
		{showA, "Season 01/ep1.mkv"},
		{showA, "Season 01/ep2.mkv"},
		{showA, "Season 02/ep1.mkv"},
		{showB, "Season 01/ep1.mkv"},
		{showC, "Season 01/ep1.mkv"}, // outside every scope below
	}

	cases := []struct {
		name  string
		scope string
		want  []string
	}{
		{name: "file", scope: showA + "/Season 01/ep1.mkv", want: []string{showA}},
		{name: "season directory", scope: showA + "/Season 02", want: []string{showA}},
		{name: "parent of two roots", scope: base + "/Group", want: []string{showA, showB}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			folderID := insertTestFolder(t, pool, "series")
			seedSeriesRootScopeFiles(t, pool, folderID, files)

			queue := NewSeriesRootMatchQueueRepository(pool)
			if err := queue.SyncInScope(t.Context(), folderID, tc.scope); err != nil {
				t.Fatalf("case %q: sync series roots in scope %q: %v", tc.name, tc.scope, err)
			}

			rows, err := pool.Query(t.Context(), `
				SELECT observed_root_path FROM series_root_match_queue
				WHERE media_folder_id = $1 ORDER BY 1
			`, folderID)
			if err != nil {
				t.Fatalf("case %q: read queue rows: %v", tc.name, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var root string
				if err := rows.Scan(&root); err != nil {
					t.Fatalf("case %q: scan queue row: %v", tc.name, err)
				}
				got = append(got, root)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("case %q: read queue rows: %v", tc.name, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("case %q: scope %q queued %q, want %q", tc.name, tc.scope, got, tc.want)
			}

			// Flushing the same scope must reach the queued root even when
			// the root is above it, without waking an unrelated show.
			if err := queue.EnqueueSeriesRoot(t.Context(), folderID, showC); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `UPDATE series_root_match_queue
				SET available_at = NOW() + INTERVAL '1 day' WHERE media_folder_id = $1`, folderID); err != nil {
				t.Fatal(err)
			}
			if n, err := queue.FlushQuietWindow(t.Context(), folderID, tc.scope); err != nil || n != len(tc.want) {
				t.Fatalf("flushed %d roots, want %d: %v", n, len(tc.want), err)
			}
			jobs, err := queue.ClaimByFolderAndPathPrefix(t.Context(), folderID, tc.scope, len(tc.want), time.Time{})
			if err != nil || len(jobs) != len(tc.want) {
				t.Fatalf("claimed %d roots, want %d: %v", len(jobs), len(tc.want), err)
			}
		})
	}
}

func TestSeriesRootRescanRetriesInterruptedEpisodeLinkDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	series, tvdb, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Interrupted")
	folder := insertTestFolder(t, pool, "series")
	root := "/tv/" + series
	season := root + "/Season 01"
	episode := "episode-tvdb-" + tvdb + "-1-2"
	// The series ID committed before episode 2 could be synthesized.
	// A second file names an episode the current order no longer lists.
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source, unlisted, file_season_number, file_episode_number)
		VALUES ($1 || '-old', $2, 1, 3, 'Old', 'provider', true, 2, 3)`, episode, series); err != nil {
		t.Fatal(err)
	}
	addFile := func(seriesID string, number int) {
		t.Helper()
		path := fmt.Sprintf("%s/S01E%02d.mkv", season, number)
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
			VALUES ($1, $2, $3, 1024, $4, 1, $5)`, folder, path, root, seriesID, number); err != nil {
			t.Fatal(err)
		}
	}
	ignored, ignoredTVDB, _ := insertRenumberTestSeries(t, pool, 700_000_000, "Ignored")
	if _, err := pool.Exec(ctx, `UPDATE media_items SET status = 'unmatched', match_ignored_at = NOW() WHERE content_id = $1`, ignored); err != nil {
		t.Fatal(err)
	}
	addFile(ignored, 8)
	addFile(series, 2)
	addFile(series, 3)

	queue := NewSeriesRootMatchQueueRepository(pool)
	process := episodeRepairProcessor(t, pool, queue, folder, root, season)
	repair := func(episode string, number int) {
		t.Helper()
		if err := queue.SyncInScope(ctx, folder, season); err != nil {
			t.Fatal(err)
		}
		process(episode, number)
	}
	repair(episode, 2)
	var ignoredEpisodes int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM episodes WHERE series_id = $1", ignored).Scan(&ignoredEpisodes); err != nil || ignoredEpisodes != 0 {
		t.Fatalf("ignored representative gained %d episodes: %v", ignoredEpisodes, err)
	}

	// A secondary provider supplied this slot before its file arrived.
	relisted := "episode-tvdb-" + tvdb + "-1-6"
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source, unlisted)
		VALUES ($1, $2, 1, 6, 'Secondary', 'provider', true)`, relisted, series); err != nil {
		t.Fatal(err)
	}
	addFile(series, 6)
	repair(relisted, 6)

	checkInterruptedSpecials(t, pool, folder, root, season, series, tvdb, repair)

	// A second matched series already has its placeholder, but its file
	// link was interrupted.
	other, otherTVDB, _ := insertRenumberTestSeries(t, pool, 600_000_000, "Split")
	splitEpisode := "episode-tvdb-" + otherTVDB + "-1-4"
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source)
		VALUES ($1, $2, 1, 4, 'Episode 4', 'scanner_fallback')`, splitEpisode, other); err != nil {
		t.Fatal(err)
	}
	addFile(other, 4)
	repair(splitEpisode, 4)
	if err := queue.SyncForFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	if n, err := queue.CountByFolder(ctx, folder); err != nil || n != 0 {
		t.Fatalf("linked and unlisted episodes left %d queued roots: %v", n, err)
	}

	// Scanning only the repair season must not start matching the whole
	// root while new files are still arriving in another season.
	seedSeriesRootScopeFiles(t, pool, folder, []seriesRootScopeFile{{root, "Season 02/S02E01.mkv"}})
	addFile(other, 5)
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_identity_overrides (media_folder_id, scope, file_path, forced_tvdb_id)
		SELECT media_folder_id, 'file', file_path, CASE WHEN content_id = $2 THEN $3 ELSE $5 END
		FROM media_files WHERE media_folder_id = $1 AND content_id IN ($2, $4)`, folder, other, otherTVDB, ignored, ignoredTVDB); err != nil {
		t.Fatal(err)
	}
	if err := queue.SyncInScope(ctx, folder, season); err != nil {
		t.Fatal(err)
	}
	checkSiblingQuietWindow(t, pool, queue, folder, season)
	process("episode-tvdb-"+otherTVDB+"-1-5", 5)
	var untouched bool
	if err := pool.QueryRow(ctx, `SELECT episode_id IS NULL AND content_id = $2
		FROM media_files WHERE media_folder_id = $1 AND episode_number = 8`, folder, ignored).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("ignored split file changed: %v", err)
	}
	if err := queue.SyncForFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	if n, err := queue.CountByFolder(ctx, folder); err != nil || n != 0 {
		t.Fatalf("mixed split root queued again: %d, %v", n, err)
	}

	checkUnlistedLibraryOrder(t, pool, queue, folder, series)
}

func checkSiblingQuietWindow(t *testing.T, pool *pgxpool.Pool, queue *SeriesRootMatchQueueRepository, folder int, season string) {
	t.Helper()
	ctx := t.Context()
	checkRootDelay(t, pool, folder, seriesRootQueueQuietWindow)
	if _, err := pool.Exec(ctx, `UPDATE series_root_match_queue SET available_at = NOW() + INTERVAL '1 day'
		WHERE media_folder_id = $1`, folder); err != nil {
		t.Fatal(err)
	}
	if n, err := queue.FlushQuietWindow(ctx, folder, season); err != nil || n != 1 {
		t.Fatalf("want one root waiting for sibling season, flushed %d: %v", n, err)
	}
}

func TestSeriesRootRepairStaysInClaimedRootDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	series, tvdb, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Orchard")
	folder := insertTestFolder(t, pool, "series")
	const root = "/tv/Orchard"
	// A stale flat root shares the series ID but has not passed the worker's
	// identity check. Cover both the bulk write and the filename fallback.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
		VALUES ($1, '/tv/Orchard/S01E02.mkv', $2, 1024, $3, 1, 2),
		       ($1, '/tv/Incoming/Other.S01E02.mkv', '/tv/Incoming', 1024, $3, 1, 2),
		       ($1, '/tv/Incoming/Orchard.S01E02.mkv', '/tv/Incoming', 1024, $3, NULL, NULL)`, folder, root, series); err != nil {
		t.Fatal(err)
	}
	// Another library already has a linked double episode. Its second
	// episode becomes available when the repair creates that episode row.
	other := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `
		WITH first_episode AS (
			INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			VALUES ($1, $2, 1, 1, 'First') RETURNING content_id
		)
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_id,
			season_number, episode_number, presentation_kind, multi_episode_start, multi_episode_end)
		SELECT $3, '/archive/' || $2 || '/S01E01-E02.mkv', '/archive/' || $2, 1024, $2, content_id,
			1, 1, 'multi_episode', 1, 2 FROM first_episode`, "episode-tvdb-"+tvdb+"-1-1", series, other); err != nil {
		t.Fatal(err)
	}
	queue := NewSeriesRootMatchQueueRepository(pool)
	if err := queue.SyncInScope(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	episodeRepairProcessor(t, pool, queue, folder, root, root)("episode-tvdb-"+tvdb+"-1-2", 2)
	var covered bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM episode_libraries
		WHERE media_folder_id = $1 AND episode_id = $2)`, other, "episode-tvdb-"+tvdb+"-1-2").Scan(&covered); err != nil || !covered {
		t.Fatalf("missing second episode in the library with the double episode: %v", err)
	}
	var linked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_files
		WHERE media_folder_id = $1 AND observed_root_path <> $2 AND episode_id IS NOT NULL`, folder, root).Scan(&linked); err != nil || linked != 0 {
		t.Fatalf("repair linked %d files outside the claimed root: %v", linked, err)
	}
}

func TestSeriesRootArrivalDuringRepairDB(t *testing.T) {
	for _, completion := range []string{"unclaimed", "success", "failure", "release", "expired", "restore before expiry"} {
		t.Run(completion, func(t *testing.T) { checkArrivalDuringRepair(t, completion) })
	}
}

func checkArrivalDuringRepair(t *testing.T, completion string) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	series, _, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Arrival")
	folder := insertTestFolder(t, pool, "series")
	root := "/tv/" + series
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
		VALUES ($1, $2 || '/S01E02.mkv', $2, 1024, $3, 1, 2)`, folder, root, series); err != nil {
		t.Fatal(err)
	}
	queue := NewSeriesRootMatchQueueRepository(pool)
	if err := queue.SyncForFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	checkRootDelay(t, pool, folder, 0)
	var token string
	if completion != "unclaimed" {
		jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder, root, 1, time.Time{})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim repair: %v, %v", jobs, err)
		}
		token = jobs[0].LeaseToken
	}
	if completion == "expired" {
		// A crashed worker leaves its token behind when its lease expires.
		if _, err := pool.Exec(ctx, `UPDATE series_root_match_queue SET available_at = NOW() - INTERVAL '1 second'
			WHERE lease_token = $1`, token); err != nil {
			t.Fatal(err)
		}
	}
	if completion == "restore before expiry" {
		// The predecessor exits without acknowledging the job. A matched
		// file returns with only its episode link missing.
		if _, err := pool.Exec(ctx, `UPDATE series_root_match_queue SET available_at = NOW() + INTERVAL '1 second'
			WHERE lease_token = $1`, token); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
			VALUES ($1, $2 || '/S01E03.mkv', $2, 1024, $3, 1, 3)`, folder, root, series); err != nil {
			t.Fatal(err)
		}
	} else {
		seedSeriesRootScopeFiles(t, pool, folder, []seriesRootScopeFile{{root, "Season 02/S02E01.mkv"}})
	}
	if err := queue.EnqueueSeriesRoot(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	var deadline time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM series_root_match_queue WHERE media_folder_id = $1`, folder).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	deadline = deadline.Add(seriesRootQueueQuietWindow)
	var err error
	switch completion {
	case "success":
		err = queue.Delete(ctx, folder, root, token)
	case "failure":
		err = queue.UpdateError(ctx, folder, root, token, "interrupted")
	case "release":
		_, err = queue.ReleaseLease(ctx, token)
	}
	if err != nil {
		t.Fatal(err)
	}
	if completion != "expired" && completion != "restore before expiry" {
		token = ""
	}
	var due time.Time
	if err := pool.QueryRow(ctx, `SELECT available_at FROM series_root_match_queue WHERE media_folder_id = $1 AND lease_token = $2`, folder, token).Scan(&due); err != nil || !due.Equal(deadline) {
		t.Fatalf("arrival due %v, want %v: %v", due, deadline, err)
	}
}

func checkRootDelay(t *testing.T, pool *pgxpool.Pool, folder int, want time.Duration) {
	t.Helper()
	var delay float64
	if err := pool.QueryRow(t.Context(), `SELECT EXTRACT(EPOCH FROM available_at - updated_at)::float8
		FROM series_root_match_queue WHERE media_folder_id = $1`, folder).Scan(&delay); err != nil {
		t.Fatal(err)
	}
	if delay != want.Seconds() {
		t.Fatalf("root delay = %v seconds, want %v", delay, want)
	}
}

func checkFilenameLookupFailure(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	series, _, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Lookup")
	folder := insertTestFolder(t, pool, "series")
	seedSeriesRootScopeFiles(t, pool, folder, []seriesRootScopeFile{{"/tv/New", "S01E01.mkv"}})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_number)
		VALUES ($1, '/tv/Lookup/Lookup - 02.mkv', '/tv/Lookup', 1024, $2, 2)`, folder, series); err != nil {
		t.Fatal(err)
	}
	// Break only the available-episode lookup on the discovery connection.
	cfg := pool.Config()
	cfg.MaxConns = 1
	discovery, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer discovery.Close()
	if _, err := discovery.Exec(ctx, `CREATE TEMP TABLE episode_libraries (unavailable int)`); err != nil {
		t.Fatal(err)
	}
	queue := NewSeriesRootMatchQueueRepository(discovery)
	if err := queue.SyncForFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	if n, err := queue.CountByFolder(ctx, folder); err != nil || n != 2 {
		t.Fatalf("want ordinary match and retryable repair, queued %d roots: %v", n, err)
	}
}

func TestSeriesRootRescanRetriesFilenameLinksDB(t *testing.T) {
	t.Run("lookup failure", checkFilenameLookupFailure)
	for _, tc := range []struct {
		name, file string
		number     any
	}{
		{"air date", "Orchard.2024.02.15.mkv", nil},
		{"cleared numbers", "Orchard.S01E02.mkv", nil},
		{"episode only", "Orchard - 02.mkv", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := chainBuiltinTestPool(t)
			series, tvdb, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Orchard")
			folder := insertTestFolder(t, pool, "series")
			root := "/tv/" + series + "/Orchard"
			// A split root's first file belongs to a different series.
			if tc.number == nil {
				other, _, _ := insertRenumberTestSeries(t, pool, 600_000_000, "Other")
				if _, err := pool.Exec(ctx, `
					INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id)
					VALUES ($1, $2, $3, 1024, $4)`, folder, root+"/Other.mkv", root, other); err != nil {
					t.Fatal(err)
				}
			}
			episode := "episode-tvdb-" + tvdb + "-1-2"
			if _, err := pool.Exec(ctx, `
				INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source, air_date)
				VALUES ($1, $2, 1, 2, 'The First Bloom', 'provider', '2024-02-15')`, episode, series); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_number)
				VALUES ($1, $2, $3, 1024, $4, $5)`, folder, root+"/"+tc.file, root, series, tc.number); err != nil {
				t.Fatal(err)
			}
			// A bare number can only identify an episode already available
			// in a library, for example through another version.
			if tc.number != nil {
				if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episode, folder); err != nil {
					t.Fatal(err)
				}
			}
			queue := NewSeriesRootMatchQueueRepository(pool)
			if err := queue.SyncInScope(ctx, folder, root); err != nil {
				t.Fatal(err)
			}
			episodeRepairProcessor(t, pool, queue, folder, root, root)(episode, 2)
			// Neither a shared date nor a number repeated across seasons
			// identifies a single episode.
			if _, err := pool.Exec(ctx, `
				WITH added AS (
					INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source, air_date)
					SELECT $1 || '-' || n, $2, n, 3, 'Another Bloom', 'provider', '2024-02-16'
					FROM generate_series(1,2) n RETURNING content_id
				)
				INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $3 FROM added`, episode, series, folder); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_number)
				VALUES ($1, $2 || '/Orchard.2024.02.16.mkv', $2, 1024, $3, NULL),
				       ($1, $2 || '/Orchard - 03.mkv', $2, 1024, $3, 3)`, folder, root, series); err != nil {
				t.Fatal(err)
			}
			if err := queue.SyncForFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
			if n, err := queue.CountByFolder(ctx, folder); err != nil || n != 0 {
				t.Fatalf("unresolvable filenames queued %d roots: %v", n, err)
			}
		})
	}
}

func TestSeriesRootRescanRetriesSeasonDirectorySpecialDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	series, tvdb, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Specials")
	folder := insertTestFolder(t, pool, "series")
	root := "/tv/" + series
	season := root + "/Season 00"
	episode := "episode-tvdb-" + tvdb + "-0-2"
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source)
		VALUES ($1, $2, 0, 2, 'Special', 'provider')`, episode, series); err != nil {
		t.Fatal(err)
	}
	queue := NewSeriesRootMatchQueueRepository(pool)
	process := episodeRepairProcessor(t, pool, queue, folder, root, season)
	for _, scope := range []string{season, ""} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_number)
			VALUES ($1, $2, $3, 1024, $4, 2)
			ON CONFLICT (file_path) DO UPDATE SET episode_id = NULL, season_number = NULL`, folder, season+"/E02.mkv", root, series); err != nil {
			t.Fatal(err)
		}
		if scope == "" {
			if err := queue.SyncForFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
		} else if err := queue.SyncInScope(ctx, folder, scope); err != nil {
			t.Fatal(err)
		}
		process(episode, 2)
		if err := queue.SyncForFolder(ctx, folder); err != nil {
			t.Fatal(err)
		}
		if n, err := queue.CountByFolder(ctx, folder); err != nil || n != 0 {
			t.Fatalf("repaired special queued %d roots: %v", n, err)
		}
	}
}

func checkInterruptedSpecials(t *testing.T, pool *pgxpool.Pool, folder int, root, season, series, tvdb string, repair func(string, int)) {
	t.Helper()
	ctx := t.Context()
	// Before linking, the scanner stores both season zero and unknown as NULL.
	for i, prefix := range []string{"S00E", "Show.S0E", "Show.S00.E", "Show.0x"} {
		number := 9 + i
		filename := fmt.Sprintf("%s%02d", prefix, number)
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, episode_number)
			VALUES ($1, $2, $3, 1024, $4, $5)`, folder, season+"/"+filename+".mkv", root, series, number); err != nil {
			t.Fatal(err)
		}
		repair(fmt.Sprintf("episode-tvdb-%s-0-%d", tvdb, number), number)
	}
}

func seriesRepairWorker(pool *pgxpool.Pool, queue *SeriesRootMatchQueueRepository) *MatchWorker {
	files := scanner.NewFileRepository(pool)
	service := NewMetadataService(NewChainRepository(pool), nil, nil,
		catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), catalog.NewFolderRepository(pool),
		nil, files, NewSkippedRootRepository(pool), nil, catalog.NewRootClaimRepository(pool))
	worker := NewMatchWorker(service, files, 1, 1, 0)
	worker.SetSeriesRootClaimer(queue, true)
	return worker
}

func episodeRepairProcessor(t *testing.T, pool *pgxpool.Pool, queue *SeriesRootMatchQueueRepository, folder int, root, season string) func(string, int) {
	t.Helper()
	ctx := t.Context()
	worker := seriesRepairWorker(pool, queue)
	return func(episode string, number int) {
		t.Helper()
		// An unchanged scan skips the quiet-window flush before claiming.
		jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder, season, 1, time.Time{})
		if err != nil || len(jobs) != 1 || jobs[0].ObservedRootPath != root || jobs[0].RerunRequested {
			t.Fatalf("want a link repair without a forced rematch, got %+v, %v", jobs, err)
		}
		if _, err := worker.processSeriesRoot(ctx, jobs[0], &sync.Map{}); err != nil {
			t.Fatal(err)
		}
		var linked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM media_files mf
			JOIN episode_libraries el ON el.episode_id = mf.episode_id AND el.media_folder_id = mf.media_folder_id
			WHERE mf.media_folder_id = $1 AND mf.episode_number = $2 AND mf.episode_id = $3
		)`, folder, number, episode).Scan(&linked); err != nil || !linked {
			t.Fatalf("missing episode link or membership for %s: %v", episode, err)
		}
	}
}

func checkUnlistedLibraryOrder(t *testing.T, pool *pgxpool.Pool, queue *SeriesRootMatchQueueRepository, folder int, series string) {
	t.Helper()
	ctx := t.Context()
	// Interrupt the link to S01E06 again, this time with a library preference.
	installation := insertTestInstallation(t, pool, "plugin", true)
	var episode string
	if err := pool.QueryRow(ctx, `
		WITH chain AS (
			INSERT INTO library_provider_chains (media_folder_id, priority, content_level, plugin_installation_id, capability_id)
			VALUES ($1, 0, 'episode', $2, 'tvdb')
		), membership AS (
			INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($3, $1) ON CONFLICT DO NOTHING
		), unlinked AS (
			UPDATE media_files SET episode_id = NULL WHERE content_id = $3 AND episode_number = 6
		)
		UPDATE episodes SET unlisted = true WHERE series_id = $3 AND episode_number = 6
		RETURNING content_id`, folder, installation, series).Scan(&episode); err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{"episode", ""} {
		for _, tc := range []struct {
			order   string
			enabled bool
			want    int
		}{
			{"tmdb", true, 0},
			{"tvdb", false, 0},
			{"tvdb", true, 1},
		} {
			if _, err := pool.Exec(ctx, `
				WITH library AS (
					UPDATE media_folders SET episode_order_provider = $2 WHERE id = $1
				)
				UPDATE library_provider_chains SET content_level = $3, enabled = $4
				WHERE media_folder_id = $1`, folder, tc.order, level, tc.enabled); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := queue.SyncForFolder(ctx, folder); err != nil {
					t.Fatal(err)
				}
				if n, err := queue.CountByFolder(ctx, folder); err != nil || n != tc.want {
					t.Fatalf("chain level %q, order %s, enabled %t queued %d roots, want %d: %v", level, tc.order, tc.enabled, n, tc.want, err)
				}
			}
		}
	}
	root := "/tv/" + series
	episodeRepairProcessor(t, pool, queue, folder, root, root+"/Season 01")(episode, 6)
}

// Queue sync can find a repair that the worker cannot make. The root must back
// off instead of running again on every scan, yet new files and new identity
// work must not wait for that backoff.
func TestSeriesRootUnlinkableRepairBacksOffDB(t *testing.T) {
	t.Run("parked root with different shows", func(t *testing.T) {
		f := newUnlinkableRepair(t, "/tv/Incoming-")
		f.exec(`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, f.root)
		f.addFile("Show.One.S01E01.mkv", 1, 1)
		f.addFile("Show.Two.S01E02.mkv", 1, 2)
		f.scan(false)
		// Park as UpdateFailure does: the last attempt came before parked_at.
		f.exec(`UPDATE series_root_match_queue SET state = 'parked', parked_at = NOW(), available_at = NOW() + INTERVAL '24 hours',
			last_attempted_at = NOW() - INTERVAL '1 second', last_error = 'different series', failure_kind = 'candidate_rejected'
			WHERE media_folder_id = $1`)
		f.scan(false)
		f.attempt()
		f.checkBackedOff("parked", time.Minute)
		var kept bool
		if err := f.pool.QueryRow(t.Context(), `SELECT last_error = 'different series' AND failure_kind = 'candidate_rejected' AND parked_at IS NOT NULL
			FROM series_root_match_queue WHERE media_folder_id = $1`, f.folder).Scan(&kept); err != nil || !kept {
			t.Fatalf("parked failure was replaced: %v", err)
		}

		// Once the backoff ends, a scan tries again and the next wait is longer.
		f.exec(`UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`)
		f.scan(false)
		f.attempt()
		f.checkBackedOff("parked", 2*time.Minute)

		f.addFile("Show.Two.S01E03.mkv", 1, 3)
		f.scan(false)
		if jobs := f.claim(); len(jobs) != 1 || jobs[0].RepairOnly {
			t.Fatalf("new file waited for the repair backoff: %+v", jobs)
		}
		f.exec(`UPDATE series_root_match_queue SET rerun_requested = false, lease_forced_rerun = false WHERE media_folder_id = $1`)
		f.exec(`UPDATE media_files SET missing_since = NOW() WHERE media_folder_id = $1`)
		f.scan(false)
		f.checkGone()
	})

	t.Run("file the linker declines", func(t *testing.T) {
		f := newUnlinkableRepair(t, "/tv/")
		// The stored numbers name an empty special, but the linker rereads
		// season zero from the filename, which has no number.
		f.addFile("Behind the Scenes.mkv", 0, 5)
		f.scan(false)
		f.attempt()
		f.checkBackedOff("pending", time.Minute)

		// The file loses its series, so it needs a match.
		f.exec(`UPDATE media_files SET content_id = NULL WHERE media_folder_id = $1`)
		f.scan(true)
		f.checkRow("pending", seriesRootQueueQuietWindow)
		f.exec(`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1`, f.series)

		f.pinDeadline()
		f.addFile("Orchard.S01E02.mkv", 1, 2)
		f.exec(`UPDATE media_files SET content_id = NULL WHERE media_folder_id = $1 AND season_number = 1`)
		f.scan(true)
		f.checkRow("pending", seriesRootQueueQuietWindow)
		// The finished scan matches its new file now, not on the worker's next round.
		f.pinDeadline()
		f.flush(1)
		f.exec(`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1`, f.series)
		jobs := f.claim()
		if len(jobs) != 1 || !jobs[0].RerunRequested {
			t.Fatalf("new file waited for the repair backoff: %+v", jobs)
		}
		// Only the lease holder can defer. The rematch that lease was for
		// has run, so the retry must not repeat it.
		for _, token := range []string{jobs[0].LeaseToken, "stale", jobs[0].LeaseToken} {
			if err := f.queue.DeferRepair(t.Context(), f.folder, f.root, token); err != nil {
				t.Fatal(err)
			}
			f.checkRow("pending", 2*time.Minute)
		}
		f.pinDeadline()
		f.flush(0)
		f.exec(`UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`)
		if jobs = f.claim(); len(jobs) != 1 || jobs[0].RerunRequested {
			t.Fatalf("repair retry repeats the forced rematch: %+v", jobs)
		}

		// With its numbers cleared the file is no longer a repair, but sync
		// keeps the row for the worker, which links the other file and
		// drops the row.
		f.exec(`UPDATE media_files SET season_number = NULL, episode_number = NULL WHERE media_folder_id = $1 AND season_number = 0`)
		f.process(jobs[0])
		f.checkGone()
	})
}

type unlinkableRepair struct {
	t            *testing.T
	pool         *pgxpool.Pool
	queue        *SeriesRootMatchQueueRepository
	worker       *MatchWorker
	folder       int
	root, series string
}

func newUnlinkableRepair(t *testing.T, rootPrefix string) unlinkableRepair {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	series, _, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Orchard")
	queue := NewSeriesRootMatchQueueRepository(pool)
	return unlinkableRepair{t, pool, queue, seriesRepairWorker(pool, queue), insertTestFolder(t, pool, "series"), rootPrefix + series, series}
}

// exec runs sql with the library ID as $1.
func (f unlinkableRepair) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql, append([]any{f.folder}, args...)...); err != nil {
		f.t.Fatal(err)
	}
}

func (f unlinkableRepair) flush(want int) {
	f.t.Helper()
	if n, err := f.queue.FlushQuietWindow(f.t.Context(), f.folder, ""); err != nil || n != want {
		f.t.Fatalf("flushed %d rows, err %v, want %d", n, err, want)
	}
}

func (f unlinkableRepair) addFile(name string, season, number int) {
	f.t.Helper()
	f.exec(`INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
		VALUES ($1, $2, $3, 1024, $4, $5, $6)`, f.root+"/"+name, f.root, f.series, season, number)
}

func (f unlinkableRepair) scan(scoped bool) {
	f.t.Helper()
	var err error
	if scoped {
		err = f.queue.SyncInScope(f.t.Context(), f.folder, f.root)
	} else {
		err = f.queue.SyncForFolder(f.t.Context(), f.folder)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f unlinkableRepair) claim() []models.SeriesRootMatchJob {
	f.t.Helper()
	jobs, err := f.queue.ClaimByFolderAndPathPrefix(f.t.Context(), f.folder, f.root, 1, time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}
	return jobs
}

func (f unlinkableRepair) process(job models.SeriesRootMatchJob) {
	f.t.Helper()
	if _, err := f.worker.processSeriesRoot(f.t.Context(), job, &sync.Map{}); err != nil {
		f.t.Fatal(err)
	}
}

func (f unlinkableRepair) attempt() {
	f.t.Helper()
	jobs := f.claim()
	if len(jobs) != 1 {
		f.t.Fatalf("claimed %d roots, want one repair", len(jobs))
	}
	f.process(jobs[0])
}

// pinDeadline moves the row's deadline far enough ahead that the test's own
// running time cannot reach it.
func (f unlinkableRepair) pinDeadline() (deadline time.Time) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), `UPDATE series_root_match_queue SET available_at = NOW() + INTERVAL '1 day'
		WHERE media_folder_id = $1 RETURNING available_at`, f.folder).Scan(&deadline); err != nil {
		f.t.Fatal(err)
	}
	return deadline
}

func (f unlinkableRepair) checkReleased(state string) (deadline time.Time) {
	f.t.Helper()
	var gotState, token string
	if err := f.pool.QueryRow(f.t.Context(), `SELECT state, lease_token, available_at
		FROM series_root_match_queue WHERE media_folder_id = $1`, f.folder).Scan(&gotState, &token, &deadline); err != nil {
		f.t.Fatalf("reading the deferred row: %v", err)
	}
	if gotState != state || token != "" {
		f.t.Fatalf("row is %s, lease %q; want %s and no lease", gotState, token, state)
	}
	return deadline
}

// checkRow checks the released row's state and the wait its last write set.
func (f unlinkableRepair) checkRow(state string, wait time.Duration) {
	f.t.Helper()
	f.checkReleased(state)
	checkRootDelay(f.t, f.pool, f.folder, wait)
}

func (f unlinkableRepair) checkBackedOff(state string, wait time.Duration) {
	f.t.Helper()
	f.checkRow(state, wait)
	deadline := f.pinDeadline()
	for _, scoped := range []bool{false, true} {
		f.scan(scoped)
		if jobs := f.claim(); len(jobs) != 0 {
			f.t.Fatal("an unchanged scan ran the failed repair again")
		}
		if got := f.checkReleased(state); !got.Equal(deadline) {
			f.t.Fatalf("an unchanged scan moved the deadline from %s to %s", deadline, got)
		}
	}
}

func (f unlinkableRepair) checkGone() {
	f.t.Helper()
	if n, err := f.queue.CountByFolder(f.t.Context(), f.folder); err != nil || n != 0 {
		f.t.Fatalf("root with nothing left to repair kept %d rows: %v", n, err)
	}
}

package metadata

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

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
			// Another sync finds nothing new. It must leave them due, and not
			// write a library's whole backlog again.
			versions := func() (xmins []string) {
				t.Helper()
				if err := pool.QueryRow(t.Context(), `SELECT array_agg(xmin::text ORDER BY observed_root_path)
					FROM series_root_match_queue WHERE media_folder_id = $1`, folderID).Scan(&xmins); err != nil {
					t.Fatal(err)
				}
				return xmins
			}
			before := versions()
			if err := queue.SyncInScope(t.Context(), folderID, tc.scope); err != nil {
				t.Fatal(err)
			}
			if after := versions(); !slices.Equal(after, before) {
				t.Errorf("a sync with nothing new wrote the rows again: versions %v, then %v", before, after)
			}
			// A new episode gives a show the matcher gave up on another try, once
			// no more files have arrived for a while.
			if _, err := pool.Exec(t.Context(), `UPDATE series_root_match_queue
				SET state = 'parked', parked_at = NOW() WHERE media_folder_id = $1 AND observed_root_path = $2`, folderID, showA); err != nil {
				t.Fatal(err)
			}
			seedSeriesRootScopeFiles(t, pool, folderID, []seriesRootScopeFile{{showA, "Season 01/ep3.mkv"}})
			if err := queue.SyncInScope(t.Context(), folderID, tc.scope); err != nil {
				t.Fatal(err)
			}
			if n, err := queue.FlushQuietWindow(t.Context(), folderID, tc.scope); err != nil || n != 1 {
				t.Fatalf("%d shows wait for more files after a new episode, want its own only: %v", n, err)
			}
			jobs, err := queue.ClaimByFolderAndPathPrefix(t.Context(), folderID, tc.scope, len(tc.want), time.Time{})
			if err != nil || len(jobs) != len(tc.want) {
				t.Fatalf("claimed %d roots, want %d: %v", len(jobs), len(tc.want), err)
			}
		})
	}
}

// A job gives a file its series before it links the file's episode. If it stops
// or fails in between, the file no longer needs a match, so only the job's queue
// row can bring the episode back. The row has to outlive the next scan, and go
// once the file is linked.
func TestUnfinishedSeriesRootJobLinksLaterDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	files := scanner.NewFileRepository(pool)
	queue := NewSeriesRootMatchQueueRepository(pool)

	for _, tc := range []struct {
		name, file      string
		season, episode any
		linkFails       bool
	}{
		{name: "stopped before linking", file: "S01E02.mkv", season: 1, episode: 2},
		// A by-date file is linked on its own, outside the bulk link.
		{name: "one file failed to link", file: "Show 2024-05-03.mkv", linkFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			series, _, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Show")
			folder := insertTestFolder(t, pool, "series")
			root, episode := "/tv/"+series, "episode-"+series
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source, air_date)
				VALUES ($1, $2, 1, 2, 'Second', 'provider', '2024-05-03')`, episode, series)
			exec(`INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, season_number, episode_number, base_type)
				VALUES ($1, $2, $3, 1024, $4, $5, 'series')`, folder, root+"/"+tc.file, root, tc.season, tc.episode)

			service := NewMetadataService(NewChainRepository(pool), nil, nil,
				catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool),
				catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
				catalog.NewLibraryItemRepository(pool), catalog.NewFolderRepository(pool),
				nil, files, NewSkippedRootRepository(pool), nil, catalog.NewRootClaimRepository(pool))
			service.hooks.createOrFindSkeleton = func(context.Context, *models.MediaFile, int) (*skeletonResult, error) {
				return &skeletonResult{ContentID: series, ItemStatus: "matched"}, nil
			}
			worker := NewMatchWorker(service, files, 1, 1, 0)
			worker.SetSeriesRootClaimer(queue, true)

			// scan syncs the queue as an unchanged rescan does, then claims
			// whatever is left once every wait has passed.
			scan := func() []models.SeriesRootMatchJob {
				t.Helper()
				if err := queue.SyncInScope(ctx, folder, root); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`, folder)
				jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder, root, 5, time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				return jobs
			}
			linked := func() (inSeries, hasEpisode bool) {
				t.Helper()
				if err := pool.QueryRow(ctx, `SELECT COALESCE(mf.content_id = $2, false), el.episode_id IS NOT NULL
					FROM media_files mf
					LEFT JOIN episode_libraries el ON el.episode_id = mf.episode_id AND el.media_folder_id = mf.media_folder_id
					WHERE mf.media_folder_id = $1`, folder, series).Scan(&inSeries, &hasEpisode); err != nil {
					t.Fatal(err)
				}
				return inSeries, hasEpisode
			}

			if err := queue.SyncInScope(ctx, folder, root); err != nil {
				t.Fatal(err)
			}
			// An earlier attempt was rejected. This one gets further, so its
			// row must not still count as rejected.
			exec(`UPDATE series_root_match_queue SET attempt_count = 1, deterministic_attempt_count = 1,
				last_attempted_at = NOW(), failure_kind = 'no_candidates' WHERE media_folder_id = $1`, folder)
			jobs := scan()
			if tc.linkFails {
				exec(fmt.Sprintf(`CREATE FUNCTION fail_link_%[1]d() RETURNS trigger LANGUAGE plpgsql AS
					$$ BEGIN RAISE deadlock_detected; END $$`, folder))
				exec(fmt.Sprintf(`CREATE TRIGGER fail_link_%[1]d BEFORE UPDATE OF episode_id ON media_files FOR EACH ROW
					WHEN (NEW.media_folder_id = %[1]d AND NEW.episode_id IS NOT NULL) EXECUTE FUNCTION fail_link_%[1]d()`, folder))
				dropTrigger := fmt.Sprintf(`DROP FUNCTION IF EXISTS fail_link_%d() CASCADE`, folder)
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), dropTrigger) })
				// One show's failure must not stop the rest of the batch.
				if _, err := worker.processSeriesRoots(ctx, jobs); err != nil {
					t.Fatalf("a failed link failed the batch: %v", err)
				}
				exec(dropTrigger)
				var waits, swept bool
				if err := pool.QueryRow(ctx, `SELECT q.failure_kind = 'provider_transient' AND q.lease_token = '' AND q.available_at > NOW(),
						mi.episode_metadata_last_checked_at IS NOT NULL
					FROM series_root_match_queue q, media_items mi
					WHERE q.media_folder_id = $1 AND mi.content_id = $2`, folder, series).Scan(&waits, &swept); err != nil {
					t.Fatal(err)
				}
				if !waits || !swept {
					t.Fatalf("after a failed link the job waits to retry = %v, the show's other episodes were checked for a refresh = %v", waits, swept)
				}
			} else {
				stopped, stop := context.WithCancel(ctx)
				service.hooks.ensureSeriesEpisodeLinks = func(ctx context.Context, _ string) error {
					stop()
					return ctx.Err()
				}
				if _, err := worker.processSeriesRoots(stopped, jobs); err == nil {
					t.Fatal("the job did not stop")
				}
				service.hooks.ensureSeriesEpisodeLinks = nil
			}
			if inSeries, hasEpisode := linked(); !inSeries || hasEpisode {
				t.Fatalf("unfinished job left series %v, episode %v; want a series and no episode", inSeries, hasEpisode)
			}

			jobs = scan()
			if len(jobs) != 1 || jobs[0].RerunRequested {
				t.Fatalf("rescan claimed %+v, want the unfinished job without a new match", jobs)
			}
			if _, err := worker.processSeriesRoots(ctx, jobs); err != nil {
				t.Fatal(err)
			}
			if _, hasEpisode := linked(); !hasEpisode {
				t.Fatal("the retried job did not link the episode")
			}
			// Only the first job records the folder's owner, so it must do so
			// before it can fail to link.
			var owner string
			if err := pool.QueryRow(ctx, `SELECT content_id FROM media_item_roots
				WHERE media_folder_id = $1 AND canonical_root_path = $2`, folder, root).Scan(&owner); err != nil || owner != series {
				t.Fatalf("folder owner = %q, want %q: %v", owner, series, err)
			}
			if jobs := scan(); len(jobs) != 0 {
				t.Fatalf("a finished job stayed queued: %+v", jobs)
			}
		})
	}
}

// TestSeriesRootSyncInScopePrunesWithoutReadingLibraryDB covers the rows a scoped
// sync removes: matched shows with a file in scope and shows without files. Adding
// one season must also not read every file while many shows wait in the queue.
func TestSeriesRootSyncInScopePrunesWithoutReadingLibraryDB(t *testing.T) {
	shared := chainBuiltinTestPool(t)
	ctx := t.Context()
	// One connection, so its own flush publishes everything the sync read.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open single connection pool: %v", err)
	}
	t.Cleanup(pool.Close)

	const waiting, filesPerShow = 1000, 10
	folderID := insertTestFolder(t, pool, "series")
	base := fmt.Sprintf("/series-root-prune-%d", time.Now().UnixNano())
	item := fmt.Sprintf("series-root-prune-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', 'Prune', 'matched')`, item); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	t.Cleanup(func() {
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id)
		SELECT $1, root || '/Season 01/e' || e || '.mkv', root, 1, owner
		FROM (SELECT $2 || '/Waiting ' || n AS root, NULL AS owner FROM generate_series(1, $3::int) n
			UNION ALL SELECT $2 || '/' || name, $5 FROM unnest(ARRAY['In scope', 'Elsewhere']) name) shows,
			generate_series(1, $4::int) e`, folderID, base, waiting, filesPerShow, item); err != nil {
		t.Fatalf("seed files: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO series_root_match_queue (media_folder_id, observed_root_path)
		SELECT DISTINCT media_folder_id, observed_root_path FROM media_files WHERE media_folder_id = $1
		UNION ALL SELECT $1, $2 || '/Gone'`, folderID, base); err != nil {
		t.Fatalf("seed queue: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files, series_root_match_queue`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	rowsRead := func() (n int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatalf("flush statistics: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT seq_tup_read + COALESCE(idx_tup_fetch, 0)
			FROM pg_stat_user_tables WHERE relname = 'media_files'`).Scan(&n); err != nil {
			t.Fatalf("read statistics: %v", err)
		}
		return n
	}
	before := rowsRead()
	if err := NewSeriesRootMatchQueueRepository(pool).SyncInScope(ctx, folderID, base+"/In scope/Season 01"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// The check for shows without files may read one row of each queued show.
	if read := rowsRead() - before; read > waiting+20*filesPerShow {
		t.Errorf("syncing one season read %d of %d file rows", read, (waiting+2)*filesPerShow)
	}
	var queued, others int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE observed_root_path = $2 || '/Elsewhere')
		FROM series_root_match_queue WHERE media_folder_id = $1`, folderID, base).Scan(&queued, &others); err != nil {
		t.Fatalf("read queue: %v", err)
	}
	if queued != waiting+1 || others != 1 {
		t.Errorf("%d shows stay queued, %d of them the matched one outside the scope; want %d and 1", queued, others, waiting+1)
	}
}

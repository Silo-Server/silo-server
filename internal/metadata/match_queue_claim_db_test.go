package metadata

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// claimTestQueue is one match queue as the claim tests use it.
type claimTestQueue struct {
	folderType, baseType, table string
	ofFile                      string // whether a row (q) is for a file (mf)
	enqueue                     string // the unqueued files of library $1
	// claims returns a drain's claim, which reports the roots of its jobs.
	claims func(ctx context.Context, folderID int, path string, attemptBefore time.Time) func() ([]string, error)
	// release gives up one job of the last claim.
	release func(ctx context.Context) (int, error)
}

func claimTestQueues(pool *pgxpool.Pool) []claimTestQueue {
	movies := NewMovieMatchQueueRepository(pool, scannerrepo.NewFileRepository(pool))
	series := NewSeriesRootMatchQueueRepository(pool)
	var movie models.MovieMatchJob
	var show models.SeriesRootMatchJob
	return []claimTestQueue{
		{"movies", "movie", "movie_match_queue", "q.media_file_id = mf.id",
			`INSERT INTO movie_match_queue (media_file_id, media_folder_id)
				SELECT id, media_folder_id FROM media_files WHERE media_folder_id = $1 ON CONFLICT DO NOTHING`,
			func(ctx context.Context, folderID int, path string, attemptBefore time.Time) func() ([]string, error) {
				claim := movies.ClaimsByFolderAndPathPrefix(ctx, folderID, path, attemptBefore)
				return func() (roots []string, err error) {
					jobs, err := claim(ctx, 1)
					for _, movie = range jobs {
						roots = append(roots, movie.File.ObservedRootPath)
					}
					return roots, err
				}
			},
			func(ctx context.Context) (int, error) { return movies.Release(ctx, movie.File.ID, movie.LeaseToken) }},
		{"series", "series", "series_root_match_queue", "q.observed_root_path = mf.observed_root_path",
			`INSERT INTO series_root_match_queue (media_folder_id, observed_root_path)
				SELECT media_folder_id, observed_root_path FROM media_files WHERE media_folder_id = $1 ON CONFLICT DO NOTHING`,
			func(ctx context.Context, folderID int, path string, attemptBefore time.Time) func() ([]string, error) {
				claim := series.ClaimsByFolderAndPathPrefix(ctx, folderID, path, attemptBefore)
				return func() (roots []string, err error) {
					jobs, err := claim(ctx, 1)
					for _, show = range jobs {
						roots = append(roots, show.ObservedRootPath)
					}
					return roots, err
				}
			},
			func(ctx context.Context) (int, error) {
				return series.Release(ctx, show.MediaFolderID, show.ObservedRootPath, show.LeaseToken)
			}},
	}
}

func seedClaimLibrary(t *testing.T, pool *pgxpool.Pool, queue claimTestQueue) (folderID int, root string) {
	t.Helper()
	root = fmt.Sprintf("/test/claims-%s-%d", queue.folderType, time.Now().UnixNano())
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
		VALUES ($1, $2, true) RETURNING id`, queue.folderType, root).Scan(&folderID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	return folderID, root
}

// seedClaimTitles queues titles from..to of dir, one file each.
func seedClaimTitles(t *testing.T, pool *pgxpool.Pool, queue claimTestQueue, folderID int, dir string, from, to int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_files
			(media_folder_id, file_path, observed_root_path, canonical_root_path, base_type, file_size)
		SELECT $1, $2 || '/Title ' || n || '/Title.mkv', $2 || '/Title ' || n, $2 || '/Title ' || n, $3, n
		FROM generate_series($4::int, $5::int) n ORDER BY n`, folderID, dir, queue.baseType, from, to); err != nil {
		t.Fatalf("seed files: %v", err)
	}
	if _, err := pool.Exec(t.Context(), queue.enqueue, folderID); err != nil {
		t.Fatalf("seed queue: %v", err)
	}
}

// A scan works through its folder's backlog one title at a time, beside the
// backlog of the library's other folders. A claim that reads either backlog
// makes matching quadratic in the library's size.
func TestMatchClaimReadsOnlyWhatItLeasesDB(t *testing.T) {
	shared := chainBuiltinTestPool(t)
	ctx := t.Context()
	const backlog, batches, batch = 2000, 5, 8

	// One connection, so its own flush publishes everything a claim read, and
	// Postgres soon settles on the plans it keeps.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open single connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, queue := range claimTestQueues(pool) {
		t.Run(queue.folderType, func(t *testing.T) {
			folderID, root := seedClaimLibrary(t, shared, queue)
			seedClaimTitles(t, shared, queue, folderID, root+"/large", 1, backlog)
			seedClaimTitles(t, shared, queue, folderID, root+"/small", 1, batches*batch)
			if _, err := shared.Exec(ctx, `INSERT INTO skipped_media_roots
					(media_folder_id, root_path, reason, sample_file_path, file_count)
				SELECT $1, $2 || '/Other ' || n, 'no_provider_id', '', 1
				FROM generate_series(1, $3::int) n`, folderID, root, backlog); err != nil {
				t.Fatalf("seed skipped roots: %v", err)
			}
			if _, err := shared.Exec(ctx, `ANALYZE media_files, skipped_media_roots, `+queue.table); err != nil {
				t.Fatalf("analyze: %v", err)
			}

			rowsRead := func() (n int) {
				t.Helper()
				if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
					t.Fatalf("flush statistics: %v", err)
				}
				if err := pool.QueryRow(ctx, `SELECT sum(seq_tup_read + COALESCE(idx_tup_fetch, 0))
					FROM pg_stat_user_tables WHERE relname IN ('media_files', 'skipped_media_roots', $1)`,
					queue.table).Scan(&n); err != nil {
					t.Fatalf("read statistics: %v", err)
				}
				return n
			}
			for _, dir := range []string{root + "/small", root + "/large"} {
				scan, scanStart := WithMatchQueueLists(ctx), time.Now()
				before := rowsRead()
				for range batches {
					claim := queue.claims(scan, folderID, dir, scanStart)
					for range batch {
						if roots, err := claim(); err != nil || len(roots) != 1 {
							t.Fatalf("claimed %v, want one title: %v", roots, err)
						}
					}
				}
				// Listing the folder once reads each queued title and its file.
				if read := rowsRead() - before; read > 3*backlog {
					t.Errorf("claiming %d titles of %s beside %d others read %d rows", batches*batch, dir, backlog, read)
				}
			}
			// Every title that fails to match is released.
			before := rowsRead()
			if released, err := queue.release(ctx); err != nil || released != 1 {
				t.Fatalf("released %d jobs: %v", released, err)
			}
			if read := rowsRead() - before; read > 20 {
				t.Errorf("releasing one of %d titles read %d rows", backlog, read)
			}
		})
	}
}

// A scan lists its folder's due titles and leases them one by one. Much can
// happen to a title in between.
func TestMatchClaimChecksListedTitlesAgainDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	for _, queue := range claimTestQueues(pool) {
		t.Run(queue.folderType, func(t *testing.T) {
			folderID, root := seedClaimLibrary(t, pool, queue)
			dir := root + "/scanned"
			title := func(n int) string { return fmt.Sprintf("%s/Title %d", dir, n) }
			seedClaimTitles(t, pool, queue, folderID, dir, 1, 7)

			scanStart := time.Now()
			claim := queue.claims(ctx, folderID, dir, scanStart)
			got, err := claim()
			if err != nil {
				t.Fatal(err)
			}
			queueRow := `q.media_folder_id = @folder AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.observed_root_path = @root
				AND q.media_folder_id = mf.media_folder_id AND ` + queue.ofFile + `)`
			for n, change := range map[int]string{
				2: `UPDATE media_files SET file_path = @moved || '/Title.mkv', observed_root_path = @moved, canonical_root_path = @moved WHERE observed_root_path = @root`,
				3: `WITH ignored AS (INSERT INTO media_items (content_id, type, title, status, match_ignored_at) VALUES (@root, @type, 'Ignored', 'unmatched', NOW()) RETURNING content_id)
					UPDATE media_files SET content_id = ignored.content_id FROM ignored WHERE observed_root_path = @root`,
				4: `UPDATE ` + queue.table + ` q SET last_attempted_at = NOW() WHERE ` + queueRow,
				5: `UPDATE ` + queue.table + ` q SET available_at = NOW() + interval '1 hour' WHERE ` + queueRow,
			} {
				if tag, err := pool.Exec(ctx, change, pgx.NamedArgs{
					"root": title(n), "moved": fmt.Sprintf("%s/elsewhere/Title %d", root, n),
					"folder": folderID, "type": queue.baseType,
				}); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("change title %d: %v, %v", n, tag, err)
				}
			}
			// Another server takes title 6, and the scan finds title 8.
			if roots, err := queue.claims(ctx, folderID, title(6), scanStart)(); err != nil || !slices.Equal(roots, []string{title(6)}) {
				t.Fatalf("other server claimed %v: %v", roots, err)
			}
			seedClaimTitles(t, pool, queue, folderID, dir, 8, 8)

			for {
				roots, err := claim()
				if err != nil {
					t.Fatal(err)
				}
				if len(roots) == 0 {
					break
				}
				got = append(got, roots...)
			}
			if want := []string{title(1), title(7), title(8)}; !slices.Equal(got, want) {
				t.Errorf("claimed %v, want %v", got, want)
			}
		})
	}
}

// A sync of the library holds many titles at once. A scan must neither wait for
// it nor end while a title behind those is free.
func TestMatchClaimFindsTitlesBehindLockedOnesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	const locked = 120
	for _, queue := range claimTestQueues(pool) {
		t.Run(queue.folderType, func(t *testing.T) {
			folderID, root := seedClaimLibrary(t, pool, queue)
			seedClaimTitles(t, pool, queue, folderID, root, 1, locked)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // The test only needs its locks gone.
			if _, err := tx.Exec(ctx, `SELECT 1 FROM `+queue.table+` WHERE media_folder_id = $1 FOR UPDATE`, folderID); err != nil {
				t.Fatal(err)
			}
			seedClaimTitles(t, pool, queue, folderID, root+"/free", 1, 2)
			// Title 1 is due after title 2, so that the queue's order isn't that of the keys.
			if _, err := pool.Exec(ctx, `UPDATE `+queue.table+` q SET available_at = clock_timestamp() FROM media_files mf
				WHERE mf.observed_root_path = $1 AND q.media_folder_id = mf.media_folder_id
				  AND `+queue.ofFile, root+"/free/Title 1"); err != nil {
				t.Fatal(err)
			}

			claim := queue.claims(ctx, folderID, root, time.Now())
			for _, want := range [][]string{{root + "/free/Title 2"}, {root + "/free/Title 1"}, nil} {
				if got, err := claim(); err != nil || !slices.Equal(got, want) {
					t.Fatalf("claimed %v, want %v: %v", got, want, err)
				}
			}
		})
	}
}

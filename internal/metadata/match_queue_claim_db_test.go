package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// A first scan claims a few titles at a time until its backlog is empty, so a
// claim that reads the backlog makes matching quadratic in the library's size.
func TestMatchClaimReadsOnlyWhatItLeasesDB(t *testing.T) {
	shared := chainBuiltinTestPool(t)
	ctx := t.Context()
	const backlog, limit = 2000, 4

	// One connection, so its own flush publishes everything a claim read.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open single connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	movies := NewMovieMatchQueueRepository(pool, scannerrepo.NewFileRepository(pool))
	series := NewSeriesRootMatchQueueRepository(pool)

	for _, queue := range []struct {
		folderType, baseType, table, enqueue string
		claim                                func(folderID int, path string) (int, error)
	}{
		{"movies", "movie", "movie_match_queue",
			`INSERT INTO movie_match_queue (media_file_id, media_folder_id)
				SELECT id, media_folder_id FROM media_files WHERE media_folder_id = $1`,
			func(folderID int, path string) (int, error) {
				jobs, err := movies.ClaimByFolderAndPathPrefix(ctx, folderID, path, limit, time.Now().Add(time.Minute))
				return len(jobs), err
			}},
		{"series", "series", "series_root_match_queue",
			`INSERT INTO series_root_match_queue (media_folder_id, observed_root_path)
				SELECT media_folder_id, observed_root_path FROM media_files WHERE media_folder_id = $1`,
			func(folderID int, path string) (int, error) {
				jobs, err := series.ClaimByFolderAndPathPrefix(ctx, folderID, path, limit, time.Now().Add(time.Minute))
				return len(jobs), err
			}},
	} {
		t.Run(queue.folderType, func(t *testing.T) {
			root := fmt.Sprintf("/test/claim-reads-%s-%d", queue.folderType, time.Now().UnixNano())
			var folderID int
			if err := shared.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled)
				VALUES ($1, $2, true) RETURNING id`, queue.folderType, root).Scan(&folderID); err != nil {
				t.Fatalf("seed library: %v", err)
			}
			t.Cleanup(func() {
				_, _ = shared.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
				_, _ = shared.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
			})
			if _, err := shared.Exec(ctx, `INSERT INTO media_files
					(media_folder_id, file_path, observed_root_path, canonical_root_path, base_type, file_size)
				SELECT $1, $2 || '/Title ' || n || '/Title.mkv', $2 || '/Title ' || n, $2 || '/Title ' || n, $3, n
				FROM generate_series(1, $4::int) n`, folderID, root, queue.baseType, backlog); err != nil {
				t.Fatalf("seed files: %v", err)
			}
			if _, err := shared.Exec(ctx, queue.enqueue, folderID); err != nil {
				t.Fatalf("seed queue: %v", err)
			}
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
			for _, scope := range []struct {
				path string
				want int
			}{{root, limit}, {fmt.Sprintf("%s/Title %d", root, backlog-1), 1}} {
				before := rowsRead()
				got, err := queue.claim(folderID, scope.path)
				if err != nil {
					t.Fatalf("claim: %v", err)
				}
				if got != scope.want {
					t.Fatalf("claimed %d titles, want %d", got, scope.want)
				}
				// One show's claim still checks each queued root against its scope.
				if scope.want == 1 && queue.folderType == "series" {
					continue
				}
				if read := rowsRead() - before; read > 20*limit {
					t.Errorf("claiming %d of %d titles read %d rows", scope.want, backlog, read)
				}
			}
		})
	}
}

// A scan ends before its titles are matched. Nothing but matching can then
// tell Postgres about them, and the next scan joins them.
func TestMatchingRefreshesStatisticsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("match-statistics-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, prefix)
	})
	if _, err := pool.Exec(ctx, `ANALYZE media_files, media_items`); err != nil {
		t.Fatal(err)
	}
	var files, titles int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM media_files), (SELECT count(*) FROM media_items)`).Scan(&files, &titles); err != nil {
		t.Fatal(err)
	}
	// The import adds more titles than there were, in one last burst that the
	// session has not reported to Postgres when matching ends.
	titles += 500
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) SELECT $1 || n, 'movie', 'Title' FROM generate_series(1, $2::int) n`, prefix, titles); err != nil {
		t.Fatal(err)
	}

	// A disabled library's files need no provider, and count all the same.
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, false) RETURNING id`, prefix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID) })
	lister := newFakeFileRepo()
	for i := range max(200, files) {
		lister.groupFiles[prefix] = append(lister.groupFiles[prefix], &models.MediaFile{ID: i + 1, MediaFolderID: folderID})
	}
	worker := NewMatchWorker(&MetadataService{dbPool: pool, folderRepo: catalog.NewFolderRepository(pool)}, lister, 4, 100, 0)
	if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folderID, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	var counted int
	if err := pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'media_items'::regclass`).Scan(&counted); err != nil {
		t.Fatal(err)
	}
	if counted < titles {
		t.Errorf("Postgres counts %d titles after matching, want at least %d", counted, titles)
	}
}

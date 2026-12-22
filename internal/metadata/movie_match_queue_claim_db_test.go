package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// A first scan claims a few movies at a time until its backlog is empty, so a
// claim that reads the backlog makes matching quadratic in the library's size.
func TestMovieClaimReadsOnlyWhatItLeasesDB(t *testing.T) {
	shared := chainBuiltinTestPool(t)
	ctx := t.Context()
	const backlog, limit = 600, 4
	root := fmt.Sprintf("/test/claim-reads-%d", time.Now().UnixNano())

	var folderID int
	if err := shared.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled)
		VALUES ('movies', $1, true) RETURNING id`, root).Scan(&folderID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	for _, seed := range []string{
		`INSERT INTO media_files (media_folder_id, file_path, observed_root_path, canonical_root_path, base_type, file_size)
			SELECT $1, $2 || '/Movie ' || n || '/Movie.mkv', $2 || '/Movie ' || n, $2 || '/Movie ' || n, 'movie', n
			FROM generate_series(1, $3::int) n`,
		`INSERT INTO movie_match_queue (media_file_id, media_folder_id)
			SELECT id, media_folder_id FROM media_files WHERE media_folder_id = $1 AND $2 <> '' AND $3::int > 0`,
		`INSERT INTO skipped_media_roots (media_folder_id, root_path, reason, sample_file_path, file_count)
			SELECT $1, $2 || '/Other ' || n, 'no_provider_id', '', 1 FROM generate_series(1, $3::int) n`,
	} {
		if _, err := shared.Exec(ctx, seed, folderID, root, backlog); err != nil {
			t.Fatalf("seed backlog: %v", err)
		}
	}
	if _, err := shared.Exec(ctx, `ANALYZE media_files, movie_match_queue, skipped_media_roots`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	// One connection, so its own flush publishes everything the claim read.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open single connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	rowsRead := func() (n int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatalf("flush statistics: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT sum(seq_tup_read + COALESCE(idx_tup_fetch, 0))
			FROM pg_stat_user_tables WHERE relname IN ('media_files', 'skipped_media_roots')`).Scan(&n); err != nil {
			t.Fatalf("read statistics: %v", err)
		}
		return n
	}

	queue := NewMovieMatchQueueRepository(pool, scannerrepo.NewFileRepository(pool))
	before := rowsRead()
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folderID, root, limit, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(jobs) != limit {
		t.Fatalf("claimed %d movies, want %d", len(jobs), limit)
	}
	if read := rowsRead() - before; read > 10*limit {
		t.Fatalf("claiming %d movies read %d file and skipped-root rows from a backlog of %d", limit, read, backlog)
	}
}

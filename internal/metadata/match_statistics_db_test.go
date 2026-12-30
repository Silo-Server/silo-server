package metadata_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// oneFileQueue holds one file for each pass.
type oneFileQueue struct {
	metadata.MovieFileClaimer
	claimed bool
}

func (q *oneFileQueue) ClaimByFolderAndPathPrefix(_ context.Context, folderID int, _ string, _ int, _ time.Time) ([]models.MovieMatchJob, error) {
	q.claimed = !q.claimed
	if !q.claimed {
		return nil, nil
	}
	return []models.MovieMatchJob{{File: &models.MediaFile{ID: 1, MediaFolderID: folderID}}}, nil
}

// A scan ends before its titles are matched. Nothing but matching can then
// tell Postgres about them, and the next scan joins them.
func TestMatchingRefreshesStatisticsDB(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, scanCostClone(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	files := scanner.NewFileRepository(pool)
	service := metadata.NewMetadataService(nil, nil, nil, catalog.NewItemRepository(pool), nil, nil, nil, nil,
		catalog.NewFolderRepository(pool), nil, files, nil, nil, nil)
	worker := metadata.NewMatchWorker(service, files, 1, 10, 0)
	worker.SetMovieFileClaimer(&oneFileQueue{})

	// The file of a disabled library needs no provider.
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', 'Movies', false) RETURNING id`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE media_items SET (autovacuum_enabled = false)`); err != nil {
		t.Fatal(err)
	}
	// The second time, Postgres has already counted the titles of an import.
	for _, titles := range []float64{2000, 10000} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title)
			SELECT 'title-' || n, 'movie', 'Title' FROM generate_series((SELECT count(*) + 1 FROM media_items), $1::int) n`, titles); err != nil {
			t.Fatal(err)
		}
		if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folderID, "/movies", time.Now()); err != nil {
			t.Fatal(err)
		}
		var counted float64
		if err := pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'media_items'::regclass`).Scan(&counted); err != nil {
			t.Fatal(err)
		}
		if counted < titles {
			t.Errorf("Postgres counts %.0f titles after matching, want %.0f", counted, titles)
		}
	}
}

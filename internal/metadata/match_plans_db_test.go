package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// Matching runs these statements for every movie. Postgres plans one again each
// time unless a plan that fits any values looks as cheap as one for these, and
// then planning costs more than running them.
func TestMatchStatementsKeepTheirPlanDB(t *testing.T) {
	const movies = 1000
	shared := chainBuiltinTestPool(t)
	ctx := t.Context()
	// One connection, because each keeps its own plans.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open single connection pool: %v", err)
	}
	t.Cleanup(pool.Close)

	root := fmt.Sprintf("/test/match-plans-%d", time.Now().UnixNano())
	var folderID int
	if err := shared.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, root).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, root)
	})
	for _, seed := range []string{
		`INSERT INTO media_folder_paths (media_folder_id, path) SELECT $1::int, $2::text WHERE $3::int > 0`,
		`INSERT INTO media_files (media_folder_id, file_path, base_type, file_size) SELECT $1::int, $2 || '/' || n || '.mkv', 'movie', n FROM generate_series(1, $3::int) n`,
		`INSERT INTO movie_match_queue (media_file_id, media_folder_id) SELECT id, media_folder_id FROM media_files WHERE media_folder_id = $1 AND $2 <> '' AND $3::int > 0`,
		`INSERT INTO media_items (content_id, type, title, status, tmdb_id) SELECT $2 || n, 'movie', 'Title', 'matched', $2 || n FROM generate_series(1, $3::int) n WHERE $1::int > 0`,
		`INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) SELECT $2 || n, 'movie', 'tmdb', $2 || n FROM generate_series(1, $3::int) n WHERE $1::int > 0`,
	} {
		if _, err := shared.Exec(ctx, seed, folderID, root, movies); err != nil {
			t.Fatalf("%s: %v", seed, err)
		}
	}
	if _, err := shared.Exec(ctx, `ANALYZE media_folders, media_files, movie_match_queue, skipped_media_roots,
		media_items, media_item_provider_ids, local_sidecar_fingerprints`); err != nil {
		t.Fatal(err)
	}

	files := scannerrepo.NewFileRepository(pool)
	worker := NewMatchWorker(&MetadataService{dbPool: pool, folderRepo: catalog.NewFolderRepository(pool)}, nil, 1, 1, 0)
	worker.SetMovieFileClaimer(NewMovieMatchQueueRepository(pool, files))
	claim := worker.scopedMovieClaim(ctx, folderID, root, time.Now())
	items, providerIDs := catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool)
	// Postgres considers keeping a plan after five for given values. It starts
	// over when another test analyzes a table, so leave room for that.
	for n := 1; n <= 30; n++ {
		id := fmt.Sprintf("%s%d", root, n)
		if jobs, err := claim(ctx, 1); err != nil || len(jobs) != 1 {
			t.Fatalf("claimed %d movies: %v", len(jobs), err)
		}
		if _, err := items.GetByExternalID(ctx, id, "", "", "movie"); err != nil {
			t.Fatal(err)
		}
		if got, err := providerIDs.FindContentIDByProviderIDs(ctx, map[string]string{"tmdb": id, "imdb": id}, "movie", ""); err != nil || got != id {
			t.Fatalf("the item with ID %s is %q, %v", id, got, err)
		}
		record := localSidecarRecord{FolderID: folderID, TargetType: "item", ContentID: id, ItemID: id, Fingerprint: "f"}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return storeRecords(ctx, tx, []localSidecarRecord{record}, localSidecarReplace)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, statement := range map[string]string{
		"claim":                     `%WITH candidates AS (%FROM movie_match_queue q%`,
		"claimed file":              `%FROM media_files%WHERE id = %`,
		"item by external ID":       `SELECT%FROM media_items WHERE tmdb_id = %`,
		"item by provider IDs":      `%WITH requested(%`,
		"sidecar fingerprint write": `%INSERT INTO local_sidecar_fingerprints%`,
	} {
		var kept, own int
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(generic_plans), 0), COALESCE(sum(custom_plans), 0) FROM pg_prepared_statements WHERE statement LIKE $1 AND statement NOT LIKE '%pg_prepared_statements%'`, statement).Scan(&kept, &own); err != nil {
			t.Fatal(err)
		}
		if kept == 0 {
			t.Errorf("the %s was planned again each time (%d plans)", name, own)
		}
	}
}

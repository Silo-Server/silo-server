package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// smallPool returns a pool of size connections, with the first one open so
// that a test's deadline does not cover connecting.
func smallPool(t *testing.T, size int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	config := chainBuiltinTestPool(t).Config()
	config.MaxConns = size
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	return pool
}

// addToLibrary puts a series in a new library that picks an episode order
// provider, "" for none.
func addToLibrary(t *testing.T, pool *pgxpool.Pool, series, provider string, sortOrder int, enabled bool) int {
	t.Helper()
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET episode_order_provider = $2, sort_order = $3, enabled = $4 WHERE id = $1`,
		folder, provider, sortOrder, enabled); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}
	return folder
}

// A transaction that writes a show's episodes runs on the connection it holds.
// One that asked the pool for another would wait forever once every connection
// is in such a transaction. The order check in it also has to give the answer
// the refresh read before it.
func TestEpisodeOrderTransactionsNeedOneConnectionDB(t *testing.T) {
	admin := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(admin)
	series, _, nonce := insertRenumberTestSeries(t, admin, 610_000_000, "One connection show")
	seedEpisodeRows(t, f, series, "o1", "o2")
	addToLibrary(t, admin, series, "tmdb", 1, false)
	addToLibrary(t, admin, series, "", 2, true)
	addToLibrary(t, admin, series, "tmdb", 4, true)
	folder := addToLibrary(t, admin, series, "tvdb", 3, true)
	root := fmt.Sprintf("/tv/one-connection-%d", nonce)
	if _, err := admin.Exec(t.Context(), `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folder, root); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id) VALUES ($1, $2, 1, $3)`,
		folder, root+"/Show/Season 01/Show - S01E01.mkv", series); err != nil {
		t.Fatal(err)
	}
	follows := func() context.Context {
		provider, err := f.service.seriesEpisodeOrderProvider(t.Context(), series)
		if err != nil || provider != "tvdb" {
			t.Fatalf("the series follows %q (%v), want tvdb", provider, err)
		}
		order := episodeOrderSettings{FollowsLibrary: true}
		order.Provider = provider
		return withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", order: order, fileNumbers: true})
	}
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": "o1"}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tvdb": "o2"}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
	}
	service := newIdentifyLockFixture(smallPool(t, 1, nil)).service
	ctx, cancel := context.WithTimeout(follows(), 20*time.Second)
	defer cancel()

	if err := service.renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, targets, "tvdb"); err != nil {
		t.Errorf("renumber: %v", err)
	}
	if err := service.storeEpisodeFileNumbers(ctx, series, targets, true); err != nil {
		t.Errorf("store file numbers: %v", err)
	}
	var linked string
	if err := admin.QueryRow(t.Context(), `SELECT COALESCE(episode_id, '') FROM media_files WHERE content_id = $1`, series).Scan(&linked); err != nil || linked == "" {
		t.Errorf("the file is linked to %q (%v), want its episode", linked, err)
	}
	if err := service.reconcileDefaultOrderListing(ctx, series, defaultOrderListing{}, true); err != nil {
		t.Errorf("listing: %v", err)
	}
	if _, err := admin.Exec(t.Context(), `UPDATE media_folders SET enabled = false WHERE id = $1`, folder); err != nil {
		t.Fatal(err)
	}
	if err := service.checkEpisodeOrderCurrent(ctx, service.dbPool, series); err != errEpisodeOrderSuperseded { //nolint:errorlint // returned as is
		t.Errorf("check after the library changed = %v, want errEpisodeOrderSuperseded", err)
	}
}

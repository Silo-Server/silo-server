package catalog

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestExternalIDLookupSkipsItemsWithAnotherTMDBIDDB pins that a TVDB or IMDb
// match only stands in for a TMDB match when the item is the same title by
// its type's anchor precedence. A movie that carries a different TMDB ID, or
// a series with a different TVDB ID, is another title with stale or wrong
// IDs, and request presence must not report the requested title as available
// because of it.
func TestExternalIDLookupSkipsItemsWithAnotherTMDBIDDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	id := func(n int) string { return fmt.Sprintf("%d%d", 9_000+n, suffix%1_000_000_000) }

	var lib int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("external-id-lookup-%d", suffix),
	).Scan(&lib); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	var contentIDs []string
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, contentIDs)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, lib)
	})

	type item struct{ contentID, itemType, tmdb, tvdb, imdb, mipProvider, mipID string }
	items := []item{
		// Another movie: its own TMDB ID, plus IDs a request might share.
		{contentID: "other", itemType: "movie", tmdb: id(1), tvdb: id(2), imdb: "tt" + id(3), mipProvider: "tvdb", mipID: id(4)},
		// No TMDB ID: the case the fallback exists for.
		{contentID: "missing", itemType: "movie", imdb: "tt" + id(7)},
		// The requested TMDB ID in TMDB's "id-slug" URL form.
		{contentID: "slug", itemType: "movie", tmdb: id(8) + "-some-title", imdb: "tt" + id(9)},
		// The requested TMDB ID typed with whitespace in the admin metadata editor.
		{contentID: "padded", itemType: "movie", tmdb: "\t" + id(5) + "\n", imdb: "tt" + id(6)},
		// A series is anchored on TVDB, so its TMDB ID does not decide.
		{contentID: "show", itemType: "series", tmdb: id(11), tvdb: id(12), imdb: "tt" + id(13)},
	}
	for _, it := range items {
		contentID := fmt.Sprintf("external-id-lookup-%s-%d", it.contentID, suffix)
		contentIDs = append(contentIDs, contentID)
		batchEquivExec(t, pool, `
			INSERT INTO media_items (content_id, type, title, tmdb_id, tvdb_id, imdb_id)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			contentID, it.itemType, it.contentID, it.tmdb, it.tvdb, it.imdb)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, lib)
		if it.mipProvider != "" {
			batchEquivExec(t, pool, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, $2, $3, $4)`, contentID, it.itemType, it.mipProvider, it.mipID)
		}
	}

	requested := id(10)
	cases := []struct {
		name      string
		mediaType string
		candidate ExternalIDLookupCandidate
		wantTitle string
	}{
		{"imdb on a movie with another tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: requested, IMDbID: "tt" + id(3)}, ""},
		{"tvdb on a movie with another tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: requested, TVDBID: id(2)}, ""},
		{"durable tvdb on a movie with another tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: requested, TVDBID: id(4)}, ""},
		{"rejected tvdb falls through to an imdb match", "movie", ExternalIDLookupCandidate{TMDBID: requested, TVDBID: id(2), IMDbID: "tt" + id(7)}, "missing"},
		{"imdb on a movie without a tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: requested, IMDbID: "tt" + id(7)}, "missing"},
		{"imdb on a movie with the slugged tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: id(8), IMDbID: "tt" + id(9)}, "slug"},
		{"imdb on a movie with the padded tmdb id", "movie", ExternalIDLookupCandidate{TMDBID: id(5), IMDbID: "tt" + id(6)}, "padded"},
		{"tvdb on a series with another tmdb id", "series", ExternalIDLookupCandidate{TMDBID: requested, TVDBID: id(12)}, "show"},
		{"imdb on a series with another tvdb id", "series", ExternalIDLookupCandidate{TMDBID: requested, TVDBID: id(14), IMDbID: "tt" + id(13)}, ""},
	}
	repo := NewItemRepository(pool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := repo.LookupExternalIDs(ctx, tc.mediaType, []ExternalIDLookupCandidate{tc.candidate}, "")
			if err != nil {
				t.Fatalf("LookupExternalIDs: %v", err)
			}
			got := ""
			if len(rows) > 0 {
				got = rows[0].Title
			}
			if len(rows) > 1 || got != tc.wantTitle {
				t.Fatalf("matched %+v, want title %q", rows, tc.wantTitle)
			}
		})
	}
}

// TestExternalIDLookupUnderQualityCeilingDB pins that request presence under
// a playback-quality ceiling only counts a title with a present file the
// viewer may play: a movie or series held only in 4K is not in the library
// for a viewer capped at Standard, while an unknown resolution and a legacy
// "720p" ceiling read as Standard the way playback reads them.
func TestExternalIDLookupUnderQualityCeilingDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	id := func(n int) string { return fmt.Sprintf("%d%d", 7_000+n, suffix%1_000_000_000) }

	var hd, uhd int
	for name, dst := range map[string]*int{"hd": &hd, "uhd": &uhd} {
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
			fmt.Sprintf("quality-lookup-%s-%d", name, suffix),
		).Scan(dst); err != nil {
			t.Fatalf("seed folder: %v", err)
		}
	}
	var contentIDs []string
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, contentIDs)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{hd, uhd})
	})

	type file struct {
		folder     int
		resolution string
		missing    bool
	}
	seedItem := func(name, itemType, tmdb string, files ...file) {
		contentID := fmt.Sprintf("quality-lookup-%s-%d", name, suffix)
		contentIDs = append(contentIDs, contentID)
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, tmdb_id) VALUES ($1, $2, $3, $4)`,
			contentID, itemType, name, tmdb)
		episode := ""
		if itemType == "series" {
			episode = contentID + "-s01e01"
			batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Pilot')`,
				episode, contentID)
		}
		linked := map[int]bool{}
		for i, f := range files {
			if !linked[f.folder] {
				linked[f.folder] = true
				batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, f.folder)
				if episode != "" {
					batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episode, f.folder)
				}
			}
			var episodeID any
			if episode != "" {
				episodeID = episode
			}
			batchEquivExec(t, pool, `
				INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, missing_since)
				VALUES ($1, $2, $3, $4, $5, CASE WHEN $6 THEN now() END)`,
				contentID, episodeID, f.folder, fmt.Sprintf("/%s/%d.mkv", contentID, i), f.resolution, f.missing)
		}
	}
	seedItem("uhd-only", "movie", id(1), file{folder: uhd, resolution: "2160p"})
	seedItem("both", "movie", id(2), file{folder: uhd, resolution: "2160p"}, file{folder: hd, resolution: "1080p"})
	seedItem("unknown", "movie", id(3), file{folder: hd, resolution: ""})
	seedItem("hd-gone", "movie", id(4), file{folder: uhd, resolution: "2160p"}, file{folder: hd, resolution: "1080p", missing: true})
	seedItem("show-uhd", "series", id(5), file{folder: uhd, resolution: "2160p"})
	seedItem("show-hd", "series", id(6), file{folder: hd, resolution: "720p"})

	cases := []struct {
		name, mediaType, tmdb, ceiling string
		want                           bool
	}{
		{"4K-only movie, Standard ceiling", "movie", id(1), "1080p", false},
		{"4K-only movie, 4K ceiling", "movie", id(1), "2160p", true},
		{"4K-only movie, no ceiling", "movie", id(1), "", true},
		{"4K-only movie, legacy 720p ceiling", "movie", id(1), "720p", false},
		{"movie with an HD copy, Standard ceiling", "movie", id(2), "1080p", true},
		{"movie with an HD copy, legacy 720p ceiling", "movie", id(2), "720p", true},
		{"unknown resolution, Standard ceiling", "movie", id(3), "1080p", true},
		{"missing HD copy, Standard ceiling", "movie", id(4), "1080p", false},
		{"4K-only series, Standard ceiling", "series", id(5), "1080p", false},
		{"HD series, Standard ceiling", "series", id(6), "1080p", true},
	}
	repo := NewItemRepository(pool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := repo.LookupExternalIDs(ctx, tc.mediaType,
				[]ExternalIDLookupCandidate{{TMDBID: tc.tmdb}}, tc.ceiling)
			if err != nil {
				t.Fatalf("LookupExternalIDs: %v", err)
			}
			if got := len(rows) == 1; got != tc.want || len(rows) > 1 {
				t.Fatalf("matched %+v, want present=%v", rows, tc.want)
			}
		})
	}
}

// TestGetByExternalIDsPlansEachLookupDB pins that the batched external-ID
// lookup behind seasonal rows, trending snapshots and collection sync leaves
// no named statement on its connection. A named statement switches to a
// generic plan after five runs, and for a list of a thousand IDs per provider
// that plan scans every title of the type: seconds per run on a large catalog
// where a plan for the run's own IDs takes milliseconds.
func TestGetByExternalIDsPlansEachLookupDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1 // the statement check below sees the lookup's connection
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	contentID, tmdb := fmt.Sprintf("external-id-plan-%d", suffix), fmt.Sprintf("9%d", suffix)
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, tmdb_id) VALUES ($1, 'movie', 'Plan', $2)`, contentID, tmdb)
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, contentID) })

	lookup, err := NewItemRepository(pool).GetByExternalIDs(t.Context(), ExternalIDBatch{TMDBIDs: []string{tmdb}}, "movie")
	if err != nil || lookup.ByTMDB[tmdb] != contentID {
		t.Fatalf("GetByExternalIDs = %+v, %v; want %s", lookup, err, contentID)
	}
	var named int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_prepared_statements
		WHERE statement LIKE '%FROM media_item_provider_ids mip%' AND statement NOT LIKE '%pg_prepared_statements%'`).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if named != 0 {
		t.Fatalf("the external-ID lookup left %d named statements, which switch to a generic plan", named)
	}
}

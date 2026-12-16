package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A season's fileless episodes are its listed, dated episodes that no library
// holds a file for, aired or not: an episode that has a file, a row only
// another provider numbers, an undated row, and another season's episode all
// stay out.
func TestListFilelessBySeasonIDDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()

	var libraryID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("unaired-%d", suffix)).Scan(&libraryID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, libraryID) })

	seriesID := fmt.Sprintf("series:unaired-%d", suffix)
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Unaired', 'matched', '{}'::text[])`, seriesID)
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, seriesID) })
	s1, s2 := seriesID+"-s1", seriesID+"-s2"
	batchEquivExec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $3, 1, 'Season 1'), ($2, $3, 2, 'Season 2')`, s1, s2, seriesID)

	id := func(n int) string { return fmt.Sprintf("%s-s1e%d", seriesID, n) }
	batchEquivExec(t, pool, `
		INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
		VALUES ($1, $7, $8, 1, 1, 'Has file',              '2099-11-01', false),
		       ($2, $7, $8, 1, 2, 'No file',               '2099-11-08', false),
		       ($3, $7, $8, 1, 3, 'No file either',        '2099-11-15', false),
		       ($4, $7, $8, 1, 4, 'Also has file',         '2099-11-22', false),
		       ($5, $7, $8, 1, 5, 'Unlisted, no file',     '2099-11-29', true),
		       ($6, $7, $8, 1, 6, 'Last, no file',         '2099-12-06', false),
		       ($10, $7, $9, 2, 1, 'Next season',          '2099-12-13', false),
		       ($11, $7, $8, 1, 7, 'No air date',          NULL,         false)`,
		id(1), id(2), id(3), id(4), id(5), id(6), seriesID, s1, s2, seriesID+"-s2e1", id(7))
	for _, ep := range []string{id(1), id(4)} {
		var fileID int
		if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number)
			VALUES ($1, $2, 1, $3, $4, 1) RETURNING id`, libraryID, "/tv/"+ep+".mkv", seriesID, ep).Scan(&fileID); err != nil {
			t.Fatalf("seed file: %v", err)
		}
		t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_files WHERE id = $1`, fileID) })
		batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, ep, libraryID)
	}

	got, err := NewEpisodeRepository(pool).ListFilelessBySeasonID(ctx, s1)
	if err != nil {
		t.Fatalf("ListFilelessBySeasonID: %v", err)
	}
	var titles []string
	for _, ep := range got {
		titles = append(titles, ep.Title)
	}
	want := []string{"No file", "No file either", "Last, no file"}
	if fmt.Sprint(titles) != fmt.Sprint(want) {
		t.Fatalf("fileless episodes = %q, want %q", titles, want)
	}
}

// A season request names the season by the number the page shows, which is
// TMDB's only while TMDB numbers the series. An admin can renumber a series
// without giving it an order of its own, by setting its library's episode
// order provider to TVDB; metadata reads that setting from the first enabled
// library, in library order, that sets one. The request handler supplies the default chain
// when neither sets a provider.
func TestRenumbersSeasonsFollowsLibraryNumberingDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()

	for i, tc := range []struct {
		name          string
		libraryOrders []string // media_folders.episode_order_provider, in library order
		seriesOrder   string   // series_episode_orders.provider; "-" for no row
		wantRenumbers bool
	}{
		{"a TVDB-ordered library, no series order", []string{"tvdb"}, "-", true},
		{"a TMDB-ordered library", []string{"tmdb"}, "-", false},
		{"a library that sets no order", []string{""}, "-", false},
		{"a TVDB-ordered library after a TMDB-ordered one", []string{"tmdb", "tvdb"}, "-", false},
		{"a TVDB-ordered library after one that sets none", []string{"", "tvdb"}, "-", true},
		{"a series ordered by TMDB in a TVDB library", []string{"tvdb"}, "tmdb", false},
		{"a series ordered by TVDB", []string{""}, "tvdb", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series := fmt.Sprintf("series:renumber-%d-%d", suffix, i)
			batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Renumbered', 'matched', '{}'::text[])`, series)
			t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, series) })
			for order, provider := range tc.libraryOrders {
				var folder int
				if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, episode_order_provider, sort_order)
					VALUES ('series', $1, true, $2, $3) RETURNING id`, fmt.Sprintf("renumber-%d-%d-%d", suffix, i, order), provider, order).Scan(&folder); err != nil {
					t.Fatalf("seed folder: %v", err)
				}
				t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, folder) })
				batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder)
			}
			if tc.seriesOrder != "-" {
				batchEquivExec(t, pool, `INSERT INTO series_episode_orders (series_id, provider) VALUES ($1, $2)`, series, tc.seriesOrder)
			}

			if tc.seriesOrder == "tmdb" {
				batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, provider_numbering)
					VALUES ($1, $2, 1, 1, 'Fallback', 'tvdb')`, series+"-ep", series)
				renumbered, err := NewItemRepository(pool).SeasonRequestOrder(ctx, series, nil)
				if err != nil || !renumbered.Renumbered {
					t.Fatalf("TVDB fallback under TMDB order: order = %v, err = %v", renumbered, err)
				}
				batchEquivExec(t, pool, `UPDATE episodes SET provider_numbering = 'tmdb' WHERE series_id = $1`, series)
			}
			got, err := NewItemRepository(pool).SeasonRequestOrder(ctx, series, nil)
			if err != nil {
				t.Fatalf("RenumbersSeasons: %v", err)
			}
			if got.Renumbered != tc.wantRenumbers {
				t.Fatalf("RenumbersSeasons = %v, want %v", got, tc.wantRenumbers)
			}
		})
	}
}

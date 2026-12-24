package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestSeriesUnavailableSeasonsDB pins which seasons of a series the season
// picker shows as missing or upcoming: a listed season (not specials) with at
// least one dated episode and no file in any library. A season with an aired
// episode is missing; one whose dated episodes all air today or later is
// upcoming. A season with no poster carries no thumbhash either, even when one
// is stored.
func TestSeriesUnavailableSeasonsDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	seriesID := fmt.Sprintf("series:gaps-%d", time.Now().UnixNano())
	f.exec(t, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Gaps', 'matched', '{}'::text[])`, seriesID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM episodes WHERE series_id = $1`, seriesID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM seasons WHERE series_id = $1`, seriesID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	f.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, seriesID, f.library)
	season := func(n int) string { return fmt.Sprintf("%s-season-%d", seriesID, n) }
	for n := 0; n <= 5; n++ {
		f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, overview, poster_path, poster_thumbhash, metadata_s3_path, metadata_etag) VALUES ($1, $2, $3, $4, '', '', $5, '', '')`,
			season(n), seriesID, n, fmt.Sprintf("Season %d", n), fmt.Sprintf("hash-%d", n))
	}
	episode := func(s, e int, airDate any, unlisted bool) {
		f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
			VALUES ($1, $2, $3, $4, $5, 'Episode', $6, $7)`, fmt.Sprintf("%s-s%de%d", seriesID, s, e), seriesID, season(s), s, e, airDate, unlisted)
	}
	// Specials with no file stay hidden.
	episode(0, 1, "2020-01-01", false)
	// Season 1's only file is in a library the viewer can't open. The normal
	// season list shows it, so it is not missing.
	episode(1, 1, "2020-01-01", false)
	episode(1, 2, "2020-01-08", false)
	f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seriesID+"-s1e1", f.hidden)
	// Season 2 aired in full: missing. The unlisted row does not count.
	episode(2, 1, "2021-01-01", false)
	episode(2, 2, "2021-01-08", false)
	episode(2, 3, "2021-01-15", true)
	// Season 3 started airing and goes on: missing, with an upcoming episode.
	episode(3, 1, "2026-05-31", false)
	episode(3, 2, "2026-06-07", false)
	episode(3, 3, nil, false)
	// Season 4 starts today: upcoming.
	episode(4, 1, "2026-06-01", false)
	episode(4, 2, "2026-06-08", false)
	// Season 5 has no dated episode: hidden.
	episode(5, 1, nil, false)
	// Season 6 is a season whose number an admin edited: its episode, in a
	// library, still carries the old number but belongs to it by ID. Hidden.
	f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, overview, poster_path, poster_thumbhash, metadata_s3_path, metadata_etag) VALUES ($1, $2, 6, 'Season 6', '', '', '', '', '')`, season(6), seriesID)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
		VALUES ($1, $2, $3, 9, 1, 'Episode', '2022-01-01', false)`, seriesID+"-renumbered", seriesID, season(6))
	f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seriesID+"-renumbered", f.library)

	// Season 7's file belongs to an episode linked to it by number only. Hidden.
	f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, overview, poster_path, poster_thumbhash, metadata_s3_path, metadata_etag) VALUES ($1, $2, 7, 'Season 7', '', '', '', '', '')`, season(7), seriesID)
	episode(7, 1, "2023-01-01", false)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 7, 2, 'Episode')`, seriesID+"-unlinked", seriesID)
	f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seriesID+"-unlinked", f.library)

	h := NewCatalogResourceHandler(&ItemsHandler{
		itemRepo:    catalog.NewItemRepository(f.pool),
		episodeRepo: catalog.NewEpisodeRepository(f.pool),
		seasonRepo:  catalog.NewSeasonRepository(f.pool),
		browseRepo:  catalog.NewBrowseRepository(f.pool),
	})
	viewer := ItemViewer{Access: catalog.AccessFilter{UserID: f.account, AllowedLibraryIDs: []int{f.library}}}
	today := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	got, err := h.SeriesUnavailableSeasons(ctx, viewer, seriesID, today)
	if err != nil {
		t.Fatalf("SeriesUnavailableSeasons: %v", err)
	}
	var lines []string
	for _, s := range got {
		lines = append(lines, fmt.Sprintf("%s S%d %q %s %s aired=%d thumbhash=%s",
			s.ContentID[len(seriesID):], s.SeasonNumber, s.Title, s.State, s.FirstAirDate, s.AiredEpisodeCount, s.PosterThumbhash))
	}
	want := []string{
		`-season-2 S2 "Season 2" missing 2021-01-01 aired=2 thumbhash=`,
		`-season-3 S3 "Season 3" missing 2026-05-31 aired=1 thumbhash=`,
		`-season-4 S4 "Season 4" upcoming 2026-06-01 aired=0 thumbhash=`,
	}
	if fmt.Sprint(lines) != fmt.Sprint(want) {
		t.Fatalf("unavailable seasons =\n%q\nwant\n%q", lines, want)
	}

	// A viewer who cannot see the series gets 404, as for its season list.
	hiddenViewer := ItemViewer{Access: catalog.AccessFilter{UserID: f.account, AllowedLibraryIDs: []int{f.hidden}}}
	_, err = h.SeriesUnavailableSeasons(ctx, hiddenViewer, seriesID, today)
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusNotFound {
		t.Fatalf("hidden viewer: err = %v, want 404", err)
	}
}

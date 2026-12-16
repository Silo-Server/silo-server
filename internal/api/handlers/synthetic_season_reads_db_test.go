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

// TestSyntheticSeasonReadsNeedTheSeasonsEpisodesDB pins the season reads that
// accept a synthetic season ID (a season the catalog only knows from its
// episodes) to item detail's existence check: a season number with no
// episodes is not found. Skips unless SILO_TEST_DATABASE_URL names a migrated
// database.
func TestSyntheticSeasonReadsNeedTheSeasonsEpisodesDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	seriesID := fmt.Sprintf("series:synthetic-%d", time.Now().UnixNano())
	f.exec(t, `INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id) VALUES ($1, 'series', 'Synthetic', 'matched', '{}'::text[], '4242-synthetic')`, seriesID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	f.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, seriesID, f.library)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date, unlisted)
		VALUES ($1, $2, 1, 1, 'Only episode', '2020-01-01', false)`, seriesID+"-s1e1", seriesID)
	// Season 2's only episode is in no library, so item detail has no season 2.
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date, unlisted)
		VALUES ($1, $2, 2, 1, 'Not in a library', '2020-01-01', false)`, seriesID+"-s2e1", seriesID)
	f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seriesID+"-s1e1", f.library)

	h := NewCatalogResourceHandler(&ItemsHandler{
		itemRepo:    catalog.NewItemRepository(f.pool),
		episodeRepo: catalog.NewEpisodeRepository(f.pool),
		seasonRepo:  catalog.NewSeasonRepository(f.pool),
		browseRepo:  catalog.NewBrowseRepository(f.pool),
	})
	viewer := ItemViewer{Access: catalog.AccessFilter{UserID: f.account, AllowedLibraryIDs: []int{f.library}}}

	if _, err := h.ItemUnavailableEpisodes(ctx, viewer, seriesID+"-S1"); err != nil {
		t.Fatalf("unavailable episodes of season 1: %v", err)
	}
	if title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1"); err != nil || title.Season != 1 || title.TMDBID != 4242 || title.SeriesContentID != seriesID {
		t.Fatalf("request title of season 1 = %+v, %v", title, err)
	}
	for _, chain := range []struct {
		provider string
		want     int
	}{{"tmdb", 4242}, {"tvdb", 0}} {
		h.DefaultEpisodeProvider = func(context.Context, string) (string, error) { return chain.provider, nil }
		title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1")
		if err != nil || title.TMDBID != chain.want {
			t.Fatalf("default %s chain: TMDB ID = %d, err = %v", chain.provider, title.TMDBID, err)
		}
	}
	h.DefaultEpisodeProvider = nil
	// A stored episode order that renumbers seasons leaves the catalog season
	// unrelated to TMDB's, so the request title names no TMDB season; a stored
	// row that keeps TMDB's default seasons keeps it.
	for _, order := range []struct {
		set      string
		wantTMDB int
	}{
		{`provider = '', order_id = '', file_order = '', layout = 'seasons'`, 4242},
		// File naming alone, or TMDB's default order picked by hand, keeps
		// TMDB's season numbers.
		{`provider = '', order_id = '', file_order = 'tvdb', layout = 'seasons'`, 4242},
		{`provider = 'tmdb', order_id = '', file_order = '', layout = 'seasons'`, 4242},
		{`layout = 'absolute'`, 0},
		{`layout = 'seasons', provider = 'tvdb', order_id = 'dvd'`, 0},
	} {
		f.exec(t, `INSERT INTO series_episode_orders (series_id) VALUES ($1) ON CONFLICT (series_id) DO NOTHING`, seriesID)
		f.exec(t, `UPDATE series_episode_orders SET `+order.set+` WHERE series_id = $1`, seriesID)
		if title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1"); err != nil || title.TMDBID != order.wantTMDB {
			t.Fatalf("request title of season 1 with order %q = %+v, %v; want TMDB ID %d", order.set, title, err, order.wantTMDB)
		}
	}
	notFound := func(err error) bool {
		var api *APIError
		return errors.As(err, &api) && api.Status == http.StatusNotFound
	}
	for _, season := range []string{"-S2", "-S9"} {
		if _, err := h.ItemUnavailableEpisodes(ctx, viewer, seriesID+season); !notFound(err) {
			t.Fatalf("unavailable episodes of %s: err = %v, want 404", season, err)
		}
		if _, err := h.SeasonRequestTitle(ctx, viewer, seriesID+season); !notFound(err) {
			t.Fatalf("request title of %s: err = %v, want 404", season, err)
		}
	}
}

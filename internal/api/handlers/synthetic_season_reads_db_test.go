package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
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

	t.Run("batch card watch state", func(t *testing.T) {
		checkSyntheticSeasonCard(t, f, seriesID, h, viewer)
	})

	if _, err := h.ItemUnavailableEpisodes(ctx, viewer, seriesID+"-S1"); err != nil {
		t.Fatalf("unavailable episodes of season 1: %v", err)
	}
	if title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1"); err != nil || title.Season != 1 || title.TMDBID != 4242 || title.SeriesContentID != seriesID {
		t.Fatalf("request title of season 1 = %+v, %v", title, err)
	}
	for _, chain := range []struct {
		provider   string
		renumbered bool
	}{{"tmdb", false}, {"tvdb", true}} {
		h.DefaultEpisodeProvider = func([]catalog.EpisodeProvider) (string, error) { return chain.provider, nil }
		title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1")
		if err != nil || title.TMDBID != 4242 || title.Order.Renumbered != chain.renumbered {
			t.Fatalf("default %s chain: title = %+v, err = %v", chain.provider, title, err)
		}
	}
	h.DefaultEpisodeProvider = nil
	// A different order suppresses season requests but must preserve the
	// series identity used for title-wide follows.
	for _, order := range []struct {
		set        string
		renumbered bool
	}{
		{`provider = '', order_id = '', file_order = '', layout = 'seasons'`, false},
		// File naming alone, or TMDB's default order picked by hand, keeps
		// TMDB's season numbers.
		{`provider = '', order_id = '', file_order = 'tvdb', layout = 'seasons'`, false},
		{`provider = 'tmdb', order_id = '', file_order = '', layout = 'seasons'`, false},
		{`layout = 'absolute'`, true},
		{`layout = 'seasons', provider = 'tvdb', order_id = 'dvd'`, true},
	} {
		f.exec(t, `INSERT INTO series_episode_orders (series_id) VALUES ($1) ON CONFLICT (series_id) DO NOTHING`, seriesID)
		f.exec(t, `UPDATE series_episode_orders SET `+order.set+` WHERE series_id = $1`, seriesID)
		if title, err := h.SeasonRequestTitle(ctx, viewer, seriesID+"-S1"); err != nil || title.TMDBID != 4242 || title.Order.Renumbered != order.renumbered {
			t.Fatalf("request title of season 1 with order %q = %+v, %v", order.set, title, err)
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

func checkSyntheticSeasonCard(t *testing.T, f pagingIntegrationFixture, seriesID string, h *CatalogResourceHandler, viewer ItemViewer) {
	t.Helper()
	ctx := t.Context()
	oldProvider, oldDetails := h.items.storeProvider, h.items.detailSvc
	t.Cleanup(func() { h.items.storeProvider, h.items.detailSvc = oldProvider, oldDetails })
	h.items.storeProvider = pgstore.NewPostgresProvider(f.pool)
	h.items.detailSvc = catalog.NewDetailService(h.items.itemRepo, h.items.episodeRepo, h.items.seasonRepo, catalog.NewPersonRepository(f.pool), scanner.NewFileRepository(f.pool))
	viewer.UserID, viewer.ProfileID = f.account, "viewer"
	store, err := h.items.storeProvider.ForUser(ctx, f.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: viewer.ProfileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}

	read := func() CatalogItemBatchCard {
		t.Helper()
		batch, err := h.ItemCardsBatch(ctx, viewer, []string{seriesID + "-S01", seriesID + "-S2"})
		if err != nil || len(batch.Items) != 1 || len(batch.MissingIDs) != 1 || batch.Items[0].Detail.UserState == nil {
			t.Fatalf("synthetic batch=%+v err=%v", batch, err)
		}
		return batch.Items[0]
	}
	before := read()
	if before.Detail.UserState.Played || before.WatchedCount == nil || *before.WatchedCount != 0 || before.UnplayedCount == nil || *before.UnplayedCount != 1 {
		t.Errorf("unfinished season should have one episode left: %+v", before)
	}
	if err := store.MarkWatched(ctx, viewer.ProfileID, seriesID+"-s1e1", 600); err != nil {
		t.Fatal(err)
	}
	after := read()
	if !after.Detail.UserState.Played || after.WatchedCount != nil || after.UnplayedCount != nil {
		t.Errorf("finished season should show played without episode counts: %+v", after)
	}
	// A failed lookup of the optional playback target must not discard
	// the card or its verified watch state.
	playback, err := pgxpool.NewWithConfig(ctx, f.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	playback.Close()
	oldTargets := h.items.playableTargets
	h.items.playableTargets = catalog.NewPlayableTargetResolver(playback)
	if card := read(); !card.Detail.UserState.Played || card.Detail.PlayContentID != "" {
		t.Errorf("card after playback lookup failed: %+v", card)
	}
	h.items.playableTargets = oldTargets

	h.items.storeProvider = failingStoreProvider{}
	for _, id := range []string{seriesID, seriesID + "-S01"} {
		if _, err := h.ItemCardsBatch(ctx, viewer, []string{id}); err == nil {
			t.Errorf("batch hid the store failure for %s", id)
		}
	}
}

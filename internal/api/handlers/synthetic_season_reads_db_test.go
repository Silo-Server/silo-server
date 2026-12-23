package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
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

// Under a quality ceiling a season's count and watch state cover the episodes
// its list shows, and the season list leaves out a season with none, whether
// or not the catalog has a row for the season. An episode whose file is
// missing is not above the ceiling and stays counted.
func TestSeasonCountsFollowTheQualityCeilingDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	provider := pgstore.NewPostgresProvider(f.pool)
	store, err := provider.ForUser(ctx, f.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "viewer", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	items, episodes, seasons := catalog.NewItemRepository(f.pool), catalog.NewEpisodeRepository(f.pool), catalog.NewSeasonRepository(f.pool)
	files := scanner.NewFileRepository(f.pool)
	h := NewCatalogResourceHandler(&ItemsHandler{
		itemRepo: items, episodeRepo: episodes, seasonRepo: seasons, fileRepo: files, storeProvider: provider,
		browseRepo: catalog.NewBrowseRepository(f.pool),
		detailSvc:  catalog.NewDetailService(items, episodes, seasons, catalog.NewPersonRepository(f.pool), files),
	})

	for _, rows := range []bool{true, false} {
		t.Run(fmt.Sprintf("season rows %t", rows), func(t *testing.T) {
			series := fmt.Sprintf("series:ceiling-%d", time.Now().UnixNano())
			f.exec(t, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Ceiling')`, series)
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_files WHERE episode_id LIKE $1 || '-%'`, series)
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
			})
			f.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, f.library)
			for _, ep := range []struct {
				season, number int
				resolution     string
				missing        bool
			}{{1, 1, "1080p", false}, {1, 2, "2160p", false}, {2, 1, "2160p", false}, {3, 1, "2160p", true}} {
				season, id := fmt.Sprintf("%s-S%02d", series, ep.season), fmt.Sprintf("%s-s%de%d", series, ep.season, ep.number)
				if rows {
					f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, overview, poster_path, poster_source_path, poster_thumbhash,
							metadata_s3_path, metadata_etag, metadata_source, backdrop_path, backdrop_source_path, backdrop_thumbhash,
							original_title, tagline, imdb_id, tmdb_id, tvdb_id)
						VALUES ($1, $2, $3, 'Season', '', '', '', '', '', '', '', '', '', '', '', '', '', '', '') ON CONFLICT DO NOTHING`, season, series, ep.season)
				}
				f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
					VALUES ($1, $2, CASE WHEN $3 THEN $4 END, $5, $6, 'Episode')`, id, series, rows, season, ep.season, ep.number)
				f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, id, f.library)
				f.exec(t, `INSERT INTO media_files (episode_id, media_folder_id, file_path, file_size, resolution, missing_since)
					VALUES ($1, $2, '/' || $1, 1, $3, CASE WHEN $4 THEN now() END)`, id, f.library, ep.resolution, ep.missing)
			}
			if err := store.MarkWatched(ctx, "viewer", series+"-s1e1", 600); err != nil {
				t.Fatal(err)
			}

			for _, tc := range []struct{ ceiling, want string }{
				{"", "1:2 played=false, 2:1 played=false, 3:1 played=false"},
				{"1080p", "1:1 played=true, 3:1 played=false"},
			} {
				viewer := ItemViewer{UserID: f.account, ProfileID: "viewer", Access: catalog.AccessFilter{
					UserID: f.account, ProfileID: "viewer", AllowedLibraryIDs: []int{f.library}, MaxPlaybackQuality: tc.ceiling,
				}}
				describe := func(s SeasonView) string {
					return fmt.Sprintf("%d:%d played=%t", s.SeasonNumber, s.EpisodeCount, s.UserData != nil && s.UserData.Played)
				}
				list, err := h.SeriesSeasons(ctx, viewer, series, false)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, season := range list {
					got = append(got, describe(season))
					listed, err := h.SeasonEpisodes(ctx, viewer, series, season.SeasonNumber)
					if err != nil || len(listed) != season.EpisodeCount {
						t.Errorf("ceiling %q: season %d counts %d episodes and lists %d (%v)", tc.ceiling, season.SeasonNumber, season.EpisodeCount, len(listed), err)
					}
					one, err := h.SeriesSeason(ctx, viewer, series, season.SeasonNumber)
					if err != nil || describe(one) != describe(season) {
						t.Errorf("ceiling %q: single season = %s (%v), want %s as listed", tc.ceiling, describe(one), err, describe(season))
					}
					detail, err := h.ItemDetail(ctx, viewer, season.ContentID)
					if err != nil {
						t.Fatal(err)
					}
					if got := describe(SeasonView{SeasonNumber: *detail.SeasonNumber, EpisodeCount: *detail.EpisodeCount, UserData: detail.SeasonUserData}); got != describe(season) {
						t.Errorf("ceiling %q: season detail = %s, want %s as listed", tc.ceiling, got, describe(season))
					}
				}
				// A season above the ceiling must not fail the cards requested with it.
				batch, err := h.ItemCardsBatch(ctx, viewer, []string{series + "-S01", series + "-S02", series + "-S03"})
				if err != nil || len(batch.Items) != 3 {
					t.Errorf("ceiling %q: season cards = %d (%v), want 3", tc.ceiling, len(batch.Items), err)
				}
				if strings.Join(got, ", ") != tc.want {
					t.Errorf("ceiling %q: seasons = %v, want %s", tc.ceiling, got, tc.want)
				}
			}
		})
	}
}

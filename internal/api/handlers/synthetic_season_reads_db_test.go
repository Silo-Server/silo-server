package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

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

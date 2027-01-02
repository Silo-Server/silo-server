package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Every write a refresh makes for a title is dropped once an Identify chose
// the title's match after the refresh read it, and goes through otherwise.
func TestMatchFenceDropsSupersededWritesDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	seasons, episodes := NewSeasonRepository(pool), NewEpisodeRepository(pool)
	seasonText, episodeText := NewSeasonLocalizationRepository(pool), NewEpisodeLocalizationRepository(pool)
	ratings := NewRatingSourceRepository(pool)

	seriesID := "match-fence-" + uuid.NewString()
	seasonID, episodeID := seriesID+"-s1", seriesID+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	if err := NewItemRepository(pool).Upsert(ctx, &models.MediaItem{ContentID: seriesID, Type: "series", Title: "Show", SortTitle: "show", Status: "matched"}); err != nil {
		t.Fatal(err)
	}
	season := func(title string) *models.Season {
		return &models.Season{ContentID: seasonID, SeriesID: seriesID, SeasonNumber: 1, Title: title, DefaultMetadataLanguage: "en", MetadataSource: "provider"}
	}
	episode := func(title string) *models.Episode {
		return &models.Episode{ContentID: episodeID, SeriesID: seriesID, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: 1, Title: title, DefaultMetadataLanguage: "en", MetadataSource: "provider"}
	}
	if err := seasons.Upsert(ctx, season("stored")); err != nil {
		t.Fatal(err)
	}
	if err := episodes.Upsert(ctx, episode("stored")); err != nil {
		t.Fatal(err)
	}

	// stored is every row the writes below touch, without its timestamps.
	stored := func() string {
		t.Helper()
		var rows string
		if err := pool.QueryRow(ctx, `
			SELECT concat_ws(E'\n',
				(SELECT string_agg(concat_ws('|', title, overview, locked_fields::text, backdrop_path), ',') FROM seasons WHERE series_id = $1),
				(SELECT string_agg(concat_ws('|', title, overview, locked_fields::text), ',') FROM episodes WHERE series_id = $1),
				(SELECT string_agg(concat_ws('|', l.language, l.title), ',') FROM season_localizations l WHERE l.season_content_id = $2),
				(SELECT string_agg(concat_ws('|', l.language, l.title), ',') FROM episode_localizations l WHERE l.episode_content_id = $3),
				(SELECT string_agg(site_key, ',') FROM item_videos WHERE content_id = $1),
				(SELECT string_agg(source || score::text, ',') FROM media_item_rating_sources WHERE content_id = $1),
				(SELECT string_agg(title, ',') FROM media_item_aliases WHERE content_id = $1),
				(SELECT count(*)::text FROM item_people WHERE content_id = $1))`,
			seriesID, seasonID, episodeID).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}

	for _, tc := range []struct {
		name  string
		write func(ctx context.Context) error
	}{
		{"season", func(ctx context.Context) error { return seasons.Upsert(ctx, season("one")) }},
		{"seasons", func(ctx context.Context) error { return seasons.BulkUpsert(ctx, []*models.Season{season("bulk")}) }},
		{"season backdrops", func(ctx context.Context) error { return seasons.ClearBackdropsExcept(ctx, seriesID, nil) }},
		{"season reset", func(ctx context.Context) error { return seasons.ResetEdits(ctx, seasonID, false) }},
		{"episode", func(ctx context.Context) error { return episodes.Upsert(ctx, episode("one")) }},
		{"episodes", func(ctx context.Context) error {
			return episodes.BulkUpsert(ctx, seriesID, []*models.Episode{episode("bulk")})
		}},
		{"episode reset", func(ctx context.Context) error { return episodes.ResetEdits(ctx, episodeID, false) }},
		{"season text", func(ctx context.Context) error {
			return seasonText.Upsert(ctx, &models.SeasonLocalization{SeasonContentID: seasonID, Language: "sv", Title: "en"})
		}},
		{"season texts", func(ctx context.Context) error {
			return seasonText.BulkUpsert(ctx, []*models.SeasonLocalization{{SeasonContentID: seasonID, Language: "da", Title: "flera"}})
		}},
		{"episode text", func(ctx context.Context) error {
			return episodeText.Upsert(ctx, &models.EpisodeLocalization{EpisodeContentID: episodeID, Language: "sv", Title: "en"})
		}},
		{"episode texts", func(ctx context.Context) error {
			return episodeText.BulkUpsert(ctx, []*models.EpisodeLocalization{{EpisodeContentID: episodeID, Language: "da", Title: "flera"}})
		}},
		{"credits", func(ctx context.Context) error { return NewItemRepository(pool).ReplacePeople(ctx, seriesID, nil) }},
		{"videos", func(ctx context.Context) error {
			return NewVideoRepository(pool).ReplaceByContentID(ctx, seriesID, []models.ItemVideo{{Provider: "tmdb", ProviderKey: "v", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "clip"}})
		}},
		{"ratings", func(ctx context.Context) error {
			return ratings.Upsert(ctx, seriesID, []models.ItemRatingSource{{Source: "imdb", Score: 7}}, true)
		}},
		{"all ratings", func(ctx context.Context) error {
			return ratings.Replace(ctx, seriesID, []models.ItemRatingSource{{Source: "imdb", Score: 8}})
		}},
		{"other titles", func(ctx context.Context) error {
			return NewItemAliasRepository(pool).RefreshProviderLanguage(ctx, seriesID, "tmdb", "en", []models.MediaItemAlias{{Title: "Alias", Language: "en"}}, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale, err := WithMatchFence(ctx, pool, seriesID)
			if err != nil {
				t.Fatal(err)
			}
			if err := MarkIdentityChosenTx(ctx, pool, seriesID); err != nil {
				t.Fatal(err)
			}
			before := stored()
			if err := tc.write(stale); !errors.Is(err, ErrMatchSuperseded) {
				t.Errorf("write for the previous match = %v, want ErrMatchSuperseded", err)
			}
			if after := stored(); after != before {
				t.Errorf("write for the previous match changed\n%s\nto\n%s", before, after)
			}
			if !errors.Is(MatchFenceErr(stale), ErrMatchSuperseded) {
				t.Error("the refresh cannot tell that its write was dropped")
			}

			current, err := WithMatchFence(ctx, pool, seriesID)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.write(current); err != nil {
				t.Errorf("write for the current match: %v", err)
			}
		})
	}
}

// The check holds the title's row until its transaction ends, so an Identify
// cannot land between the check and the write.
func TestMatchFenceHoldsOffIdentifyDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	id := "match-fence-lock-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id)
	})
	if err := NewItemRepository(pool).Upsert(ctx, &models.MediaItem{ContentID: id, Type: "movie", Title: "Film", SortTitle: "film", Status: "matched"}); err != nil {
		t.Fatal(err)
	}
	fenced, err := WithMatchFence(ctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(ctx, pool, func(refresh pgx.Tx) error {
		if err := GuardMatchTx(fenced, refresh); err != nil {
			return err
		}
		return pgx.BeginFunc(ctx, pool, func(identify pgx.Tx) error {
			if _, err := identify.Exec(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
				return err
			}
			return MarkIdentityChosenTx(ctx, identify, id)
		})
	})
	if !isLockNotAvailable(err) {
		t.Errorf("Identify during a checked write = %v, want it to wait for the row", err)
	}
}

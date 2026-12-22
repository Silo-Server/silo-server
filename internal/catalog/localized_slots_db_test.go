package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// localizedSlotsFixture is a movie and a series with a season and an episode,
// each with a base poster or still and no localization rows yet.
type localizedSlotsFixture struct {
	pool      *pgxpool.Pool
	items     *ItemRepository
	seasons   *SeasonRepository
	episodes  *EpisodeRepository
	itemLocs  *MediaItemLocalizationRepository
	seasonLoc *SeasonLocalizationRepository
	details   *DetailService
	prefix    string
	movieID   string
	seriesID  string
	seasonID  string
	episodeID string
}

func newLocalizedSlotsFixture(t *testing.T, name string) *localizedSlotsFixture {
	t.Helper()
	ctx := context.Background()
	pool := newTestPool(t)
	stamp := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	f := &localizedSlotsFixture{
		pool:      pool,
		items:     NewItemRepository(pool),
		seasons:   NewSeasonRepository(pool),
		episodes:  NewEpisodeRepository(pool),
		itemLocs:  NewMediaItemLocalizationRepository(pool),
		seasonLoc: NewSeasonLocalizationRepository(pool),
		prefix:    "test-slots/" + stamp,
		movieID:   stamp + "-movie",
		seriesID:  stamp + "-series",
		seasonID:  stamp + "-series-s1",
		episodeID: stamp + "-series-s1e1",
	}
	f.details = NewDetailService(f.items, f.episodes, f.seasons, NewPersonRepository(pool), noFileVersions{})
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{f.movieID, f.seriesID})
	})

	for _, item := range []*models.MediaItem{
		{ContentID: f.movieID, Type: "movie", Title: "Movie", Status: "matched", DefaultMetadataLanguage: "en", PosterPath: f.path("poster-en")},
		{ContentID: f.seriesID, Type: "series", Title: "Show", Status: "matched", DefaultMetadataLanguage: "en", PosterPath: f.path("series-poster-en")},
	} {
		if err := f.items.Upsert(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.seasons.Upsert(ctx, &models.Season{
		ContentID: f.seasonID, SeriesID: f.seriesID, SeasonNumber: 1, DefaultMetadataLanguage: "en", PosterPath: f.path("season-poster-en"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.episodes.Upsert(ctx, &models.Episode{
		ContentID: f.episodeID, SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 1, StillPath: f.path("still"),
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *localizedSlotsFixture) path(name string) string {
	return f.prefix + "/" + name + "/original.r.webp"
}

func (f *localizedSlotsFixture) item(t *testing.T, contentID string) *models.MediaItem {
	t.Helper()
	item, err := f.items.GetByID(context.Background(), contentID)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func (f *localizedSlotsFixture) season(t *testing.T) *models.Season {
	t.Helper()
	season, err := f.seasons.GetByID(context.Background(), f.seasonID)
	if err != nil {
		t.Fatal(err)
	}
	return season
}

func (f *localizedSlotsFixture) episode(t *testing.T) *models.Episode {
	t.Helper()
	episode, err := f.episodes.GetByID(context.Background(), f.episodeID)
	if err != nil {
		t.Fatal(err)
	}
	return episode
}

func (f *localizedSlotsFixture) itemRow(t *testing.T, contentID, language, poster, backdrop string) {
	t.Helper()
	if err := f.itemLocs.Upsert(context.Background(), &models.MediaItemLocalization{
		ContentID: contentID, Language: language, PosterPath: poster, BackdropPath: backdrop,
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *localizedSlotsFixture) seasonRow(t *testing.T, language, poster string) {
	t.Helper()
	if err := f.seasonLoc.Upsert(context.Background(), &models.SeasonLocalization{
		SeasonContentID: f.seasonID, Language: language, PosterPath: poster,
	}); err != nil {
		t.Fatal(err)
	}
}

func slotPaths(t *testing.T, got []SlotPath, err error) []SlotPath {
	t.Helper()
	if err != nil {
		t.Fatalf("LocalizedSlotPaths: %v", err)
	}
	return got
}

func wantSlotPaths(t *testing.T, got, want []SlotPath) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("slot paths = %+v, want %+v", got, want)
	}
}

var (
	selfPoster     = ImageSlot{Owner: SlotSelf, Field: SlotPoster}
	selfBackdrop   = ImageSlot{Owner: SlotSelf, Field: SlotBackdrop}
	parentBackdrop = ImageSlot{Owner: SlotParent, Field: SlotBackdrop}
	// seasonBackdrop is a season's backdrop step: its own backdrop when it has
	// one, else its series'.
	seasonBackdrop = ImageSlot{Owner: SlotSelfThenParent, Field: SlotBackdrop}
)

// failingItemLocalizations and failingSeasonLocalizations stand in for a
// repository whose read fails.
type failingItemLocalizations struct{ err error }

func (f failingItemLocalizations) ListByContentID(context.Context, string) ([]*models.MediaItemLocalization, error) {
	return nil, f.err
}

type failingSeasonLocalizations struct{ err error }

func (f failingSeasonLocalizations) ListBySeasonID(context.Context, string) ([]*models.SeasonLocalization, error) {
	return nil, f.err
}

// A tag the route cannot match to the base image may name the same slot in
// another language. LocalizedSlotPaths lists every path the catalog would show
// for the slot in any stored language, by the catalog's own merge rules.
//
//nolint:funlen // seven localized-slot cases (movie, locked, default language, season, episode, failed read) in one test
func TestLocalizedSlotPathsDB(t *testing.T) {
	ctx := context.Background()

	t.Run("movie_poster_and_backdrop", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "movie")
		movie := f.item(t, f.movieID)
		base := LocalizedSlotBase{Item: movie}

		// A row with no poster gives no candidate.
		f.itemRow(t, f.movieID, "fr", "", "")
		got, err := f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)

		f.itemRow(t, f.movieID, "fr", f.path("poster-fr"), "")
		got, err = f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{{Path: f.path("poster-fr"), Slot: selfPoster}})

		// The Primary chain falls back to the backdrop: each step contributes its own candidate.
		f.itemRow(t, f.movieID, "fr", f.path("poster-fr"), f.path("backdrop-fr"))
		got, err = f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{selfPoster, selfBackdrop})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{
			{Path: f.path("poster-fr"), Slot: selfPoster},
			{Path: f.path("backdrop-fr"), Slot: selfBackdrop},
		})

		// A second language adds its own candidates.
		f.itemRow(t, f.movieID, "de", f.path("poster-de"), "")
		got, err = f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{selfPoster})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("two languages gave %+v, want two candidates", got)
		}
	})

	t.Run("locked_slot_and_sidecar_poster_give_none", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "locked")
		f.itemRow(t, f.movieID, "fr", f.path("poster-fr"), "")

		locked := f.item(t, f.movieID)
		locked.LockedFields = []int{fieldPosterLocked}
		got, err := f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Item: locked}, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)

		allLocked := f.item(t, f.movieID)
		allLocked.LockedFields = []int{fieldImagesLocked}
		got, err = f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Item: allLocked}, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)

		sidecar := f.item(t, f.movieID)
		sidecar.PosterPath = "local/movies/" + f.movieID + "/aa/poster/original.r.webp"
		got, err = f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Item: sidecar}, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)
	})

	t.Run("default_language_row_is_skipped", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "default")
		f.itemRow(t, f.movieID, "en", f.path("poster-en-row"), "")
		got, err := f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Item: f.item(t, f.movieID)}, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)
	})

	t.Run("season_takes_the_series_backdrop", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "season")
		f.itemRow(t, f.seriesID, "fr", "", f.path("series-backdrop-fr"))
		base := LocalizedSlotBase{Season: f.season(t), Parent: f.item(t, f.seriesID)}

		got, err := f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{seasonBackdrop})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{{Path: f.path("series-backdrop-fr"), Slot: seasonBackdrop}})

		// The step's own owner is the series for a parent-only chain.
		got, err = f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{parentBackdrop})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{{Path: f.path("series-backdrop-fr"), Slot: parentBackdrop}})

		// A season with a backdrop of its own shows it in every language.
		own := f.season(t)
		own.BackdropPath = f.path("season-backdrop")
		got, err = f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Season: own, Parent: f.item(t, f.seriesID)}, []ImageSlot{seasonBackdrop})
		wantSlotPaths(t, slotPaths(t, got, err), nil)
	})

	t.Run("season_poster_follows_the_series_images_lock", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "seasonlock")
		f.seasonRow(t, "fr", f.path("season-poster-fr"))
		base := LocalizedSlotBase{Season: f.season(t), Parent: f.item(t, f.seriesID)}

		got, err := f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{{Path: f.path("season-poster-fr"), Slot: selfPoster}})

		locked := f.item(t, f.seriesID)
		locked.LockedFields = []int{fieldImagesLocked}
		got, err = f.details.LocalizedSlotPaths(ctx, LocalizedSlotBase{Season: f.season(t), Parent: locked}, []ImageSlot{selfPoster})
		wantSlotPaths(t, slotPaths(t, got, err), nil)
	})

	t.Run("episode_takes_the_series_backdrop", func(t *testing.T) {
		f := newLocalizedSlotsFixture(t, "episode")
		f.itemRow(t, f.seriesID, "fr", "", f.path("series-backdrop-fr"))
		base := LocalizedSlotBase{Episode: f.episode(t), Parent: f.item(t, f.seriesID)}

		got, err := f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{parentBackdrop})
		wantSlotPaths(t, slotPaths(t, got, err), []SlotPath{{Path: f.path("series-backdrop-fr"), Slot: parentBackdrop}})

		// An episode's own still is never localized.
		got, err = f.details.LocalizedSlotPaths(ctx, base, []ImageSlot{{Owner: SlotSelf, Field: SlotStill}})
		wantSlotPaths(t, slotPaths(t, got, err), nil)
	})

	t.Run("a_failing_read_returns_its_error", func(t *testing.T) {
		boom := errors.New("read failed")
		movie := &models.MediaItem{ContentID: "movie", DefaultMetadataLanguage: "en"}
		_, err := localizedSlotPaths(ctx, failingItemLocalizations{err: boom}, failingSeasonLocalizations{err: boom},
			LocalizedSlotBase{Item: movie}, []ImageSlot{selfPoster})
		if !errors.Is(err, boom) {
			t.Fatalf("item read error = %v, want %v", err, boom)
		}
		season := &models.Season{ContentID: "season", DefaultMetadataLanguage: "en"}
		_, err = localizedSlotPaths(ctx, failingItemLocalizations{}, failingSeasonLocalizations{err: boom},
			LocalizedSlotBase{Season: season, Parent: movie}, []ImageSlot{selfPoster})
		if !errors.Is(err, boom) {
			t.Fatalf("season read error = %v, want %v", err, boom)
		}
		_, err = localizedSlotPaths(ctx, failingItemLocalizations{err: boom}, failingSeasonLocalizations{},
			LocalizedSlotBase{Season: season, Parent: movie}, []ImageSlot{parentBackdrop})
		if !errors.Is(err, boom) {
			t.Fatalf("parent read error = %v, want %v", err, boom)
		}
	})
}

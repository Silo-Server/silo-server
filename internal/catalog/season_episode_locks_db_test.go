package catalog

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	lockTestEditedTitle    = "Edited title"
	lockTestEditedOverview = "Edited overview"
	lockTestEditedAirDate  = "2001-02-03"
)

var lockTestProviderDate = time.Date(2020, 5, 6, 0, 0, 0, 0, time.UTC)

func (f *artworkLockFixture) providerSeason() *models.Season {
	return &models.Season{ContentID: f.season.ContentID, SeriesID: f.seriesID, SeasonNumber: 1, Title: "Provider season", Overview: "Provider overview", AirDate: &lockTestProviderDate}
}

func (f *artworkLockFixture) providerEpisode() *models.Episode {
	return &models.Episode{ContentID: f.episode.ContentID, SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 1, Title: "Provider episode", Overview: "Provider overview", AirDate: &lockTestProviderDate}
}

func lockTestEdit(locks []int) *MetadataUpdate {
	title, overview, airDate := lockTestEditedTitle, lockTestEditedOverview, lockTestEditedAirDate
	return &MetadataUpdate{Title: &title, Overview: &overview, AirDate: &airDate, LockedFields: &locks}
}

func (f *artworkLockFixture) edit(t *testing.T, locks []int) {
	t.Helper()
	if err := f.seasons.UpdateMetadata(context.Background(), f.season.ContentID, lockTestEdit(locks)); err != nil {
		t.Fatal(err)
	}
	if err := f.episodes.UpdateMetadata(context.Background(), f.episode.ContentID, lockTestEdit(locks)); err != nil {
		t.Fatal(err)
	}
}

func hasLockTestEdits(title, overview string, airDate *time.Time) bool {
	return title == lockTestEditedTitle && overview == lockTestEditedOverview &&
		airDate != nil && airDate.Format("2006-01-02") == lockTestEditedAirDate
}

// A refresh writes through the season and episode upserts with whatever it read
// earlier, so a field locked at any point before the write keeps its value, and
// an unlocked field on the same row still takes the provider's.
func TestSeasonEpisodeLockedFieldsSurviveUpsertsDB(t *testing.T) {
	ctx := context.Background()
	locks := []int{fieldNameLocked, fieldOverviewLocked, fieldReleaseDatesLocked}
	for _, tc := range []struct {
		name  string
		write func(f *artworkLockFixture) error
	}{
		{"single upsert", func(f *artworkLockFixture) error {
			return errors.Join(f.seasons.Upsert(ctx, f.providerSeason()), f.episodes.Upsert(ctx, f.providerEpisode()))
		}},
		{"bulk upsert", func(f *artworkLockFixture) error {
			return errors.Join(
				f.seasons.BulkUpsert(ctx, []*models.Season{f.providerSeason()}),
				f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{f.providerEpisode()}),
			)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newArtworkLockFixture(t, "locks")
			f.edit(t, locks)
			if err := tc.write(f); err != nil {
				t.Fatal(err)
			}
			_, season, episode := f.read(t)
			if !hasLockTestEdits(season.Title, season.Overview, season.AirDate) {
				t.Errorf("season = %q, %q, %v, want the locked edits", season.Title, season.Overview, season.AirDate)
			}
			if !hasLockTestEdits(episode.Title, episode.Overview, episode.AirDate) {
				t.Errorf("episode = %q, %q, %v, want the locked edits", episode.Title, episode.Overview, episode.AirDate)
			}
			if !slices.Equal(season.LockedFields, locks) || !slices.Equal(episode.LockedFields, locks) {
				t.Errorf("locks = %v, %v, want %v", season.LockedFields, episode.LockedFields, locks)
			}
		})
	}

	t.Run("an unlocked field takes the provider value", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-partial")
		f.edit(t, []int{fieldNameLocked})
		if err := f.episodes.Upsert(ctx, f.providerEpisode()); err != nil {
			t.Fatal(err)
		}
		_, _, episode := f.read(t)
		if episode.Title != lockTestEditedTitle || episode.Overview != "Provider overview" || !episode.AirDate.Equal(lockTestProviderDate) {
			t.Errorf("episode = %q, %q, %v, want only the title kept", episode.Title, episode.Overview, episode.AirDate)
		}
	})

	t.Run("an episode's runtime can lock", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-runtime")
		runtime, locks := 77, []int{fieldRuntimeLocked}
		if err := f.episodes.UpdateMetadata(ctx, f.episode.ContentID, &MetadataUpdate{Runtime: &runtime, LockedFields: &locks}); err != nil {
			t.Fatal(err)
		}
		if err := f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{f.providerEpisode()}); err != nil {
			t.Fatal(err)
		}
		_, _, episode := f.read(t)
		if episode.Runtime != runtime || !slices.Equal(episode.LockedFields, locks) {
			t.Errorf("episode runtime = %d with locks %v, want %d locked", episode.Runtime, episode.LockedFields, runtime)
		}
	})

	t.Run("an edit saves image slot locks", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-artwork")
		seasonLocks, episodeLocks := []int{fieldPosterLocked, fieldBackdropLocked}, []int{fieldStillLocked}
		if err := f.seasons.UpdateMetadata(ctx, f.season.ContentID, &MetadataUpdate{LockedFields: &seasonLocks}); err != nil {
			t.Fatal(err)
		}
		if err := f.episodes.UpdateMetadata(ctx, f.episode.ContentID, &MetadataUpdate{LockedFields: &episodeLocks}); err != nil {
			t.Fatal(err)
		}
		_, season, episode := f.read(t)
		if !slices.Equal(season.LockedFields, seasonLocks) || !slices.Equal(episode.LockedFields, episodeLocks) {
			t.Errorf("locks = %v, %v, want %v, %v", season.LockedFields, episode.LockedFields, seasonLocks, episodeLocks)
		}
	})

	t.Run("details report the row's own locks", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-detail")
		f.edit(t, []int{fieldNameLocked})
		for _, id := range []string{f.season.ContentID, f.episode.ContentID} {
			detail, err := f.details.GetItemDetail(ctx, id, AccessFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(detail.LockedFields, []int{fieldNameLocked}) {
				t.Errorf("%s locks = %v, want the name lock", id, detail.LockedFields)
			}
		}
	})
}

// A season has no runtime, still or logo, an episode no poster or backdrop,
// and FieldImages locks on the series, so any of those locks on these rows
// would count without guarding anything. Each slot a row shows can lock.
func TestLockableFieldsKeepOnlyWhatARowCanHonor(t *testing.T) {
	requested := []int{fieldNameLocked, fieldRuntimeLocked, fieldImagesLocked, fieldPosterLocked, fieldBackdropLocked, fieldLogoLocked, fieldStillLocked}
	if got := lockableFields(requested, seasonLockedColumns, seasonArtworkLocks); !slices.Equal(got, []int{fieldNameLocked, fieldPosterLocked, fieldBackdropLocked}) {
		t.Errorf("season keeps %v, want the name, poster and backdrop locks", got)
	}
	if got := lockableFields(requested, episodeLockedColumns, episodeArtworkLocks); !slices.Equal(got, []int{fieldNameLocked, fieldRuntimeLocked, fieldStillLocked}) {
		t.Errorf("episode keeps %v, want the name, runtime and still locks", got)
	}
}

// A season or episode stores the title details an admin edits, and the item
// detail returns them. No provider writes them, so a refresh keeps them without
// a lock. The content rating stays the series': it decides age limits. A season
// has no sort title, since seasons order by number.
func TestSeasonEpisodeEditsKeepTitleDetailsDB(t *testing.T) {
	ctx := context.Background()
	f := newArtworkLockFixture(t, "title-details")
	sortTitle, originalTitle, tagline := "Edited sort title", "Edited original title", "Edited tagline"
	imdbID, tmdbID, tvdbID := "tt7654321", "7654321", "1234567"
	edit := &MetadataUpdate{SortTitle: &sortTitle, OriginalTitle: &originalTitle, Tagline: &tagline,
		ImdbID: &imdbID, TmdbID: &tmdbID, TvdbID: &tvdbID}
	if err := f.details.UpdateSeasonMetadata(ctx, f.season.ContentID, edit); err != nil {
		t.Fatal(err)
	}
	if err := f.details.UpdateEpisodeMetadata(ctx, f.episode.ContentID, edit); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		f.seasons.BulkUpsert(ctx, []*models.Season{f.providerSeason()}),
		f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{f.providerEpisode()}),
	); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{f.season.ContentID, f.episode.ContentID} {
		detail, err := f.details.GetItemDetail(ctx, id, AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		got := []string{detail.SortTitle, detail.OriginalTitle, detail.Tagline, detail.ImdbID, detail.TmdbID, detail.TvdbID}
		want := []string{sortTitle, originalTitle, tagline, imdbID, tmdbID, tvdbID}
		if id == f.season.ContentID {
			want[0] = ""
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s detail = %q, want %q", id, got, want)
		}
	}
}

// episodeRowVersion is the xmin of the episode row: it changes when the row is written.
func (f *artworkLockFixture) episodeRowVersion(t *testing.T, contentID string) string {
	t.Helper()
	var xmin string
	if err := f.pool.QueryRow(context.Background(), `SELECT xmin::text FROM episodes WHERE content_id = $1`, contentID).Scan(&xmin); err != nil {
		t.Fatal(err)
	}
	return xmin
}

func (f *artworkLockFixture) storedEpisode(t *testing.T, episodeNumber int) *models.Episode {
	t.Helper()
	ep, err := f.episodes.GetBySeriesAndNumber(context.Background(), f.seriesID, 1, episodeNumber)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

// storeEpisodeProviderIDs stores the IDs on episode 1 through the single upsert.
func (f *artworkLockFixture) storeEpisodeProviderIDs(t *testing.T, imdbID, tmdbID, tvdbID string) {
	t.Helper()
	ep := *f.storedEpisode(t, 1)
	ep.ImdbID, ep.TmdbID, ep.TvdbID = imdbID, tmdbID, tvdbID
	if err := f.episodes.Upsert(context.Background(), &ep); err != nil {
		t.Fatal(err)
	}
}

// episodeWriteKindCase is one way the conflict update assigns a column: change
// alters one input of a stored episode and returns the value that must be stored.
type episodeWriteKindCase struct {
	name   string
	change func(t *testing.T, f *artworkLockFixture, ep *models.Episode) (want string)
	got    func(ep *models.Episode) string
}

func episodeWriteKindCases() []episodeWriteKindCase {
	return []episodeWriteKindCase{
		{"plain assignment", func(_ *testing.T, _ *artworkLockFixture, ep *models.Episode) string {
			ep.MetadataEtag = "etag-2"
			return ep.MetadataEtag
		}, func(ep *models.Episode) string { return ep.MetadataEtag }},
		{"keeps the stored value when the input is null", func(t *testing.T, f *artworkLockFixture, ep *models.Episode) string {
			season := &models.Season{ContentID: f.seriesID + "-s2", SeriesID: f.seriesID, SeasonNumber: 2}
			if err := f.seasons.Upsert(context.Background(), season); err != nil {
				t.Fatal(err)
			}
			ep.SeasonID = season.ContentID
			return season.ContentID
		}, func(ep *models.Episode) string { return ep.SeasonID }},
		{"keeps the stored value when the input is empty", func(_ *testing.T, _ *artworkLockFixture, ep *models.Episode) string {
			ep.DefaultMetadataLanguage = "fr"
			return ep.DefaultMetadataLanguage
		}, func(ep *models.Episode) string { return ep.DefaultMetadataLanguage }},
		{"field-locked column, unlocked", func(_ *testing.T, _ *artworkLockFixture, ep *models.Episode) string {
			ep.Title = "Changed title"
			return ep.Title
		}, func(ep *models.Episode) string { return ep.Title }},
		{"artwork-locked still, series images unlocked", func(_ *testing.T, f *artworkLockFixture, ep *models.Episode) string {
			ep.StillPath = f.path("new-still")
			return ep.StillPath
		}, func(ep *models.Episode) string { return ep.StillPath }},
	}
}

// A refresh rewrites a series' episodes with the values they already hold. Such
// a rewrite must leave the row as it is: a new row version costs write-ahead log
// and vacuum work for nothing. A write that changes a value, whichever way the
// column's assignment takes it, still writes the row.
func TestEpisodeUpsertsWriteOnlyChangedRowsDB(t *testing.T) {
	ctx := context.Background()

	t.Run("identical bulk rewrite", func(t *testing.T) {
		f := newArtworkLockFixture(t, "write-bulk")
		before := f.episodeRowVersion(t, f.episode.ContentID)
		incoming := *f.storedEpisode(t, 1)
		incoming.ContentID = f.seriesID + "-not-the-stored-id"
		if err := f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{&incoming}); err != nil {
			t.Fatal(err)
		}
		if after := f.episodeRowVersion(t, f.episode.ContentID); after != before {
			t.Errorf("row version = %s after rewriting the stored values, want %s", after, before)
		}
		if incoming.ContentID != f.episode.ContentID {
			t.Errorf("content ID written back = %q, want the stored %q", incoming.ContentID, f.episode.ContentID)
		}
	})

	t.Run("identical single upsert", func(t *testing.T) {
		f := newArtworkLockFixture(t, "write-single")
		before := f.episodeRowVersion(t, f.episode.ContentID)
		incoming := *f.storedEpisode(t, 1)
		incoming.ContentID = f.seriesID + "-not-the-stored-id"
		if err := f.episodes.Upsert(ctx, &incoming); err != nil {
			t.Fatal(err)
		}
		if after := f.episodeRowVersion(t, f.episode.ContentID); after != before {
			t.Errorf("row version = %s after rewriting the stored values, want %s", after, before)
		}
		if incoming.ContentID != f.episode.ContentID {
			t.Errorf("content ID written back = %q, want the stored %q", incoming.ContentID, f.episode.ContentID)
		}
	})

	// The stale-ID clear matches every row that holds an incoming ID, the
	// row that owns it included, and used to write that row back unchanged.
	t.Run("owning row keeps its version", func(t *testing.T) {
		f := newArtworkLockFixture(t, "write-owner")
		f.storeEpisodeProviderIDs(t, f.seriesID+"-imdb", f.seriesID+"-tmdb", f.seriesID+"-tvdb")
		before := f.episodeRowVersion(t, f.episode.ContentID)
		incoming := *f.storedEpisode(t, 1)
		if incoming.ImdbID == "" || incoming.TmdbID == "" || incoming.TvdbID == "" {
			t.Fatalf("stored IDs = %q, %q, %q, want all three set", incoming.ImdbID, incoming.TmdbID, incoming.TvdbID)
		}
		if err := f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{&incoming}); err != nil {
			t.Fatal(err)
		}
		if after := f.episodeRowVersion(t, f.episode.ContentID); after != before {
			t.Errorf("row version = %s after rewriting the stored IDs, want %s", after, before)
		}
	})

	// One batch moves an ID to another episode and keeps the first one's
	// other ID: the first loses only the moved one. Losing an ID changes the
	// first episode's identity, so its updated_at advances even though its
	// own upsert then writes nothing: marker polling re-checks episodes by it.
	t.Run("mixed ownership", func(t *testing.T) {
		f := newArtworkLockFixture(t, "write-mixed")
		imdbID, tmdbID := f.seriesID+"-imdb1", f.seriesID+"-tmdb2"
		f.storeEpisodeProviderIDs(t, imdbID, tmdbID, "")
		second := &models.Episode{ContentID: f.seriesID + "-s1e2", SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 2}
		if err := f.episodes.Upsert(ctx, second); err != nil {
			t.Fatal(err)
		}
		first := *f.storedEpisode(t, 1)
		first.TmdbID = ""
		moved := *f.storedEpisode(t, 2)
		moved.TmdbID = tmdbID
		if err := f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{&first, &moved}); err != nil {
			t.Fatal(err)
		}
		if got := f.storedEpisode(t, 1); got.ImdbID != imdbID || got.TmdbID != "" {
			t.Errorf("episode 1 IDs = %q, %q, want %q and none", got.ImdbID, got.TmdbID, imdbID)
		} else if !got.UpdatedAt.After(first.UpdatedAt) {
			t.Errorf("episode 1 updated_at = %v after losing its TMDB ID, want later than %v", got.UpdatedAt, first.UpdatedAt)
		}
		if got := f.storedEpisode(t, 2); got.TmdbID != tmdbID {
			t.Errorf("episode 2 TMDB ID = %q, want %q", got.TmdbID, tmdbID)
		}
	})

	// One case per way the conflict update assigns a column; each changes one
	// input and must write the row and store the new value.
	for _, tc := range episodeWriteKindCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newArtworkLockFixture(t, "write-kind")
			before := f.episodeRowVersion(t, f.episode.ContentID)
			incoming := *f.storedEpisode(t, 1)
			want := tc.change(t, f, &incoming)
			if err := f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{&incoming}); err != nil {
				t.Fatal(err)
			}
			if after := f.episodeRowVersion(t, f.episode.ContentID); after == before {
				t.Errorf("row version = %s after changing one input, want a new version", after)
			}
			if got := tc.got(f.storedEpisode(t, 1)); got != want {
				t.Errorf("stored value = %q, want %q", got, want)
			}
		})
	}
}

// A provider can fill the slot between the scanner's lookup and its write.
func TestFallbackInsertPreservesProviderSeasonDB(t *testing.T) {
	ctx := context.Background()
	f := newArtworkLockFixture(t, "fallback-season")
	if _, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, 2); !errors.Is(err, ErrSeasonNotFound) {
		t.Fatalf("initial lookup: %v", err)
	}
	provider := f.providerSeason()
	provider.SeasonNumber, provider.ContentID = 2, f.seriesID+"-provider"
	provider.MetadataSource, provider.MetadataS3Path, provider.MetadataEtag = "tmdb", "season.json", "season-etag"
	if err := f.seasons.Upsert(ctx, provider); err != nil {
		t.Fatal(err)
	}
	before, err := f.seasons.GetByID(ctx, provider.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	fallback := &models.Season{ContentID: f.seriesID + "-fallback", SeriesID: f.seriesID, SeasonNumber: 2, Title: "Season 2", MetadataSource: "scanner_fallback"}
	if err := f.seasons.InsertFallback(ctx, fallback); err != nil {
		t.Fatal(err)
	}
	after, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if fallback.ContentID != provider.ContentID || !reflect.DeepEqual(before, after) {
		t.Fatalf("fallback returned %q; before %+v, after %+v", fallback.ContentID, before, after)
	}

	// A genuinely empty slot still gets a readable placeholder.
	fallback.ContentID = f.seriesID + "-new"
	fallback.SeasonNumber = 3
	fallback.Title = "Season 3"
	if err := f.seasons.InsertFallback(ctx, fallback); err != nil {
		t.Fatal(err)
	}
	created, err := f.seasons.GetByID(ctx, fallback.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	if created.Title != fallback.Title || created.MetadataSource != "scanner_fallback" || created.DefaultMetadataLanguage != "" {
		t.Fatalf("created placeholder: %+v", created)
	}
}

func TestFallbackInsertPreservesProviderEpisodeDB(t *testing.T) {
	ctx := context.Background()
	f := newArtworkLockFixture(t, "fallback-episode")
	if _, err := f.episodes.GetBySeriesAndNumber(ctx, f.seriesID, 1, 2); !errors.Is(err, ErrEpisodeNotFound) {
		t.Fatalf("initial lookup: %v", err)
	}
	provider := f.providerEpisode()
	provider.EpisodeNumber, provider.ContentID = 2, f.seriesID+"-provider"
	provider.MetadataSource, provider.MetadataS3Path, provider.MetadataEtag = "tmdb", "episode.json", "episode-etag"
	provider.TmdbID = "901"
	if err := f.episodes.Upsert(ctx, provider); err != nil {
		t.Fatal(err)
	}
	before, err := f.episodes.GetByID(ctx, provider.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	fallback := &models.Episode{ContentID: f.seriesID + "-fallback", SeriesID: f.seriesID, SeasonID: f.season.ContentID, SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode 2", MetadataSource: "scanner_fallback"}
	if err := f.episodes.InsertFallback(ctx, fallback); err != nil {
		t.Fatal(err)
	}
	after, err := f.episodes.GetBySeriesAndNumber(ctx, f.seriesID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if fallback.ContentID != provider.ContentID || !reflect.DeepEqual(before, after) {
		t.Fatalf("fallback returned %q; before %+v, after %+v", fallback.ContentID, before, after)
	}

	// A genuinely empty slot still gets a readable placeholder.
	fallback.ContentID = f.seriesID + "-new"
	fallback.EpisodeNumber = 3
	fallback.Title = "Episode 3"
	if err := f.episodes.InsertFallback(ctx, fallback); err != nil {
		t.Fatal(err)
	}
	created, err := f.episodes.GetByID(ctx, fallback.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	if created.Title != fallback.Title || created.MetadataSource != "scanner_fallback" || created.DefaultMetadataLanguage != "" {
		t.Fatalf("created placeholder: %+v", created)
	}
}

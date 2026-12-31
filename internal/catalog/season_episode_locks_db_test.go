package catalog

import (
	"context"
	"errors"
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
	return &models.Season{ContentID: f.season.ContentID, SeriesID: f.seriesID, SeasonNumber: 1, Title: "Provider season", Overview: "Provider overview", OverviewLanguage: "en", AirDate: &lockTestProviderDate}
}

func (f *artworkLockFixture) providerEpisode() *models.Episode {
	return &models.Episode{ContentID: f.episode.ContentID, SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 1, Title: "Provider episode", Overview: "Provider overview", OverviewLanguage: "en", AirDate: &lockTestProviderDate}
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
			if season.OverviewLanguage != "" || episode.OverviewLanguage != "" {
				t.Errorf("overview languages = %q, %q, want none: the locked edits are in the row's", season.OverviewLanguage, episode.OverviewLanguage)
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

	t.Run("an unlocked overview takes its language along", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-language")
		check := func(step, want string) {
			t.Helper()
			if _, season, episode := f.read(t); season.OverviewLanguage != want || episode.OverviewLanguage != want {
				t.Errorf("%s: overview languages = %q, %q, want %q", step, season.OverviewLanguage, episode.OverviewLanguage, want)
			}
		}
		// The second refresh finds the same text, stored before its language was.
		for _, language := range []string{"", "en"} {
			season, episode := f.providerSeason(), f.providerEpisode()
			season.OverviewLanguage, episode.OverviewLanguage = language, language
			if err := errors.Join(
				f.seasons.BulkUpsert(ctx, []*models.Season{season}),
				f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{episode}),
			); err != nil {
				t.Fatal(err)
			}
			check("refresh", language)
		}
		// The edit form sends the overview back with every save.
		overview := "Provider overview"
		same := &MetadataUpdate{Overview: &overview}
		if err := errors.Join(f.seasons.UpdateMetadata(ctx, f.season.ContentID, same), f.episodes.UpdateMetadata(ctx, f.episode.ContentID, same)); err != nil {
			t.Fatal(err)
		}
		check("unchanged save", "en")
		f.edit(t, nil)
		check("edit", "")
	})

	t.Run("a locked overview keeps its language when the row's changes", func(t *testing.T) {
		f := newArtworkLockFixture(t, "locks-row-language")
		season, episode := f.providerSeason(), f.providerEpisode()
		// The last write finds the row already in Slovak.
		for _, language := range []string{"en", "sk", "sk"} {
			f.edit(t, []int{fieldOverviewLocked})
			season.DefaultMetadataLanguage, episode.DefaultMetadataLanguage = language, language
			if err := errors.Join(f.seasons.Upsert(ctx, season), f.episodes.Upsert(ctx, episode)); err != nil {
				t.Fatal(err)
			}
		}
		_, gotSeason, gotEpisode := f.read(t)
		if gotSeason.DefaultMetadataLanguage != "sk" || gotSeason.OverviewTextLanguage() != "en" ||
			gotEpisode.DefaultMetadataLanguage != "sk" || gotEpisode.OverviewTextLanguage() != "en" {
			t.Errorf("season %q with %q text, episode %q with %q text, want Slovak rows with English text",
				gotSeason.DefaultMetadataLanguage, gotSeason.OverviewTextLanguage(), gotEpisode.DefaultMetadataLanguage, gotEpisode.OverviewTextLanguage())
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

// Two editors who read the same lock list each change one lock. The later write
// waits for the earlier one and must keep its lock, on a series, a season and
// an episode.
func TestLockChangesKeepConcurrentLocksDB(t *testing.T) {
	ctx := context.Background()
	f := newArtworkLockFixture(t, "lock-changes")
	const stored = fieldOverviewLocked // held before both edits
	for _, tc := range []struct {
		name, table, id string
		update          func(context.Context, string, *MetadataUpdate) error
		first, second   int // each editor's added lock
	}{
		{"series", "media_items", f.seriesID, f.details.UpdateMediaItemMetadata, fieldPosterLocked, fieldBackdropLocked},
		{"season", "seasons", f.season.ContentID, f.details.UpdateSeasonMetadata, fieldPosterLocked, fieldBackdropLocked},
		{"episode", "episodes", f.episode.ContentID, f.details.UpdateEpisodeMetadata, fieldNameLocked, fieldStillLocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.update(ctx, tc.id, &MetadataUpdate{LockedFields: &[]int{stored}}); err != nil {
				t.Fatal(err)
			}
			// The first editor's write holds the row until the second waits on it.
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `UPDATE `+tc.table+` SET locked_fields = array_append(locked_fields, $2) WHERE content_id = $1`, tc.id, tc.first); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- tc.update(ctx, tc.id, &MetadataUpdate{LockFields: []int{tc.second}, UnlockFields: []int{stored}})
			}()
			waitForLockWaiter(t, f.pool, tx.Conn().PgConn().PID())
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var got []int
			if err := f.pool.QueryRow(ctx, `SELECT locked_fields FROM `+tc.table+` WHERE content_id = $1`, tc.id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := []int{tc.first, tc.second}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("locked_fields = %v, want %v", got, want)
			}
		})
	}
}

// An unchanged season is absent from INSERT ... RETURNING. It must still
// supply its stored ID, even among changes to other seasons numbered alike.
func TestSeasonRefreshKeepsUnchangedRowsDB(t *testing.T) {
	ctx := t.Context()
	first := newArtworkLockFixture(t, "same-season")
	second := newArtworkLockFixture(t, "other-season")
	first.edit(t, []int{fieldNameLocked, fieldOverviewLocked, fieldReleaseDatesLocked})
	season := *first.season
	season.ContentID = "candidate-" + first.seriesID
	season.Title = "Ignored provider title"
	batchEquivExec(t, first.pool, `UPDATE seasons SET updated_at = '2000-06-01' WHERE content_id = $1`, first.season.ContentID)
	check := func() {
		t.Helper()
		stored, err := first.seasons.GetBySeriesAndNumber(ctx, first.seriesID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if season.ContentID != stored.ContentID || stored.Title != lockTestEditedTitle || stored.UpdatedAt.Year() != 2000 {
			t.Errorf("refreshed ID %q, stored %q, title %q, updated %v", season.ContentID, stored.ContentID, stored.Title, stored.UpdatedAt)
		}
	}
	if err := first.seasons.Upsert(ctx, &season); err != nil {
		t.Fatal(err)
	}
	check()
	season.ContentID = "candidate-" + first.seriesID
	other := second.providerSeason()
	other.ContentID = "candidate-" + second.seriesID
	if err := first.seasons.BulkUpsert(ctx, []*models.Season{&season, other}); err != nil {
		t.Fatal(err)
	}
	check()
	got, err := second.seasons.GetBySeriesAndNumber(ctx, second.seriesID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if other.ContentID != second.season.ContentID || got.Title != other.Title {
		t.Errorf("changed season ID %q, title %q", other.ContentID, got.Title)
	}
}

// Another writer can create the season after the refresh looked for it. When
// the values match, the upsert skips the row and returns nothing, so without a
// retry the caller would get no ID, and its episodes no season.
func TestSeasonRefreshFindsSeasonCreatedMeanwhileDB(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name  string
		write func(*SeasonRepository, *models.Season) error
	}{
		{"single", func(r *SeasonRepository, s *models.Season) error { return r.Upsert(ctx, s) }},
		{"batch", func(r *SeasonRepository, s *models.Season) error { return r.BulkUpsert(ctx, []*models.Season{s}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newArtworkLockFixture(t, "season-meanwhile-"+tc.name)
			created := f.seriesID + "-s2"
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `
				INSERT INTO seasons (content_id, series_id, season_number, title, overview, air_date, poster_path,
					poster_source_path, poster_thumbhash, metadata_s3_path, metadata_etag, metadata_source)
				SELECT $1, series_id, 2, title, overview, air_date, poster_path,
					poster_source_path, poster_thumbhash, metadata_s3_path, metadata_etag, metadata_source
				FROM seasons WHERE content_id = $2`, created, f.season.ContentID); err != nil {
				t.Fatal(err)
			}

			season := *f.season
			season.ContentID, season.SeasonNumber = "candidate-"+f.seriesID, 2
			done := make(chan error, 1)
			go func() { done <- tc.write(f.seasons, &season) }()
			// The refresh found no season and now waits on the uncommitted one.
			waitForLockWaiter(t, f.pool, tx.Conn().PgConn().PID())
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if season.ContentID != created {
				t.Errorf("refreshed season ID = %q, want the stored %q", season.ContentID, created)
			}
		})
	}
}

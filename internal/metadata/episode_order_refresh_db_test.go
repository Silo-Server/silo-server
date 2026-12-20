package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// seedEpisodeRows stores season 1 of series with one episode per TVDB ID, at
// episodes 1, 2, … in order, and returns their content IDs.
func seedEpisodeRows(t *testing.T, f *identifyLockFixture, series string, tvdbIDs ...string) []string {
	t.Helper()
	ctx := t.Context()
	seasonID, _ := contentid.ForSeason(series, 1)
	if err := f.seasons.Upsert(ctx, &models.Season{ContentID: seasonID, SeriesID: series, SeasonNumber: 1, Title: "Season 1",
		DefaultMetadataLanguage: "en", MetadataSource: "provider"}); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(tvdbIDs))
	for i, tvdbID := range tvdbIDs {
		ids[i], _ = contentid.ForEpisode(series, 1, i+1)
		if err := f.episodes.Upsert(ctx, &models.Episode{ContentID: ids[i], SeriesID: series, SeasonID: seasonID, SeasonNumber: 1,
			EpisodeNumber: i + 1, TvdbID: tvdbID, Title: "Stored " + tvdbID, DefaultMetadataLanguage: "en", MetadataSource: "provider"}); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// tvdbAt returns the TVDB ID of the series' row at season 1, episode n.
func tvdbAt(t *testing.T, f *identifyLockFixture, series string, n int) string {
	t.Helper()
	episode, err := f.episodes.GetBySeriesAndNumber(t.Context(), series, 1, n)
	if err != nil {
		t.Fatal(err)
	}
	return episode.TvdbID
}

func shortLockTimeoutPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["lock_timeout"] = "500ms"
	impatient, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(impatient.Close)
	return impatient
}

// A renumber that fails (here a row lock it cannot take in time) leaves the
// episodes as stored and fails the refresh, so the job reports it instead of
// succeeding with the old order still shown.
func TestRefreshReportsAFailedRenumberDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	impatient := shortLockTimeoutPool(t)
	f := newIdentifyLockFixture(impatient)
	series, tvdbID, _ := insertRenumberTestSeries(t, pool, 640_000_000, "Locked show")
	if err := f.providerIDs.ReplaceByContentID(t.Context(), series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	ids := seedEpisodeRows(t, f, series, "a"+tvdbID, "b"+tvdbID)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO series_episode_orders (series_id, provider, order_id, layout) VALUES ($1, 'tvdb', 'dvd', 'seasons')`, series); err != nil {
		t.Fatal(err)
	}
	// DVD order swaps the two episodes.
	tvdb := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:   map[string]*MetadataResult{"en": {Title: "Locked show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "B", ProviderIDs: map[string]string{"tvdb": "b" + tvdbID}, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(2)},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "A", ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(1)},
		}},
	}
	holder, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(t.Context(), `SELECT 1 FROM episodes WHERE content_id = ANY($1) FOR UPDATE`, ids); err != nil {
		t.Fatal(err)
	}

	_, err = f.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: series, Language: "en", Mode: ModeScheduledRefresh}, []Provider{tvdb})
	if err == nil || !strings.Contains(err.Error(), "renumber") {
		t.Errorf("refresh error = %v, want the failed renumber", err)
	}
	_ = holder.Rollback(t.Context())
	if got := tvdbAt(t, f, series, 1); got != "a"+tvdbID {
		t.Errorf("S01E01 holds %q after a failed renumber, want the stored episode", got)
	}
}

// A localization pass of a series in another order does not renumber, so it
// must not write the new order's episode onto a row the canonical pass has
// not moved yet: that row is still another episode.
func TestLocalizationPassLeavesUnmovedRowsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, _, _ := insertRenumberTestSeries(t, pool, 650_000_000, "Localized show")
	ids := seedEpisodeRows(t, f, series, "a1", "a2")
	item, err := f.items.GetByID(t.Context(), series)
	if err != nil {
		t.Fatal(err)
	}
	ctx := withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", fileNumbers: true})
	dvd := []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Dritte", ProviderIDs: map[string]string{"tvdb": "a3"},
		DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3), FileSeasonNumber: 1, FileEpisodeNumber: 3, FileNumbered: true}}

	if _, _, err := f.service.persistSeasonAndEpisodeRows(ctx, item, map[string]string{"tvdb": item.TvdbID}, "en", "de",
		[]SeasonResult{{SeasonNumber: 1}}, dvd, MergeReplaceUnlocked); err != nil {
		t.Fatal(err)
	}

	if got := tvdbAt(t, f, series, 2); got != "a2" {
		t.Errorf("S01E02 tvdb = %q, want the stored a2", got)
	}
	var localized, fileNumbered int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM episode_localizations WHERE episode_content_id = $1 AND title = 'Dritte'`, ids[1]).
		Scan(&localized); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM episodes WHERE series_id = $1 AND file_season_number IS NOT NULL`, series).
		Scan(&fileNumbered); err != nil {
		t.Fatal(err)
	}
	if localized != 0 || fileNumbered != 0 {
		t.Errorf("localization pass wrote %d 'de' titles of another episode and %d file numbers, want none", localized, fileNumbered)
	}
}

// refreshSeriesWith runs a scheduled refresh of seriesID on providers, in
// chain order.
func refreshSeriesWith(t *testing.T, f *identifyLockFixture, seriesID string, providers ...Provider) {
	t.Helper()
	if _, err := f.service.ProcessWithProviders(t.Context(), ProcessRequest{
		ContentID: seriesID, Language: "en", Mode: ModeScheduledRefresh,
	}, providers); err != nil {
		t.Fatalf("refresh: %v", err)
	}
}

// A series without its own order merges its providers by number, as before
// episode orders: TMDB's overview fills the TVDB episode at the same numbers
// although the two share no IDs or air dates, and no row records a provider
// numbering, since no provider renumbered the series.
func TestDefaultOrderSeriesMergesProvidersByNumberDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, tvdbID, _ := insertRenumberTestSeries(t, pool, 620_000_000, "Default order show")
	if err := f.providerIDs.ReplaceByContentID(t.Context(), series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	tvdb := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:    map[string]*MetadataResult{"en": {Title: "Default order show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", ProviderIDs: map[string]string{"tvdb": "t1" + tvdbID}}}},
	}
	tmdb := &languageTextProvider{slug: "tmdb", types: []string{"series"},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", Overview: "TMDB overview",
			ProviderIDs: map[string]string{"tmdb": "m1" + tvdbID}}}},
	}

	refreshSeriesWith(t, f, series, tvdb, tmdb)

	episode, err := f.episodes.GetBySeriesAndNumber(t.Context(), series, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if episode.Overview != "TMDB overview" {
		t.Errorf("S01E01 overview = %q, want TMDB's, merged by number", episode.Overview)
	}
	var stamped int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM episodes WHERE series_id = $1 AND provider_numbering IS NOT NULL`, series).
		Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != 0 {
		t.Errorf("%d episode rows record a provider numbering, want none for a series in its default order", stamped)
	}
}

// A parked row (unlisted) keeps the file numbers an earlier order gave it, so
// it says nothing about how the series is numbered now.
func TestSeriesShowsOtherNumberingIgnoresUnlistedRowsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	f.service.chainRepo = NewChainRepository(pool)
	series, _, _ := insertRenumberTestSeries(t, pool, 630_000_000, "Reverted show")
	id, ok := contentid.ForEpisode(series, 1, 9)
	if !ok {
		t.Fatal("content id did not compose")
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, default_metadata_language,
		                      metadata_source, file_season_number, file_episode_number, unlisted)
		VALUES ($1, $2, 1, 9, 'Parked', 'en', 'provider', -1, -1, true)`, id, series); err != nil {
		t.Fatal(err)
	}
	reordered, err := f.service.seriesShowsOtherNumbering(t.Context(), series, 0)
	if err != nil {
		t.Fatal(err)
	}
	if reordered {
		t.Fatal("seriesShowsOtherNumbering = true for a series whose only renumbered row is unlisted")
	}
}

// episodeFailingProvider answers like its languageTextProvider except that
// every episodes call fails with err.
type episodeFailingProvider struct {
	*languageTextProvider
	err error
}

func (p episodeFailingProvider) GetEpisodes(context.Context, EpisodesRequest) ([]EpisodeResult, error) {
	return nil, p.err
}

// When the provider that numbers a reordered series does not answer, the
// library's NFO episodes, numbered like the files, must not be written by
// number onto rows the order numbered: the stored episodes stay. A failure
// fails the refresh, since the order was not applied; a provider that does
// not know the series (404) is no failure.
func TestReorderedSeriesKeepsEpisodesWithoutItsProviderDB(t *testing.T) {
	for i, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"provider down", errors.New("tvdb: HTTP 503: unavailable"), true},
		{"series unknown", errors.New("tvdb: HTTP 404: not found"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := chainBuiltinTestPool(t)
			f := newIdentifyLockFixture(pool)
			series, tvdbID, _ := insertRenumberTestSeries(t, pool, 670_000_000+int64(i)*10_000_000, "Provider down show")
			if err := f.providerIDs.ReplaceByContentID(t.Context(), series, map[string]string{"tvdb": tvdbID}); err != nil {
				t.Fatal(err)
			}
			seedEpisodeRows(t, f, series, "a"+tvdbID, "b"+tvdbID)
			if _, err := pool.Exec(t.Context(), `
				INSERT INTO series_episode_orders (series_id, provider, order_id, layout) VALUES ($1, 'tvdb', 'dvd', 'seasons')`, series); err != nil {
				t.Fatal(err)
			}
			tvdb := episodeFailingProvider{err: tc.err, languageTextProvider: &languageTextProvider{slug: "tvdb", types: []string{"series"},
				items:   map[string]*MetadataResult{"en": {Title: "Provider down show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
				seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
			}}
			// The files name the episodes in aired order; the series shows DVD order.
			nfo := &localEpisodeStubProvider{episodes: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "NFO B", ProviderIDs: map[string]string{"tvdb": "b" + tvdbID}},
				{SeasonNumber: 1, EpisodeNumber: 3, Title: "NFO C"},
			}}

			_, err := f.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: series, Language: "en", Mode: ModeScheduledRefresh},
				[]Provider{nfo, tvdb})

			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("refresh error = %v, want an error: %v", err, tc.wantErr)
			}
			rows, err := pool.Query(t.Context(), `
				SELECT episode_number, title, COALESCE(tvdb_id, '') FROM episodes WHERE series_id = $1 ORDER BY episode_number`, series)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
				var number int
				var title, id string
				err := row.Scan(&number, &title, &id)
				return fmt.Sprintf("E%d %s %s", number, title, id), err
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"E1 Stored a" + tvdbID + " a" + tvdbID, "E2 Stored b" + tvdbID + " b" + tvdbID}
			if !slices.Equal(got, want) {
				t.Errorf("episodes = %q, want the stored %q", got, want)
			}
		})
	}
}

// renumberTwice renumbers series to targets twice, as two refreshes of the
// same order, with the targets' file numbers known.
func renumberTwice(t *testing.T, f *identifyLockFixture, series string, targets []EpisodeResult) {
	t.Helper()
	ctx := withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", fileNumbers: true})
	for range 2 {
		if err := f.service.renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, targets, "tvdb"); err != nil {
			t.Fatal(err)
		}
	}
}

// A placeholder the order leaves unplaced is parked after the season's last
// episode, and still stands in for its file S01E02. The next refresh must not
// read its parked numbers as its file's: they are the file numbers of another
// episode, which would take the placeholder's watch progress.
func TestParkedPlaceholderKeepsItsFileNumbersDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, tvdbID, nonce := insertRenumberTestSeries(t, pool, 690_000_000, "Parked placeholder show")
	seedEpisodeRows(t, f, series, "a"+tvdbID)
	seasonID, _ := contentid.ForSeason(series, 1)
	second, _ := contentid.ForEpisode(series, 1, 3)
	placeholder, _ := contentid.ForEpisode(series, 1, 2)
	for _, e := range []models.Episode{
		{ContentID: second, EpisodeNumber: 3, TvdbID: "b" + tvdbID, Title: "B", MetadataSource: "provider"},
		{ContentID: placeholder, EpisodeNumber: 2, Title: "Episode 2", MetadataSource: "scanner_fallback"},
	} {
		e.SeriesID, e.SeasonID, e.SeasonNumber, e.DefaultMetadataLanguage = series, seasonID, 1, "en"
		if err := f.episodes.Upsert(t.Context(), &e); err != nil {
			t.Fatal(err)
		}
	}
	folder := insertTestFolder(t, pool, "series")
	var fileID int
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		VALUES ($1, $2, 1, $3, $4, 1, 2) RETURNING id`,
		folder, fmt.Sprintf("/tv/Parked-%d/Season 01/Parked - S01E02.mkv", nonce), series, placeholder).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE id = $1`, fileID) })
	userID := insertRenumberTestProgress(t, pool, "parked", nonce, placeholder, 300, 1440)
	// B is shown at S1E2 and its file is named S01E03; no episode's file is
	// S01E02, so the placeholder parks at S1E3.
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tvdb": "b" + tvdbID}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 3},
	}

	renumberTwice(t, f, series, targets)

	var number int
	var fileEpisode *int
	if err := pool.QueryRow(t.Context(), `SELECT episode_number, file_episode_number FROM episodes WHERE content_id = $1`, placeholder).
		Scan(&number, &fileEpisode); err != nil {
		t.Fatalf("placeholder row: %v", err)
	}
	if number != 3 || fileEpisode == nil || *fileEpisode != 2 {
		t.Errorf("placeholder at E%d with file episode %v, want parked at E3 with file episode 2", number, fileEpisode)
	}
	var on string
	if err := pool.QueryRow(t.Context(), `SELECT media_item_id FROM user_watch_progress WHERE user_id = $1`, userID).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != placeholder {
		t.Errorf("the placeholder's progress is on %s, want it kept on %s", on, placeholder)
	}
}

// The order drops A's file (file numbers -1), and the file it held, S01E05,
// names B, which no row holds yet. The renumber's relink finds no row at
// S01E05 and leaves the file on A; the same refresh then creates B, so the
// file moves to B in that refresh rather than the next.
func TestCreatedEpisodeTakesItsFileInOneRefreshDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, tvdbID, nonce := insertRenumberTestSeries(t, pool, 710_000_000, "New owner show")
	ids := seedEpisodeRows(t, f, series, "a"+tvdbID)
	folder := insertTestFolder(t, pool, "series")
	var fileID int
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		VALUES ($1, $2, 1, $3, $4, 1, 5) RETURNING id`,
		folder, fmt.Sprintf("/tv/Owner-%d/Season 01/Owner - S01E05.mkv", nonce), series, ids[0]).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE id = $1`, fileID) })
	item, err := f.items.GetByID(t.Context(), series)
	if err != nil {
		t.Fatal(err)
	}
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, Title: "A", ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}},
		{SeasonNumber: 1, EpisodeNumber: 2, Title: "B", ProviderIDs: map[string]string{"tvdb": "b" + tvdbID},
			FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 5},
	}
	ctx := withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", fileNumbers: true})

	if _, _, err := f.service.persistSeasonAndEpisodeRows(ctx, item, map[string]string{"tvdb": tvdbID}, "en", "en",
		[]SeasonResult{{SeasonNumber: 1}}, targets, MergeReplaceUnlocked); err != nil {
		t.Fatal(err)
	}

	var on string
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(e.tvdb_id, '') FROM media_files mf JOIN episodes e ON e.content_id = mf.episode_id WHERE mf.id = $1`, fileID).
		Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != "b"+tvdbID {
		t.Errorf("S01E05.mkv is on the episode with tvdb %q, want the created B", on)
	}
}

// cacheSeriesChains makes providers every chain of the series' library and
// of library 0, as a scoped refresh resolves both.
func cacheSeriesChains(t *testing.T, pool *pgxpool.Pool, f *identifyLockFixture, seriesID string, providers ...Provider) {
	t.Helper()
	var folder int
	if err := pool.QueryRow(t.Context(), `SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1`, seriesID).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(time.Hour)
	f.service.chainCache = map[string]chainCacheEntry{}
	for _, key := range []string{"0", strconv.Itoa(folder)} {
		for _, kind := range []string{"series", "season", "episode"} {
			f.service.chainCache[key+":"+kind] = chainCacheEntry{providers: providers, expiresAt: expiresAt}
		}
	}
}

type defaultOrderAnimeFixture struct {
	series, tvdbID                            string
	epS1E1, epS1E2Ghost, epS1E3Linked, epS2E1 string
}

func seedDefaultOrderAnimeSeries(t *testing.T, pool *pgxpool.Pool, f *identifyLockFixture) defaultOrderAnimeFixture {
	t.Helper()
	ctx := t.Context()
	series, tvdbID, nonce := insertRenumberTestSeries(t, pool, 720_000_000, "Blue Box")
	if err := f.providerIDs.ReplaceByContentID(ctx, series, map[string]string{"tvdb": tvdbID, "tmdb": "m" + tvdbID}); err != nil {
		t.Fatal(err)
	}
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}
	for _, s := range []int{1, 2, 3} {
		sid, _ := contentid.ForSeason(series, s)
		if err := f.seasons.Upsert(ctx, &models.Season{
			ContentID: sid, SeriesID: series, SeasonNumber: s,
			Title: fmt.Sprintf("Season %d", s), DefaultMetadataLanguage: "en", MetadataSource: "provider",
		}); err != nil {
			t.Fatal(err)
		}
	}
	s1ID, _ := contentid.ForSeason(series, 1)
	s2ID, _ := contentid.ForSeason(series, 2)
	fx := defaultOrderAnimeFixture{series: series, tvdbID: tvdbID}
	fx.epS1E1, _ = contentid.ForEpisode(series, 1, 1)
	fx.epS1E2Ghost, _ = contentid.ForEpisode(series, 1, 2)
	fx.epS1E3Linked, _ = contentid.ForEpisode(series, 1, 3)
	fx.epS2E1, _ = contentid.ForEpisode(series, 2, 1)
	for _, e := range []models.Episode{
		{ContentID: fx.epS1E1, SeasonID: s1ID, SeasonNumber: 1, EpisodeNumber: 1, TvdbID: "t1" + tvdbID, Title: "Ep 1"},
		{ContentID: fx.epS1E2Ghost, SeasonID: s1ID, SeasonNumber: 1, EpisodeNumber: 2, TmdbID: "m2" + tvdbID, Title: "Episode 2"},
		{ContentID: fx.epS1E3Linked, SeasonID: s1ID, SeasonNumber: 1, EpisodeNumber: 3, TmdbID: "m3" + tvdbID, Title: "Episode 3"},
		{ContentID: fx.epS2E1, SeasonID: s2ID, SeasonNumber: 2, EpisodeNumber: 1, TvdbID: "t21" + tvdbID, Title: "TBA"},
	} {
		e.SeriesID, e.DefaultMetadataLanguage, e.MetadataSource = series, "en", "provider"
		if err := f.episodes.Upsert(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	var linkedFileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		VALUES ($1, $2, 1, $3, $4, 1, 3) RETURNING id`,
		folder, fmt.Sprintf("/tv/BlueBox-%d/Season 01/Blue Box - S01E03.mkv", nonce), series, fx.epS1E3Linked).Scan(&linkedFileID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE id = $1`, linkedFileID) })
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, fx.epS1E3Linked, folder); err != nil {
		t.Fatal(err)
	}
	return fx
}

func refreshWithChildProvider(t *testing.T, f *identifyLockFixture, series, language string, first, tvdb Provider) {
	t.Helper()
	ctx := t.Context()
	req, err := f.service.prepareProcessRequest(ctx, ProcessRequest{ContentID: series, Language: language, Mode: ModeScheduledRefresh})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.processInternal(ctx, req, func(kind string) ([]Provider, error) {
		if kind == "season" || kind == "episode" {
			return []Provider{first, tvdb}, nil
		}
		return []Provider{tvdb}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A translation can add an episode that no canonical refresh has listed.
// A plugin without its own ID cannot confirm that number.
func TestDefaultOrderTranslationWithoutPluginIDDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	ctx := t.Context()
	art := &PluginProvider{capabilityID: "artwork"}
	tvdb := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:    map[string]*MetadataResult{"fr": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}}},
		seasons:  map[string][]SeasonResult{"fr": {{SeasonNumber: 1}}},
		episodes: map[string][]EpisodeResult{"fr": {{SeasonNumber: 1, EpisodeNumber: 8, Title: "Episode 8 FR", ProviderIDs: map[string]string{"tvdb": "t8" + fx.tvdbID}}}},
	}
	refreshWithChildProvider(t, f, fx.series, "fr", art, tvdb)
	var hidden bool
	if err := pool.QueryRow(ctx, "SELECT unlisted FROM episodes WHERE series_id = $1 AND season_number = 1 AND episode_number = 8", fx.series).Scan(&hidden); err != nil {
		t.Fatal(err)
	}
	if !hidden {
		t.Error("translation published a new fileless episode")
	}
}

func seedDefaultOrderFallback(t *testing.T, pool *pgxpool.Pool, f *identifyLockFixture) (defaultOrderAnimeFixture, *languageTextProvider) {
	t.Helper()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	tvdb := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:    map[string]*MetadataResult{"en": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}}},
		seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 1}}},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: map[string]string{"tvdb": "t1" + fx.tvdbID}}}},
	}
	return fx, tvdb
}

func checkFallbackLocks(t *testing.T, pool *pgxpool.Pool, series string, art int, listing defaultOrderListing) {
	t.Helper()
	ctx := t.Context()
	other := insertTestFolder(t, pool, "series")
	disabled := insertTestInstallation(t, pool, "plugin", false)
	insertTestCapability(t, pool, disabled, "disabled", "{}")
	impatient := shortLockTimeoutPool(t)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if ok, err := fallbackChainCurrent(ctx, tx, series, listing); err != nil || !ok {
		t.Fatalf("initial chain = %v, %v", ok, err)
	}
	assertBlocked := func(query string, args ...any) {
		t.Helper()
		writer, err := impatient.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Rollback(ctx) }()
		_, err = writer.Exec(ctx, query, args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Errorf("expected lock timeout on %s, got %v", query, err)
		}
	}
	assertBlocked("INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)", series, other)
	assertBlocked("UPDATE plugin_installations SET enabled = NOT enabled WHERE id = $1", art)
	assertBlocked("UPDATE plugin_installations SET enabled = NOT enabled WHERE id = $1", disabled)
}

func TestDefaultOrderFallbackChecksChainDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	fx, _ := seedDefaultOrderFallback(t, pool, f)
	ctx := t.Context()
	var folder int
	if err := pool.QueryRow(ctx, "SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1", fx.series).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	art := insertTestInstallation(t, pool, "plugin", true)
	tvdb := insertTestInstallation(t, pool, "plugin", true)
	tmdb := insertTestInstallation(t, pool, "plugin", true)
	entries := []ChainEntry{
		{PluginInstallationID: art, CapabilityID: "artwork", ContentLevel: "episode", Enabled: true, Priority: 1},
		{PluginInstallationID: tvdb, CapabilityID: "tvdb", ContentLevel: "episode", Enabled: true, Priority: 2},
		{PluginInstallationID: tmdb, CapabilityID: "tmdb", ContentLevel: "episode", Enabled: true, Priority: 3},
	}
	repo := NewChainRepository(pool)
	if err := repo.SetChain(ctx, folder, entries); err != nil {
		t.Fatal(err)
	}
	chain, err := ResolveChain(ctx, folder, "episode", repo, stubMetadataResolver{})
	if err != nil {
		t.Fatal(err)
	}
	versions, err := readPluginVersions(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	listing := defaultOrderListing{
		pluginVersions: versions,
		fallbackChain:  episodePluginKeys(chain),
		listed:         []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1}},
		loadedSeasons:  []int32{1},
	}
	t.Run("concurrent edits", func(t *testing.T) {
		checkFallbackLocks(t, pool, fx.series, art, listing)
	})
	t.Run("replacement", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "UPDATE plugin_installations SET version = '2' WHERE id = $1", art); err != nil {
			t.Fatal(err)
		}
		if ok, err := fallbackChainCurrent(ctx, tx, fx.series, listing); err != nil || ok {
			t.Fatalf("accepted replaced plugin = %v, %v", ok, err)
		}
	})
	t.Run("no library", func(t *testing.T) {
		insertTestCapability(t, pool, art, "artwork", "{}")
		insertTestCapability(t, pool, tvdb, "tvdb", "{}")
		all, err := ResolveChain(ctx, 0, "episode", repo, stubMetadataResolver{})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "DELETE FROM media_item_libraries WHERE content_id = $1", fx.series); err != nil {
			t.Fatal(err)
		}
		if ok, err := fallbackChainCurrent(ctx, tx, fx.series, defaultOrderListing{fallbackChain: episodePluginKeys(all), pluginVersions: versions}); err != nil || !ok {
			t.Fatalf("library-less chain = %v, %v", ok, err)
		}
	})
	// Move TMDB ahead of TVDB after selection, then restore the original chain.
	for _, wantHidden := range []bool{false, true} {
		entries[1], entries[2] = entries[2], entries[1]
		entries[1].Priority, entries[2].Priority = 2, 3
		if err := repo.SetChain(ctx, folder, entries); err != nil {
			t.Fatal(err)
		}
		if err := f.service.reconcileDefaultOrderListing(ctx, fx.series, listing, true); err != nil {
			t.Fatal(err)
		}
		var hidden bool
		if err := pool.QueryRow(ctx, "SELECT unlisted FROM episodes WHERE content_id = $1", fx.epS1E2Ghost).Scan(&hidden); err != nil {
			t.Fatal(err)
		}
		if hidden != wantHidden {
			t.Fatalf("unlisted = %v, want %v with %s second", hidden, wantHidden, entries[1].CapabilityID)
		}
	}
}

// Identify can merge two series after the source library selected a
// fallback. That listing has no authority over the survivor's other rows.
func TestDefaultOrderFallbackDoesNotFollowMergeDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	f := newIdentifyLockFixture(pool)
	target, tvdb := seedDefaultOrderFallback(t, pool, f)
	source, wrongID, _ := insertRenumberTestSeries(t, pool, 610_000_000, "Duplicate")
	if err := f.providerIDs.ReplaceByContentID(ctx, source, map[string]string{"tvdb": wrongID}); err != nil {
		t.Fatal(err)
	}
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, "INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)", source, folder); err != nil {
		t.Fatal(err)
	}
	art := &languageTextProvider{slug: "artwork", types: []string{"series"}}
	ids := map[string]string{"tvdb": target.tvdbID}
	result, err := f.service.ProcessWithProviders(ctx, ProcessRequest{ContentID: source, ProviderIDs: ids, Language: "en", Mode: ModeIdentify}, []Provider{art, tvdb})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.ContentID != target.series {
		t.Fatalf("identify result = %#v, want %s", result, target.series)
	}
	var hidden bool
	if err := pool.QueryRow(ctx, "SELECT unlisted FROM episodes WHERE content_id = $1", target.epS1E2Ghost).Scan(&hidden); err != nil {
		t.Fatal(err)
	}
	if hidden {
		t.Error("source fallback hid the survivor's episode")
	}
}

// Only a confirmed empty result can hand the listing to TVDB. A lock on
// the stale episode then forces the listing update to fail after child writes.
func TestDefaultOrderFallbackRequiresCompleteRefreshDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(shortLockTimeoutPool(t))
	ctx := t.Context()
	art := &languageTextProvider{slug: "artwork", types: []string{"series"}}
	for _, tc := range []struct {
		name     string
		provider Provider
	}{
		{"missing plugin ID", &PluginProvider{capabilityID: "artwork"}},
		{"episode 404", episodeFailingProvider{art, errors.New("artwork: HTTP 404: not found")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx, tvdb := seedDefaultOrderFallback(t, pool, f)
			refreshWithChildProvider(t, f, fx.series, "en", tc.provider, tvdb)
			var hidden bool
			if err := pool.QueryRow(ctx, "SELECT unlisted FROM episodes WHERE content_id = $1", fx.epS1E2Ghost).Scan(&hidden); err != nil {
				t.Fatal(err)
			}
			if hidden {
				t.Error("unknown plugin response changed the listing")
			}
		})
	}
	fx, tvdb := seedDefaultOrderFallback(t, pool, f)
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(ctx, "SELECT 1 FROM episodes WHERE content_id = $1 FOR UPDATE", fx.epS1E2Ghost); err != nil {
		t.Fatal(err)
	}
	_, err = f.service.ProcessWithProviders(ctx, ProcessRequest{ContentID: fx.series, Language: "en", Mode: ModeScheduledRefresh}, []Provider{art, tvdb})
	if err == nil || !strings.Contains(err.Error(), "default-order") {
		t.Errorf("refresh error = %v, want the failed default-order listing", err)
	}
}

// A default-order series whose providers number it differently (TMDB keeps
// one long season, TVDB splits it) stores every provider's episodes, as
// before, but lists only the numbering of the provider that numbers it
// (TVDB): a fileless row only TMDB numbers is unlisted, so the calendar skips
// it, while a row with a file stays listed. A scoped season refresh marks
// its season the same way, a season the provider says nothing about keeps
// its marks, and a scan relists a parked slot a file is named for.
func TestDefaultOrderRefreshUnlistsStaleSecondaryEpisodesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)

	tvdb := &languageTextProvider{
		slug:  "tvdb",
		types: []string{"series"},
		items: map[string]*MetadataResult{
			"en": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}},
			"fr": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}},
		},
		seasons: map[string][]SeasonResult{
			"en": {{SeasonNumber: 1, Title: "Season 1"}, {SeasonNumber: 2, Title: "Season 2"}},
			"fr": {{SeasonNumber: 1, Title: "Saison 1"}, {SeasonNumber: 2, Title: "Saison 2"}},
		},
		episodes: map[string][]EpisodeResult{
			"en": {
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", AirDate: "2024-10-03", ProviderIDs: map[string]string{"tvdb": "t1" + fx.tvdbID}},
				{SeasonNumber: 2, EpisodeNumber: 1, Title: "TBA", AirDate: "2099-12-07", ProviderIDs: map[string]string{"tvdb": "t21" + fx.tvdbID}},
			},
			"fr": {{SeasonNumber: 1, EpisodeNumber: 8, Title: "Episode 8 FR", ProviderIDs: map[string]string{"tvdb": "t8" + fx.tvdbID}}},
		},
	}
	tmdb := &languageTextProvider{
		slug:    "tmdb",
		types:   []string{"series"},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}, "fr": {{SeasonNumber: 1, Title: "Saison 1"}}},
		episodes: map[string][]EpisodeResult{
			"en": {
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", Overview: "TMDB overview", ProviderIDs: map[string]string{"tmdb": "m1" + fx.tvdbID}},
				{SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode 2", AirDate: "2099-12-07", ProviderIDs: map[string]string{"tmdb": "m2" + fx.tvdbID}},
				{SeasonNumber: 1, EpisodeNumber: 3, Title: "Episode 3", ProviderIDs: map[string]string{"tmdb": "m3" + fx.tvdbID}},
				{SeasonNumber: 1, EpisodeNumber: 4, Title: "Episode 4", AirDate: "2099-12-14", ProviderIDs: map[string]string{"tmdb": "m4" + fx.tvdbID}},
			},
			"fr": {
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1 FR", ProviderIDs: map[string]string{"tmdb": "m1" + fx.tvdbID}},
				{SeasonNumber: 1, EpisodeNumber: 4, Title: "Episode 4 FR", AirDate: "2099-12-14", ProviderIDs: map[string]string{"tmdb": "m4" + fx.tvdbID}},
				// A slot only the French list has.
				{SeasonNumber: 1, EpisodeNumber: 6, Title: "Episode 6 FR", AirDate: "2099-12-28", ProviderIDs: map[string]string{"tmdb": "m6" + fx.tvdbID}},
			},
		},
	}

	// An artwork plugin implements the episode RPCs but supplies no numbering.
	art := &languageTextProvider{slug: "artwork", types: []string{"series"}}
	refreshSeriesWith(t, f, fx.series, art, tvdb, tmdb)
	if _, err := f.service.ProcessWithProviders(ctx, ProcessRequest{
		ContentID: fx.series, Language: "fr", Mode: ModeScheduledRefresh,
	}, []Provider{art, tvdb, tmdb}); err != nil {
		t.Fatalf("fr localization refresh: %v", err)
	}

	checkUnlisted := func(season, episode int, want bool, label string) {
		t.Helper()
		var unlisted bool
		if err := pool.QueryRow(ctx, `SELECT unlisted FROM episodes WHERE series_id = $1 AND season_number = $2 AND episode_number = $3`,
			fx.series, season, episode).Scan(&unlisted); err != nil {
			t.Fatalf("read %s unlisted: %v", label, err)
		}
		if unlisted != want {
			t.Errorf("%s unlisted = %v, want %v", label, unlisted, want)
		}
	}
	checkUnlisted(1, 1, false, "TVDB S1E1")
	checkUnlisted(2, 1, false, "TVDB S2E1")
	checkUnlisted(1, 2, true, "fileless TMDB S1E2")
	checkUnlisted(1, 4, true, "fileless TMDB S1E4, stored by the merge")
	checkUnlisted(1, 3, false, "TMDB S1E3 with a file")
	checkUnlisted(1, 6, true, "TMDB S1E6 a French pass created")
	checkUnlisted(1, 8, true, "TVDB S1E8 only returned during localization")
	var stamped int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episodes WHERE series_id = $1 AND provider_numbering IS NOT NULL`, fx.series).
		Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != 0 {
		t.Errorf("%d rows record a provider numbering, want none", stamped)
	}

	checkSeasonRefreshListing(t, pool, f, fx, tvdb, tmdb, checkUnlisted)

	if err := f.service.reconcileDefaultOrderListing(ctx, fx.series, defaultOrderListing{
		listed: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1}}, loadedSeasons: []int32{1},
	}, true); err != nil {
		t.Fatalf("reconcile without seasons: %v", err)
	}
	checkUnlisted(2, 1, false, "TVDB S2E1 when the provider said nothing about season 2")

	if err := f.service.relistDefaultOrderEpisodeSlot(ctx, fx.series, fx.epS1E2Ghost, 0); err != nil {
		t.Fatalf("relistDefaultOrderEpisodeSlot: %v", err)
	}
	checkUnlisted(1, 2, false, "relisted S1E2")
}

// checkSeasonRefreshListing runs season refreshes of fx's season 1: one in
// English that stores a new TMDB slot unlisted, then one in English and
// French whose French list has a slot the English one lacks.
func checkSeasonRefreshListing(t *testing.T, pool *pgxpool.Pool, f *identifyLockFixture, fx defaultOrderAnimeFixture,
	tvdb, tmdb *languageTextProvider, checkUnlisted func(season, episode int, want bool, label string)) {
	t.Helper()
	ctx := t.Context()
	// TMDB announces another episode; a refresh of season 1 alone stores it
	// and leaves it off the calendar.
	tmdb.episodes["en"] = append(tmdb.episodes["en"], EpisodeResult{SeasonNumber: 1, EpisodeNumber: 5, Title: "Episode 5", AirDate: "2099-12-21",
		ProviderIDs: map[string]string{"tmdb": "m5" + fx.tvdbID}})
	cacheSeriesChains(t, pool, f, fx.series, tvdb, tmdb)
	s1ID, _ := contentid.ForSeason(fx.series, 1)
	if err := f.service.RefreshScheduledTarget(ctx, RefreshTargetSeason, s1ID); err != nil {
		t.Fatalf("season 1 refresh: %v", err)
	}
	checkUnlisted(1, 5, true, "TMDB S1E5 from a season refresh")
	checkUnlisted(1, 1, false, "TVDB S1E1 after a season refresh")

	// With a French library too, a season refresh also writes French, whose
	// list has a slot the English one lacks.
	if _, err := pool.Exec(ctx, `UPDATE media_folders SET metadata_language = 'fr'
		WHERE id IN (SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1)`, fx.series); err != nil {
		t.Fatal(err)
	}
	tmdb.episodes["fr"] = append(tmdb.episodes["fr"], EpisodeResult{SeasonNumber: 1, EpisodeNumber: 7, Title: "Episode 7 FR", AirDate: "2099-12-30",
		ProviderIDs: map[string]string{"tmdb": "m7" + fx.tvdbID}})
	if err := f.service.RefreshScheduledTarget(ctx, RefreshTargetSeason, s1ID); err != nil {
		t.Fatalf("season 1 refresh in two languages: %v", err)
	}
	checkUnlisted(1, 7, true, "TMDB S1E7 a French season refresh created")
}

// A library whose Seasons chain lacks the series' numbering provider fetches
// that provider's episodes only for the seasons other providers list, so the
// refresh can't tell which of another numbering's rows it covers: it unlists
// nothing, and TMDB's S1E2 stays listed rather than vanish with TVDB's season
// 2 never fetched. The rows TVDB lists are still listed again.
func TestDefaultOrderListingNeedsTheProvidersSeasonsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	tvdb := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items: map[string]*MetadataResult{
			"en": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}},
			"fr": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}},
		},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: map[string]string{"tvdb": "t1" + fx.tvdbID}},
			{SeasonNumber: 2, EpisodeNumber: 1, Title: "TBA", AirDate: "2099-12-07", ProviderIDs: map[string]string{"tvdb": "t21" + fx.tvdbID}},
		}},
	}
	tmdb := &languageTextProvider{slug: "tmdb", types: []string{"series"},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}, "fr": {{SeasonNumber: 1, Title: "Saison 1"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: map[string]string{"tmdb": "m1" + fx.tvdbID}},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode 2", AirDate: "2099-12-07", ProviderIDs: map[string]string{"tmdb": "m2" + fx.tvdbID}},
		}},
	}
	// An earlier refresh had hidden TVDB's S1E1.
	if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = true WHERE content_id = $1`, fx.epS1E1); err != nil {
		t.Fatal(err)
	}
	req, err := f.service.prepareProcessRequest(ctx, ProcessRequest{ContentID: fx.series, Language: "en", Mode: ModeScheduledRefresh})
	if err != nil {
		t.Fatal(err)
	}
	chains := func(kind string) ([]Provider, error) {
		if kind == "season" {
			return []Provider{tmdb}, nil
		}
		return []Provider{tvdb, tmdb}, nil
	}
	if _, err := f.service.processInternal(ctx, req, chains); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	// A French pass, where only TMDB answers, creates a slot it alone has.
	tmdb.episodes["fr"] = []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 9, Title: "Episode 9 FR", AirDate: "2099-12-28",
		ProviderIDs: map[string]string{"tmdb": "m9" + fx.tvdbID}}}
	req.Language = "fr"
	if _, err := f.service.processInternal(ctx, req, chains); err != nil {
		t.Fatalf("fr refresh: %v", err)
	}
	for _, row := range []struct {
		episode int
		label   string
	}{
		{2, "TMDB S1E2, which TVDB may cover in a season not fetched"},
		{1, "TVDB S1E1, which TVDB lists"},
		{9, "TMDB S1E9 from the French pass"},
	} {
		var unlisted bool
		if err := pool.QueryRow(ctx, `SELECT unlisted FROM episodes WHERE series_id = $1 AND season_number = 1 AND episode_number = $2`,
			fx.series, row.episode).Scan(&unlisted); err != nil {
			t.Fatalf("read %s: %v", row.label, err)
		}
		if unlisted {
			t.Errorf("%s is unlisted, want it listed while TVDB's seasons are unknown", row.label)
		}
	}
}

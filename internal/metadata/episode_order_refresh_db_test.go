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

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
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

// A renumber that fails (here a row lock it cannot take in time) leaves the
// episodes as stored and fails the refresh, so the job reports it instead of
// succeeding with the old order still shown.
func TestRefreshReportsAFailedRenumberDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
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

// sidecarProvider is a languageTextProvider of the local tier, as the NFO
// provider is.
type sidecarProvider struct{ *languageTextProvider }

func (sidecarProvider) IdentityHints(context.Context, SearchQuery) map[string]string { return nil }

// A library that switched from TVDB to a plugin keeps by-date files on TVDB's
// episodes. A refresh moves each to the plugin's episode with its date and
// title, with its watch progress, although the file's NFO is read at the
// numbers it is linked at. Nothing moves a file back, so it leaves any file it
// can't place for certain, and every file unless TVDB is switched off: an
// uninstalled TVDB has no entry in the chain.
func TestRefreshMovesDatedFilesOffASwitchedOffProviderDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	series, tvdbID, nonce := insertRenumberTestSeries(t, pool, 730_000_000, "Channel")
	if err := f.providerIDs.ReplaceByContentID(ctx, series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	installation := insertTestInstallation(t, pool, "plugin", true)
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}
	setChain := func(tvdb ...ChainEntry) {
		t.Helper()
		if err := NewChainRepository(pool).SetChain(ctx, folder, append([]ChainEntry{
			{PluginInstallationID: installation, CapabilityID: "videos", ContentLevel: "episode", Priority: 1, Enabled: true},
		}, tvdb...)); err != nil {
			t.Fatal(err)
		}
	}

	// TVDB numbered the uploads by year.
	seasonID, _ := contentid.ForSeason(series, 2020)
	if err := f.seasons.Upsert(ctx, &models.Season{ContentID: seasonID, SeriesID: series, SeasonNumber: 2020, Title: "2020",
		DefaultMetadataLanguage: "en", MetadataSource: "provider"}); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{} // file name -> TVDB episode
	stored := func(number int, airDate, name string) string {
		t.Helper()
		id, _ := contentid.ForEpisode(series, 2020, number)
		aired, err := time.Parse(time.DateOnly, airDate)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.episodes.Upsert(ctx, &models.Episode{ContentID: id, SeriesID: series, SeasonID: seasonID, SeasonNumber: 2020,
			EpisodeNumber: number, TvdbID: fmt.Sprintf("%d%s", number, tvdbID), Title: "TVDB", AirDate: &aired,
			DefaultMetadataLanguage: "en", MetadataSource: "provider"}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, id, folder); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
			VALUES ($1, $2, 1, $3, $4, 2020, $5)`, folder, fmt.Sprintf("/tv/Channel-%d/%s", nonce, name), series, id, number); err != nil {
			t.Fatal(err)
		}
		files[name] = id
		return id
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id = $1`, series)
	})
	const clear = "2020-01-02 - First upload.mkv"
	first := stored(1, "2020-01-02", clear)
	stored(2, "2020-01-02", "2020-01-02 - Not on the plugin.mkv")
	stored(3, "2020-01-03", "2020-01-03.mkv") // titled "TVDB" there
	stored(4, "2020-01-04", "2020-01-04 - Listed a day later.mkv")
	// Two episodes that pick one would merge.
	stored(5, "2020-01-06", "2020-01-06 - Twice.mkv")
	stored(6, "2020-01-06", "2020-01-06 - Twice [aB3dE_fGh1j].mkv")
	// The missing file's plays belong to the old episode too.
	unmounted := stored(7, "2020-01-07", "2020-01-07 - Half there.mkv")
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number, missing_since)
		VALUES ($1, $2, 1, $3, $4, 2020, 7, now())`, folder, fmt.Sprintf("/tv/Channel-%d/Channel - S2020E07.mkv", nonce), series, unmounted); err != nil {
		t.Fatal(err)
	}
	stored(8, "2020-01-08", "2020-01-08 - Talk [Part 2].mkv")
	// The plugin's episode already holds another video of that day.
	stored(9, "2020-01-09", "2020-01-09 - Evening.mkv")
	// The plugin's episode was another TVDB video's.
	stored(10, "2020-01-10", "2020-01-10 - Renumbered.mkv")
	stored(11, "2020-01-11", "2020-01-11 - Story [Part2-Final].mkv")
	dated := stored(12, "2020-01-12", "2020-01-12 [aB3dE_fGh1k].mkv")
	if _, err := pool.Exec(ctx, `
		INSERT INTO episode_localizations (episode_content_id, language, title, overview, overview_source)
		VALUES ($1, 'fr', '', 'Written by an admin', 'manual')`, first); err != nil {
		t.Fatal(err)
	}
	userID := insertRenumberTestProgress(t, pool, "channel", nonce, first, 300, 1440)
	since := insertRenumberTestAvailability(t, pool, folder, series, first, 2020, 1)
	datedSince := insertRenumberTestAvailability(t, pool, folder, series, dated, 2020, 12)

	videos := &languageTextProvider{slug: "videos", types: []string{"series"},
		items:   map[string]*MetadataResult{"en": {Title: "Channel", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "First upload", AirDate: "2020-01-02"},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Third upload", AirDate: "2020-01-03"},
			{SeasonNumber: 1, EpisodeNumber: 3, Title: "Another upload", AirDate: "2020-01-04"},
			{SeasonNumber: 1, EpisodeNumber: 4, Title: "Listed a day later", AirDate: "2020-01-05"},
			{SeasonNumber: 1, EpisodeNumber: 5, Title: "Twice", AirDate: "2020-01-06"},
			{SeasonNumber: 1, EpisodeNumber: 6, Title: "Half there", AirDate: "2020-01-07"},
			{SeasonNumber: 1, EpisodeNumber: 7, Title: "Talk [Part 1]", AirDate: "2020-01-08"},
			{SeasonNumber: 1, EpisodeNumber: 8, Title: "Evening", AirDate: "2020-01-09"},
			{SeasonNumber: 1, EpisodeNumber: 9, Title: "Renumbered", AirDate: "2020-01-10"},
			{SeasonNumber: 1, EpisodeNumber: 10, Title: "Story", AirDate: "2020-01-11"},
			{SeasonNumber: 1, EpisodeNumber: 11, Title: "TVDB", AirDate: "2020-01-12"},
		}},
	}
	nfo := sidecarProvider{&languageTextProvider{slug: "nfo", types: []string{"series"},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 2020, EpisodeNumber: 1, Title: "First upload", AirDate: "2020-01-02"}}},
	}}
	check := func(label string, want map[string]string) {
		t.Helper()
		for name, episode := range want {
			var got string
			if err := pool.QueryRow(ctx, `SELECT episode_id FROM media_files WHERE content_id = $1 AND file_path LIKE '%/' || $2`,
				series, name).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != episode {
				t.Errorf("%s: %s is on %s, want %s", label, name, got, episode)
			}
		}
	}

	tvdb := ChainEntry{PluginInstallationID: installation, CapabilityID: "tvdb", ContentLevel: "episode", Priority: 2, Enabled: true}
	setChain(tvdb)
	refreshSeriesWith(t, f, series, nfo, videos)
	check("TVDB on", files)
	evening, err := f.episodes.GetBySeriesAndNumber(ctx, series, 1, 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		VALUES ($1, $2, 1, $3, $4, 1, 8)`, folder, fmt.Sprintf("/tv/Channel-%d/2020-01-09 - Morning.mkv", nonce), series, evening.ContentID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET tvdb_id = $2 WHERE series_id = $1 AND season_number = 1 AND episode_number = 9`,
		series, "99"+tvdbID); err != nil {
		t.Fatal(err)
	}
	// The plugin's episode had a file of its own for a while, later.
	if _, err := pool.Exec(ctx, `
		INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at)
		SELECT $1, content_id, series_id, 1, 11, 1000011, $3::timestamptz + interval '1 day'
		FROM episodes WHERE series_id = $2 AND season_number = 1 AND episode_number = 11`, folder, series, datedSince); err != nil {
		t.Fatal(err)
	}
	setChain()
	refreshSeriesWith(t, f, series, nfo, videos)
	check("TVDB uninstalled", files)

	tvdb.Enabled = false
	setChain(tvdb)
	refreshSeriesWith(t, f, series, nfo, videos)
	upload, err := f.episodes.GetBySeriesAndNumber(ctx, series, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	files[clear] = upload.ContentID
	// Without a title in its name, a file goes by its old episode's.
	untitled, err := f.episodes.GetBySeriesAndNumber(ctx, series, 1, 11)
	if err != nil {
		t.Fatal(err)
	}
	files["2020-01-12 [aB3dE_fGh1k].mkv"] = untitled.ContentID
	check("TVDB off", files)
	var position int
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = $2`,
		userID, upload.ContentID).Scan(&position); err != nil || position != 300 {
		t.Errorf("progress on the plugin's episode = %d (%v), want 300", position, err)
	}
	if upload.TvdbID != "1"+tvdbID {
		t.Errorf("the plugin's episode has TVDB ID %q, so a synced play would miss it", upload.TvdbID)
	}
	var overview string
	if err := pool.QueryRow(ctx, `SELECT overview FROM episode_localizations WHERE episode_content_id = $1 AND language = 'fr'`,
		upload.ContentID).Scan(&overview); err != nil || overview != "Written by an admin" {
		t.Errorf("French description = %q (%v), want the admin's", overview, err)
	}
	var available time.Time
	if err := pool.QueryRow(ctx, `SELECT available_at FROM episode_availability WHERE episode_id = $1 AND episode_key = 1000001`,
		upload.ContentID).Scan(&available); err != nil || !available.Equal(since) {
		t.Errorf("available since %v (%v), want %v: the file is announced as new", available, err, since)
	}
	if err := pool.QueryRow(ctx, `SELECT available_at FROM episode_availability WHERE episode_id = $1 AND episode_key = 1000011`,
		untitled.ContentID).Scan(&available); err != nil || !available.Equal(datedSince) {
		t.Errorf("the file that joined an episode with an availability of its own is available since %v (%v), want the earlier %v", available, err, datedSince)
	}
	var unlisted, inLibrary, takenOver bool
	if err := pool.QueryRow(ctx, `
		SELECT unlisted, EXISTS (SELECT 1 FROM episode_libraries WHERE episode_id = $1),
		       EXISTS (SELECT 1 FROM episode_libraries WHERE episode_id = $2)
		FROM episodes WHERE content_id = $1`, first, upload.ContentID).Scan(&unlisted, &inLibrary, &takenOver); err != nil {
		t.Fatal(err)
	}
	if !unlisted || inLibrary || !takenOver {
		t.Errorf("TVDB's episode unlisted = %t, in the library = %t, the plugin's in the library = %t; want true, false, true",
			unlisted, inLibrary, takenOver)
	}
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
	if err := f.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetSeason, s1ID, 0, ""); err != nil {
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
	if err := f.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetSeason, s1ID, 0, ""); err != nil {
		t.Fatalf("season 1 refresh in two languages: %v", err)
	}
	checkUnlisted(1, 7, true, "TMDB S1E7 a French season refresh created")
}

// A scheduled refresh of the whole series must move a fileless episode on the
// calendar when its provider reschedules it. A fallback provider may number
// the series differently, so its date during an outage cannot move the episode.
func TestScheduledSeriesRefreshUpdatesEpisodeAirDatesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	episodes := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 4, Title: "Return", AirDate: "2099-01-05", ProviderIDs: map[string]string{"tvdb": "t4" + fx.tvdbID}},
		{SeasonNumber: 1, EpisodeNumber: 5, Title: "Reunion", AirDate: "2099-01-19", ProviderIDs: map[string]string{"tvdb": "t5" + fx.tvdbID}},
		{SeasonNumber: 1, EpisodeNumber: 6, Title: "Finale", AirDate: "2099-01-26", ProviderIDs: map[string]string{"tvdb": "t6" + fx.tvdbID}},
	}
	tvdb := &languageTextProvider{
		slug: "tvdb", types: []string{"series"},
		items:    map[string]*MetadataResult{"en": {Title: "Blue Box", ProviderIDs: map[string]string{"tvdb": fx.tvdbID}}},
		seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": episodes},
	}
	tmdb := &languageTextProvider{
		slug: "tmdb", types: []string{"series"}, seasons: tvdb.seasons,
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 4, Title: "Return", AirDate: "2099-01-08", ProviderIDs: map[string]string{"tmdb": "m4" + fx.tvdbID}},
		}},
	}
	refreshSeriesWith(t, f, fx.series, tvdb, tmdb)
	finale, err := f.episodes.GetBySeriesAndNumber(ctx, fx.series, 1, 6)
	if err != nil {
		t.Fatal(err)
	}
	locks := []int{int(FieldReleaseDates)}
	if err := f.episodes.UpdateMetadata(ctx, finale.ContentID, &catalog.MetadataUpdate{LockedFields: &locks}); err != nil {
		t.Fatal(err)
	}
	checkUpcoming := func(wantDate string) {
		t.Helper()
		since := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
		upcoming, _, err := f.episodes.ListUpcoming(ctx, since, fx.series, "", 0, 10, 0, catalog.AccessFilter{}, false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ep := range upcoming {
			got = append(got, fmt.Sprintf("E%d %s", ep.EpisodeNumber, ep.AirDate.Format(time.DateOnly)))
		}
		want := []string{"E4 " + wantDate, "E5 2099-01-19", "E6 2099-01-26"}
		if !slices.Equal(got, want) {
			t.Errorf("upcoming episodes = %v, want %v", got, want)
		}
	}
	checkUpcoming("2099-01-05")

	down := episodeFailingProvider{languageTextProvider: tvdb, err: errors.New("tvdb: HTTP 503: unavailable")}
	refreshSeriesWith(t, f, fx.series, down, tmdb)
	checkUpcoming("2099-01-05")

	episodes[0].AirDate = "2099-01-12"
	episodes[1].AirDate = ""           // No new date for E5.
	episodes[2].AirDate = "2099-02-02" // E6 is locked.
	refreshSeriesWith(t, f, fx.series, tvdb, tmdb)
	checkUpcoming("2099-01-12")

	series, err := f.items.GetByID(ctx, fx.series)
	if err != nil {
		t.Fatal(err)
	}
	episodes[0].AirDate, episodes[1].AirDate = "2099/13/45", "0000-01-01"
	if _, _, err := f.service.persistSeasonAndEpisodeRows(ctx, series, map[string]string{"tvdb": fx.tvdbID}, "en", "en",
		tvdb.seasons["en"], episodes, MergeReplaceUnlocked); err != nil {
		t.Fatal(err)
	}
	checkUpcoming("2099-01-12")

	t.Run("same_provider_slug_in_two_libraries", func(t *testing.T) {
		// Both libraries carry the series. Neither has a file for E4, so
		// only the numbering installation can decide whether its date moves.
		plugin := func(id int, date string) *PluginProvider {
			p := newTestPluginProvider(t, "tvdb", &fakePluginMetadataClient{
				response: &pluginv1.GetMetadataResponse{Item: &pluginv1.MetadataItem{
					ProviderId: fx.tvdbID, ItemType: "series", Title: "Blue Box",
				}},
				seasonsResp: &pluginv1.GetSeasonsResponse{Seasons: []*pluginv1.SeasonRecord{{SeasonNumber: 1}}},
				episodesResp: &pluginv1.GetEpisodesResponse{Episodes: []*pluginv1.EpisodeRecord{
					{ProviderId: "t4" + fx.tvdbID, SeasonNumber: 1, EpisodeNumber: 4, Title: "Return", AirDate: date},
				}},
			})
			p.installationID = id
			return p
		}
		down := func(id int) *PluginProvider {
			p := newTestPluginProvider(t, "tvdb", &fakePluginMetadataClient{getEpisodesErr: errors.New("episodes unavailable")})
			p.installationID = id
			return p
		}
		primaryID := insertTestInstallation(t, pool, "plugin", true)
		secondaryID := insertTestInstallation(t, pool, "plugin", true)
		insertTestCapability(t, pool, primaryID, "tvdb", `{}`)
		insertTestCapability(t, pool, secondaryID, "tvdb", `{}`)
		first, second := plugin(primaryID, ""), plugin(secondaryID, "2099-02-09")
		var folder int
		if err := pool.QueryRow(ctx, `SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1`, fx.series).Scan(&folder); err != nil {
			t.Fatal(err)
		}
		f.service.chainRepo = NewChainRepository(pool)
		setChain := func(folderID, installationID int) {
			t.Helper()
			if err := f.service.chainRepo.SetChain(ctx, folderID, []ChainEntry{{
				PluginInstallationID: installationID, CapabilityID: "tvdb", ContentLevel: "episode", Enabled: true,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		setChain(folder, primaryID)
		cacheSeriesChains(t, pool, f, fx.series, first)
		other := insertTestFolder(t, pool, "series")
		setChain(other, secondaryID)
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, fx.series, other); err != nil {
			t.Fatal(err)
		}
		f.service.chainCache[strconv.Itoa(other)+":episode"] = chainCacheEntry{providers: []Provider{second}, expiresAt: time.Now().Add(time.Hour)}
		checkDate := func(want string) {
			t.Helper()
			ep, err := f.episodes.GetBySeriesAndNumber(ctx, fx.series, 1, 4)
			if err != nil {
				t.Fatal(err)
			}
			if ep.AirDate == nil || ep.AirDate.Format(time.DateOnly) != want {
				t.Errorf("E4 date = %v, want %s", ep.AirDate, want)
			}
		}
		refreshOther := func() {
			t.Helper()
			if _, err := f.service.ProcessWithProviders(ctx, ProcessRequest{
				ContentID: fx.series, FolderID: strconv.Itoa(other), Language: "en", Mode: ModeScheduledRefresh,
			}, []Provider{second}); err != nil {
				t.Fatal(err)
			}
		}
		refreshOther()
		checkDate("2099-01-12")
		// The same rule applies when both installations answer in one pass.
		refreshSeriesWith(t, f, fx.series, first, second)
		checkDate("2099-01-12")
		refreshSeriesWith(t, f, fx.series, down(primaryID), second)
		checkDate("2099-01-12")
		refreshSeriesWith(t, f, fx.series, plugin(primaryID, "2099-02-16"), down(secondaryID))
		checkDate("2099-02-16")

		// Change the chain after the provider response has been merged.
		f.service.episodeRepo = changeChainBeforeWrite{f.episodes, func() { setChain(folder, secondaryID) }}
		refreshSeriesWith(t, f, fx.series, plugin(primaryID, "2099-02-23"), second)
		checkDate("2099-02-16")
		f.service.episodeRepo = f.episodes
		setChain(folder, primaryID)

		// A library edit or split holds these rows. Waiting for them here
		// blocks scans and deadlocks with a split, which holds the series.
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(ctx) }()
		if _, err := holder.Exec(ctx, `SELECT 1 FROM media_folders f JOIN media_item_libraries l ON l.media_folder_id = f.id
			WHERE l.content_id = $1 FOR NO KEY UPDATE OF f, l`, fx.series); err != nil {
			t.Fatal(err)
		}
		editCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := f.service.ProcessWithProviders(editCtx, ProcessRequest{
			ContentID: fx.series, Language: "en", Mode: ModeScheduledRefresh,
		}, []Provider{plugin(primaryID, "2099-02-23"), second}); err != nil {
			t.Errorf("refresh during a library edit: %v", err)
		}
		checkDate("2099-02-23")
		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		// A saved order selects the provider by slug. Only the series'
		// chosen installation of it can reschedule a fileless episode.
		if _, err := pool.Exec(ctx, `INSERT INTO series_episode_orders (series_id, provider, order_id, layout)
			VALUES ($1, 'tvdb', 'dvd', 'seasons')`, fx.series); err != nil {
			t.Fatal(err)
		}
		refreshSeriesWith(t, f, fx.series, plugin(primaryID, "2099-03-02"), second)
		checkDate("2099-03-02")
		refreshOther()
		checkDate("2099-03-02")
		refreshSeriesWith(t, f, fx.series, first, second)
		checkDate("2099-03-02")
	})
}

type changeChainBeforeWrite struct {
	metadataEpisodeRepo
	change func()
}

func (r changeChainBeforeWrite) BulkUpsert(ctx context.Context, seriesID string, episodes []*models.Episode) error {
	r.change()
	return r.metadataEpisodeRepo.BulkUpsert(ctx, seriesID, episodes)
}

type singleEpisodeFallbackRepo struct{ metadataEpisodeRepo }

func (singleEpisodeFallbackRepo) BulkUpsert(context.Context, string, []*models.Episode) error {
	return errors.New("exercise single-row fallback")
}

func TestScopedRefreshKeepsRestoredLibraryDateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	for _, single := range []bool{false, true} {
		t.Run(fmt.Sprintf("single=%t", single), func(t *testing.T) {
			f := newIdentifyLockFixture(pool)
			fx := seedDefaultOrderAnimeSeries(t, pool, f)
			ctx := t.Context()
			series, err := f.items.GetByID(ctx, fx.series)
			if err != nil {
				t.Fatal(err)
			}
			var folder int
			if err := pool.QueryRow(ctx, `SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1`, fx.series).Scan(&folder); err != nil {
				t.Fatal(err)
			}
			other := insertTestFolder(t, pool, "series")
			if _, err := pool.Exec(ctx, `UPDATE episodes SET air_date = '2099-01-05' WHERE series_id = $1`, fx.series); err != nil {
				t.Fatal(err)
			}
			// Keep the restored membership invisible until the refresh waits
			// for the series lock held by the membership writer.
			restore, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = restore.Rollback(ctx) }()
			if _, err := restore.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, fx.epS1E3Linked, other); err != nil {
				t.Fatal(err)
			}
			if err := catalog.RefreshSeriesAirDates(ctx, restore, []string{fx.series}); err != nil {
				t.Fatal(err)
			}
			if single {
				f.service.episodeRepo = singleEpisodeFallbackRepo{f.episodes}
			}
			ctx = withEpisodeStructure(ctx, episodeStructure{dateFolderID: folder, reviseDates: true})
			// The fallback must try the shared episode first, while the restore is pending.
			episodes := []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 3, refreshAirDate: "2099-01-12", Overview: "Revised"},
				{SeasonNumber: 1, EpisodeNumber: 1, refreshAirDate: "2099-01-12"},
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := f.service.persistSeasonAndEpisodeRows(ctx, series, map[string]string{"tvdb": fx.tvdbID}, "en", "en",
					[]SeasonResult{{SeasonNumber: 1}}, episodes, MergeFillEmpty)
				done <- err
			}()
			waitForMediaItemLockWait(t, pool, done)
			if err := restore.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for number, want := range map[int]string{1: "2099-01-12", 3: "2099-01-05"} {
				ep, err := f.episodes.GetBySeriesAndNumber(ctx, fx.series, 1, number)
				if err != nil {
					t.Fatal(err)
				}
				if ep.AirDate == nil || ep.AirDate.Format(time.DateOnly) != want {
					t.Errorf("episode %d date = %v, want %s", number, ep.AirDate, want)
				}
				if number == 3 && ep.Overview != "Revised" {
					t.Errorf("shared episode overview = %q, want Revised", ep.Overview)
				}
			}
		})
	}
}

// A refresh of one episode queues one of its season when the provider that
// numbers the series lists an episode Silo has no row for, so the next ones to
// air reach the calendar before their files do. The file of an episode stored
// that way queues the season too. Another provider's numbers, an outage and a
// Reset to Provider queue nothing.
func TestEpisodeRefreshQueuesSeasonForNewEpisodesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	debts := NewRefreshDebtRepository(pool)
	f.service.refreshDebtRepo = debts
	season, err := f.seasons.GetBySeriesAndNumber(ctx, fx.series, 1)
	if err != nil {
		t.Fatal(err)
	}

	stored := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", AirDate: "2024-10-03", ProviderIDs: map[string]string{"tvdb": "t1" + fx.tvdbID}}
	tvdb := &languageTextProvider{
		slug: "tvdb", types: []string{"series"},
		seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {stored}},
	}
	tmdb := &languageTextProvider{
		slug: "tmdb", types: []string{"series"},
		seasons: tvdb.seasons,
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1"},
			{SeasonNumber: 1, EpisodeNumber: 7, Title: "TMDB numbering", AirDate: "2099-01-19"},
		}},
	}
	cacheSeriesChains(t, pool, f, fx.series, tvdb, tmdb)
	queued := func() bool {
		t.Helper()
		_, err := debts.GetTarget(ctx, RefreshTargetSeason, season.ContentID)
		if err != nil && !errors.Is(err, ErrRefreshDebtNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	refresh := func(targetType, contentID string) {
		t.Helper()
		if err := f.service.RefreshScheduledTargetForLibrary(ctx, targetType, contentID, 0, ""); err != nil {
			t.Fatalf("%s refresh: %v", targetType, err)
		}
	}

	refresh(RefreshTargetEpisode, fx.epS1E1)
	if queued() {
		t.Fatal("season queued for an episode only another provider numbers")
	}

	next := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 5, Title: "Next week", AirDate: "2099-01-05", ProviderIDs: map[string]string{"tvdb": "t5" + fx.tvdbID}}
	tvdb.episodes["en"] = append(tvdb.episodes["en"], next)
	tvdb.failIn = "en"
	refresh(RefreshTargetEpisode, fx.epS1E1)
	if queued() {
		t.Fatal("season queued while the numbering provider was down")
	}
	tvdb.failIn = ""
	if err := f.service.ResetTargetForLibrary(ctx, RefreshTargetEpisode, fx.epS1E1, 0); err != nil {
		t.Fatal(err)
	}
	if queued() {
		t.Fatal("season queued by a Reset to Provider")
	}

	refresh(RefreshTargetEpisode, fx.epS1E1)
	if !queued() {
		t.Fatal("season not queued for S1E5")
	}
	// An outage must not use up the only refresh that reads the list, not even
	// when an admin refreshes through a library in another language.
	var library int
	if err := pool.QueryRow(ctx, `UPDATE media_folders SET metadata_language = 'fr'
		WHERE id IN (SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1) RETURNING id`, fx.series).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_items SET default_metadata_language = 'en' WHERE content_id = $1`, fx.series); err != nil {
		t.Fatal(err)
	}
	tmdb.episodes["fr"], tvdb.failIn = tmdb.episodes["en"], "fr"
	if err := f.service.RefreshTargetForLibrary(ctx, RefreshTargetSeason, season.ContentID, library); err != nil || !queued() {
		t.Fatalf("manual season refresh during an outage = %v, want no error and the season still queued", err)
	}
	tvdb.failIn = "en"
	if err := f.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetSeason, season.ContentID, 0, ""); err == nil || !queued() {
		t.Fatalf("season refresh during an outage = %v, want an error and the season still queued", err)
	}
	tvdb.failIn = ""
	refresh(RefreshTargetSeason, season.ContentID)
	added, err := f.episodes.GetBySeriesAndNumber(ctx, fx.series, 1, 5)
	if err != nil {
		t.Fatalf("S1E5: %v", err)
	}
	if added.Title != next.Title || added.AirDate == nil || added.Unlisted {
		t.Errorf("S1E5 = %q, air date %v, unlisted %v; want it listed with its air date", added.Title, added.AirDate, added.Unlisted)
	}

	// Its file queues the season once more, since the provider may have listed
	// later episodes by now, but not again on every later scan.
	if _, err := pool.Exec(ctx, `
		INSERT INTO episode_libraries (episode_id, media_folder_id)
		SELECT $1, media_folder_id FROM media_item_libraries WHERE content_id = $2`, added.ContentID, fx.series); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		if err := debts.DeleteTargetDebt(ctx, RefreshTargetSeason, season.ContentID); err != nil {
			t.Fatal(err)
		}
		f.service.syncSeriesEpisodeState(ctx, fx.series)
		if queued() != want {
			t.Fatalf("season queued = %v after S1E5's file, want %v", !want, want)
		}
	}
}

// A scheduled season refresh of a series in another order refreshes the whole
// series. Its queued row must still be settled, or every run of the task
// refreshes that series again.
func TestScheduledSeasonRefreshOfReorderedSeriesSettlesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	debts := NewRefreshDebtRepository(pool)
	f.service.refreshDebtRepo = debts
	series, tvdbID, _ := insertRenumberTestSeries(t, pool, 730_000_000, "Reordered show")
	if err := f.providerIDs.ReplaceByContentID(ctx, series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	seedEpisodeRows(t, f, series, "a"+tvdbID)
	if _, err := pool.Exec(ctx, `
		INSERT INTO series_episode_orders (series_id, provider, order_id, layout) VALUES ($1, 'tvdb', 'dvd', 'seasons')`, series); err != nil {
		t.Fatal(err)
	}
	f.service.staticProviders = []Provider{&languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:   map[string]*MetadataResult{"en": {Title: "Reordered show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "A", AirDate: "2020-01-01", ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}},
		}},
	}}
	season, err := f.seasons.GetBySeriesAndNumber(ctx, series, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := debts.RequestDue(ctx, RefreshTargetSeason, season.ContentID, 300, RefreshDebtReasonEpisodeIncomplete, time.Now().UTC(), 0); err != nil {
		t.Fatal(err)
	}
	batchCtx, flush := f.service.BeginScheduledRefreshBatch(ctx)
	if err := f.service.RefreshScheduledTargetForLibrary(batchCtx, RefreshTargetSeason, season.ContentID, 0, ""); err != nil {
		t.Fatal(err)
	}
	flush(ctx)
	if debt, err := debts.GetTarget(ctx, RefreshTargetSeason, season.ContentID); !errors.Is(err, ErrRefreshDebtNotFound) {
		t.Fatalf("season debt = %+v, %v; want it settled", debt, err)
	}
}

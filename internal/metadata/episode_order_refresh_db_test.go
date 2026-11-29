package metadata

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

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

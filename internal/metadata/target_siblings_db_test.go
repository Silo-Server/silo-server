package metadata

import (
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// An episode refresh adds the season's episodes that have no row yet, in every
// language the series' libraries use, so the next ones to air reach the
// calendar. It adds only what the series' numbering provider lists, and an
// episode that provider moved to a new number never takes its ID from the
// stored row.
func TestEpisodeRefreshAddsNewSiblingsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	fx := seedDefaultOrderAnimeSeries(t, pool, f)
	if _, err := pool.Exec(ctx, `UPDATE media_folders SET metadata_language = 'fr'
		WHERE id IN (SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1)`, fx.series); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_items SET default_metadata_language = 'en' WHERE content_id = $1`, fx.series); err != nil {
		t.Fatal(err)
	}
	// Another library keeps the series' English text.
	english := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, fx.series, english); err != nil {
		t.Fatal(err)
	}
	id := func(provider, prefix string) map[string]string {
		return map[string]string{provider: prefix + fx.tvdbID}
	}
	tvdb := &languageTextProvider{
		slug: "tvdb", types: []string{"series"},
		seasons: map[string][]SeasonResult{
			"en": {{SeasonNumber: 1, Title: "Season 1"}},
			"fr": {{SeasonNumber: 1, Title: "Saison 1"}},
		},
		episodes: map[string][]EpisodeResult{
			"en": {
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: id("tvdb", "t1")},
				{SeasonNumber: 1, EpisodeNumber: 5, Title: "Next week", AirDate: "2099-01-05", ProviderIDs: id("tvdb", "t5")},
				// Stored as S2E1.
				{SeasonNumber: 1, EpisodeNumber: 6, Title: "Moved", AirDate: "2099-01-12", ProviderIDs: id("tvdb", "t21")},
			},
			// Without the air date, which the stored row keeps.
			"fr": {{SeasonNumber: 1, EpisodeNumber: 5, Title: "La semaine prochaine", ProviderIDs: id("tvdb", "t5")}},
		},
	}
	tmdb := &languageTextProvider{
		slug: "tmdb", types: []string{"series"},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: id("tmdb", "m1")},
			{SeasonNumber: 1, EpisodeNumber: 5, ProviderIDs: id("tmdb", "m5")},
			{SeasonNumber: 1, EpisodeNumber: 7, Title: "TMDB numbering", AirDate: "2099-01-19", ProviderIDs: id("tmdb", "m7")},
		}},
	}
	refresh := func() {
		t.Helper()
		cacheSeriesChains(t, pool, f, fx.series, tvdb, tmdb)
		for _, kind := range []string{"series", "season", "episode"} {
			f.service.chainCache[strconv.Itoa(english)+":"+kind] = f.service.chainCache["0:"+kind]
		}
		if err := f.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetEpisode, fx.epS1E1, 0, ""); err != nil {
			t.Fatalf("episode refresh: %v", err)
		}
	}
	numbers := func() []int {
		t.Helper()
		var got []int
		if err := pool.QueryRow(ctx, `SELECT array_agg(episode_number ORDER BY episode_number) FROM episodes
			WHERE series_id = $1 AND season_number = 1`, fx.series).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// With the numbering provider down in the series' language, neither the other
	// provider's numbers nor its French list adds a row.
	tvdb.failIn = "en"
	refresh()
	if got := numbers(); len(got) != 3 {
		t.Fatalf("season 1 episodes after an outage = %v, want [1 2 3]", got)
	}

	tvdb.failIn = ""
	// The French answer gives the target S1E5's ID, and S1E5 the one stored on S1E3.
	tmdb.episodes["fr"] = []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: id("tmdb", "m5")},
		{SeasonNumber: 1, EpisodeNumber: 5, ProviderIDs: id("tmdb", "m3")},
	}
	refresh()
	if got := numbers(); len(got) != 4 || got[3] != 5 {
		t.Fatalf("season 1 episodes = %v, want [1 2 3 5]", got)
	}
	var added models.Episode
	var dated bool
	var french string
	if err := pool.QueryRow(ctx, `
		SELECT e.title, e.unlisted, e.air_date IS NOT NULL, COALESCE(l.title, '')
		FROM episodes e LEFT JOIN episode_localizations l ON l.episode_content_id = e.content_id AND l.language = 'fr'
		WHERE e.series_id = $1 AND e.season_number = 1 AND e.episode_number = 5`, fx.series).
		Scan(&added.Title, &added.Unlisted, &dated, &french); err != nil {
		t.Fatal(err)
	}
	if added.Title != "Next week" || added.Unlisted || !dated || french != "La semaine prochaine" {
		t.Errorf("S1E5 = %q (unlisted %v, dated %v, French %q), want the listed episode in both languages", added.Title, added.Unlisted, dated, french)
	}
	var tvdbKept, tmdbKept string
	if err := pool.QueryRow(ctx, `SELECT a.tvdb_id, b.tmdb_id FROM episodes a, episodes b WHERE a.content_id = $1 AND b.content_id = $2`,
		fx.epS2E1, fx.epS1E3Linked).Scan(&tvdbKept, &tmdbKept); err != nil {
		t.Fatal(err)
	}
	if tvdbKept != "t21"+fx.tvdbID || tmdbKept != "m3"+fx.tvdbID {
		t.Errorf("S2E1 TVDB ID = %q, S1E3 TMDB ID = %q; want both kept", tvdbKept, tmdbKept)
	}
}

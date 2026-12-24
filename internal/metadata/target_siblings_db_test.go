package metadata

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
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
				// The provider repeats S1E5's ID.
				{SeasonNumber: 1, EpisodeNumber: 8, Title: "In two weeks", AirDate: "2099-01-19", ProviderIDs: id("tvdb", "t5")},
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
		// The numbering provider has no French S1E8, so this can be any episode.
		{SeasonNumber: 1, EpisodeNumber: 8, Title: "Autre épisode"},
	}
	refresh()
	if got := numbers(); len(got) != 5 || got[3] != 5 || got[4] != 8 {
		t.Fatalf("season 1 episodes = %v, want [1 2 3 5 8]", got)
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
	var foreign int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episode_localizations l JOIN episodes e ON e.content_id = l.episode_content_id
		WHERE e.series_id = $1 AND e.episode_number = 8 AND l.title = 'Autre épisode'`, fx.series).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	if foreign != 0 {
		t.Error("S1E8 took French text the numbering provider doesn't list")
	}

	// The English answer has the next episode but not the target, so nothing
	// of it is written. The French one, which fills in for it, adds the episode.
	f.service.SetFallbackLanguage("fr")
	tvdb.seasons["en"], tmdb.seasons["en"], tmdb.episodes["en"] = nil, nil, nil
	next := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 9, Title: "Next", AirDate: "2099-01-26", ProviderIDs: id("tvdb", "t9")}
	tvdb.episodes["en"] = []EpisodeResult{next}
	tvdb.episodes["fr"] = []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ép 1", ProviderIDs: id("tvdb", "t1")}, next}
	refresh()
	if got := numbers(); !slices.Contains(got, 9) {
		t.Errorf("season 1 episodes = %v, want the French answer to add 9", got)
	}
}

// afterPrefetchEpisodeRepo runs a hook once, after a refresh's child write has
// read the stored rows and before it writes.
type afterPrefetchEpisodeRepo struct {
	*catalog.EpisodeRepository
	lists int
	hook  func()
}

func (r *afterPrefetchEpisodeRepo) ListBySeriesAndNumbers(ctx context.Context, seriesID string, seasons, numbers []int32) ([]*models.Episode, error) {
	rows, err := r.EpisodeRepository.ListBySeriesAndNumbers(ctx, seriesID, seasons, numbers)
	// The first read is the check for missing episodes.
	if r.lists++; r.lists == 2 {
		r.hook()
	}
	return rows, err
}

// beforePrefetchSeasonRepo runs a hook once, after the check for missing
// episodes and before a refresh's child write reads the stored rows.
type beforePrefetchSeasonRepo struct {
	*catalog.SeasonRepository
	hook func()
}

func (r *beforePrefetchSeasonRepo) ListBySeriesAndNumbers(ctx context.Context, seriesID string, numbers []int32) ([]*models.Season, error) {
	if hook := r.hook; hook != nil {
		r.hook = nil
		hook()
	}
	return r.SeasonRepository.ListBySeriesAndNumbers(ctx, seriesID, numbers)
}

// Another refresh of the season can store an episode, or give its provider ID
// to another number, after an episode refresh found it missing. The refresh
// that writes last leaves the stored rows alone, on the calendar too, and adds
// no translation to them.
func TestEpisodeRefreshLeavesSiblingsStoredMeanwhileDB(t *testing.T) {
	for _, tt := range []struct {
		name   string
		number int // the number the other refresh stores S1E5's provider ID at
	}{
		{"same number", 5},
		{"provider ID at another number", 6},
		{"provider ID at the target", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			english := insertTestFolder(t, pool, "series")
			if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, fx.series, english); err != nil {
				t.Fatal(err)
			}
			if tt.number == 1 {
				// A refresh gives a row only a provider ID it lacks.
				if _, err := pool.Exec(ctx, `UPDATE episodes SET tvdb_id = '' WHERE content_id = $1`, fx.epS1E1); err != nil {
					t.Fatal(err)
				}
			}
			target := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 1, Title: "Ep 1", ProviderIDs: map[string]string{"tvdb": "t1" + fx.tvdbID}}
			sibling := func(number int, title string) EpisodeResult {
				return EpisodeResult{SeasonNumber: 1, EpisodeNumber: number, Title: title, AirDate: "2099-01-05",
					ProviderIDs: map[string]string{"tvdb": "t5" + fx.tvdbID}}
			}
			older := map[string][]EpisodeResult{
				"en": {target, sibling(5, "Older answer")},
				"fr": {sibling(5, "Ancienne réponse")},
			}
			tvdb := &languageTextProvider{
				slug: "tvdb", types: []string{"series"},
				seasons: map[string][]SeasonResult{
					"en": {{SeasonNumber: 1, Title: "Season 1"}},
					"fr": {{SeasonNumber: 1, Title: "Saison 1"}},
				},
				episodes: older,
			}
			cacheSeriesChains(t, pool, f, fx.series, tvdb)
			for _, kind := range []string{"series", "season", "episode"} {
				f.service.chainCache[strconv.Itoa(english)+":"+kind] = f.service.chainCache["0:"+kind]
			}
			refresh := func() {
				t.Helper()
				if err := f.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetEpisode, fx.epS1E1, 0, ""); err != nil {
					t.Fatalf("episode refresh: %v", err)
				}
			}
			refreshMeanwhile := func() {
				newer := []EpisodeResult{sibling(tt.number, "Newer answer")}
				if tt.number != target.EpisodeNumber {
					newer = append(newer, target)
				}
				tvdb.episodes = map[string][]EpisodeResult{"en": newer}
				refresh()
				tvdb.episodes = older
			}
			if tt.number == target.EpisodeNumber {
				// The write must read the target with the ID it just got.
				f.service.seasonRepo = &beforePrefetchSeasonRepo{SeasonRepository: f.seasons, hook: refreshMeanwhile}
			} else {
				f.service.episodeRepo = &afterPrefetchEpisodeRepo{EpisodeRepository: f.episodes, hook: refreshMeanwhile}
			}
			refresh()

			rows, err := pool.Query(ctx, `
				SELECT e.episode_number, e.title, e.tvdb_id, COALESCE(l.title, ''), e.unlisted
				FROM episodes e LEFT JOIN episode_localizations l ON l.episode_content_id = e.content_id AND l.language = 'fr'
				WHERE e.series_id = $1 AND e.season_number = 1 AND e.episode_number NOT IN (2, 3)
				ORDER BY e.episode_number`, fx.series)
			if err != nil {
				t.Fatal(err)
			}
			type stored struct {
				Number              int
				Title, TVDB, French string
				Unlisted            bool
			}
			got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stored])
			if err != nil {
				t.Fatal(err)
			}
			want := []stored{{Number: 1, Title: "Ep 1", TVDB: "t1" + fx.tvdbID}}
			if tt.number == target.EpisodeNumber {
				want[0].TVDB = "t5" + fx.tvdbID
			} else {
				want = append(want, stored{Number: tt.number, Title: "Newer answer", TVDB: "t5" + fx.tvdbID})
			}
			if !slices.Equal(got, want) {
				t.Errorf("target and added episodes = %+v, want %+v", got, want)
			}
		})
	}
}

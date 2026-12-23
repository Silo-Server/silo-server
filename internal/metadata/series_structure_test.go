package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func structureEpisode(season, number int, title string, ids map[string]string) EpisodeResult {
	return EpisodeResult{SeasonNumber: season, EpisodeNumber: number, Title: title, ProviderIDs: ids}
}

func datedEpisode(season, number int, air string, ids map[string]string) EpisodeResult {
	return EpisodeResult{SeasonNumber: season, EpisodeNumber: number, AirDate: air, ProviderIDs: ids}
}

type structureKey struct{ season, number int }

func episodesByKey(episodes []EpisodeResult) map[structureKey]EpisodeResult {
	out := make(map[structureKey]EpisodeResult, len(episodes))
	for _, e := range episodes {
		out[structureKey{e.SeasonNumber, e.EpisodeNumber}] = e
	}
	return out
}

// Bleach: TVDB splits the show into arcs, TMDB keeps one 366-episode season.
// Merging by number used to append TMDB's episodes 21..366 to TVDB's season 1.
func TestMergeSeriesStructure_OneProviderNumbersTheShow(t *testing.T) {
	tvdb := providerStructure{
		slug:    "tvdb",
		seasons: []SeasonResult{{SeasonNumber: 1, Title: "The Substitute"}, {SeasonNumber: 2, Title: "The Entry"}},
		episodes: []EpisodeResult{
			structureEpisode(1, 20, "", map[string]string{"tvdb": "t20", "tmdb": "m20"}),
			structureEpisode(2, 1, "Enter! The World of the Shinigami", map[string]string{"tvdb": "t21"}),
		},
	}
	tmdb := providerStructure{
		slug:    "tmdb",
		seasons: []SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
		episodes: []EpisodeResult{
			structureEpisode(1, 20, "The Older Brother's Wish", map[string]string{"tmdb": "m20"}),
			structureEpisode(1, 21, "Enter! The World of the Shinigami", map[string]string{"tmdb": "m21"}),
		},
	}

	seasons, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	if len(seasons) != 2 || seasons[0].Title != "The Substitute" || seasons[1].Title != "The Entry" {
		t.Fatalf("seasons = %+v, want TVDB's two seasons only", seasons)
	}
	got := episodesByKey(episodes)
	if len(got) != 2 {
		t.Fatalf("episodes = %+v, want TVDB's S1E20 and S2E1 only", episodes)
	}
	if _, blended := got[structureKey{1, 21}]; blended {
		t.Fatal("TMDB's S1E21 was merged into TVDB's season 1")
	}
	// TMDB fills the empty title of the episode both providers identify.
	if title := got[structureKey{1, 20}].Title; title != "The Older Brother's Wish" {
		t.Fatalf("S1E20 title = %q, want TMDB's title filled in by the shared TMDB ID", title)
	}
}

// A TVDB outage must not renumber a TVDB show to TMDB's order. The refresh
// takes no remote structure, so the stored episodes stay as they are.
func TestMergeSeriesStructure_NoFallbackWhenPreferredFailed(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", failed: true}
	tmdb := providerStructure{
		slug:     "tmdb",
		seasons:  []SeasonResult{{SeasonNumber: 1}},
		episodes: []EpisodeResult{structureEpisode(1, 21, "Enter!", map[string]string{"tmdb": "m21"})},
	}

	seasons, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	if len(seasons) != 0 || len(episodes) != 0 {
		t.Fatalf("seasons = %+v, episodes = %+v; want none while TVDB is failing", seasons, episodes)
	}
}

// Every library holding a series shares its episode rows, so the order comes
// from the series' libraries, whichever library asked for the refresh: the
// first enabled one, in library order, that picks a provider.
func TestSeriesEpisodeOrderProvider(t *testing.T) {
	cases := []struct {
		name    string
		folders map[int]*models.MediaFolder
		want    string
	}{
		{"no library picks one", map[int]*models.MediaFolder{
			10: {ID: 10, Enabled: true},
		}, ""},
		{"a later library picks TMDB", map[int]*models.MediaFolder{
			10: {ID: 10, Enabled: true, SortOrder: 0},
			20: {ID: 20, Enabled: true, SortOrder: 1, EpisodeOrderProvider: "tmdb"},
		}, "tmdb"},
		{"the first library in order wins", map[int]*models.MediaFolder{
			10: {ID: 10, Enabled: true, SortOrder: 1, EpisodeOrderProvider: "tmdb"},
			20: {ID: 20, Enabled: true, SortOrder: 0, EpisodeOrderProvider: "tvdb"},
		}, "tvdb"},
		{"a disabled library has no say", map[int]*models.MediaFolder{
			10: {ID: 10, Enabled: false, EpisodeOrderProvider: "tmdb"},
			20: {ID: 20, Enabled: true},
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			h.service.folderRepo = &fakeMetadataFolderRepo{folders: tc.folders}
			for id := range tc.folders {
				_ = h.libraryRepo.Upsert(context.Background(), "series-tvdb-74796", id, time.Now())
			}
			got, err := h.service.seriesEpisodeOrderProvider(context.Background(), "series-tvdb-74796")
			if err != nil {
				t.Fatalf("seriesEpisodeOrderProvider = %v", err)
			}
			if got != tc.want {
				t.Fatalf("seriesEpisodeOrderProvider = %q, want %q", got, tc.want)
			}
		})
	}
}

// Providers rarely send each other's episode IDs, so episodes are bridged by
// air date: the date both providers give exactly one episode, else the same
// numbers on the same date. A bridged episode fills empty fields and lends
// its IDs, so the stored row learns its TMDB ID too.
func TestMergeSeriesStructure_BridgesByAirDate(t *testing.T) {
	ep := func(season, number int, title, air, overview string, ids map[string]string) EpisodeResult {
		return EpisodeResult{SeasonNumber: season, EpisodeNumber: number, Title: title, AirDate: air, Overview: overview, ProviderIDs: ids}
	}
	tvdb := providerStructure{
		slug:    "tvdb",
		seasons: []SeasonResult{{SeasonNumber: 2}, {SeasonNumber: 3}},
		episodes: []EpisodeResult{
			ep(2, 1, "Enter!", "2005-03-08", "", map[string]string{"tvdb": "t21"}),
			// A streaming drop: every episode of the season on one day.
			ep(3, 1, "Drop one", "2020-01-01", "", map[string]string{"tvdb": "t50"}),
			ep(3, 2, "Drop two", "2020-01-01", "", map[string]string{"tvdb": "t51"}),
		},
	}
	tmdb := providerStructure{
		slug: "tmdb",
		episodes: []EpisodeResult{
			ep(1, 21, "Enter! The World of the Shinigami", "2005-03-08", "Ichigo arrives.", map[string]string{"tmdb": "m21"}),
			ep(3, 2, "Drop two", "2020-01-01", "The second one.", map[string]string{"tmdb": "m51"}),
			// Same date, different numbers: ambiguous, so not bridged.
			ep(3, 9, "Drop nine", "2020-01-01", "Wrong one.", map[string]string{"tmdb": "m59"}),
		},
	}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	got := episodesByKey(episodes)
	if len(got) != 3 {
		t.Fatalf("episodes = %+v, want TVDB's three", episodes)
	}
	enter := got[structureKey{2, 1}]
	if enter.Overview != "Ichigo arrives." || enter.ProviderIDs["tmdb"] != "m21" || enter.ProviderIDs["tvdb"] != "t21" {
		t.Fatalf("S2E1 = %+v, want TMDB's S1E21 bridged by its unique air date", enter)
	}
	if two := got[structureKey{3, 2}]; two.Overview != "The second one." || two.ProviderIDs["tmdb"] != "m51" {
		t.Fatalf("S3E2 = %+v, want TMDB's S3E2 bridged by number on the same date", two)
	}
	if one := got[structureKey{3, 1}]; one.Overview != "" || one.ProviderIDs["tmdb"] != "" {
		t.Fatalf("S3E1 = %+v, want nothing bridged onto it", one)
	}
}

// Same numbers a day apart are the weakest evidence, so they never override
// a stronger match nor pair a season the providers number apart.
func TestMergeSeriesStructure_DayApartNumbersStayTheLastResort(t *testing.T) {
	t.Run("a gap between matched neighbors pairs first", func(t *testing.T) {
		// TVDB runs one ahead after a split episode; the two-part finale
		// is E11/E12 there, E10/E11 on TMDB.
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 10, "2024-05-26", map[string]string{"tvdb": "t10"}),
			datedEpisode(1, 11, "2024-06-02", map[string]string{"tvdb": "t11"}),
			datedEpisode(1, 12, "2024-06-03", map[string]string{"tvdb": "t12"}),
			datedEpisode(1, 13, "2024-06-10", map[string]string{"tvdb": "t13"}),
		}}
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(1, 9, "2024-05-26", map[string]string{"tmdb": "m9"}),
			datedEpisode(1, 10, "2024-06-03", map[string]string{"tmdb": "m10"}),
			datedEpisode(1, 11, "2024-06-03", map[string]string{"tmdb": "m11"}),
			datedEpisode(1, 12, "2024-06-10", map[string]string{"tmdb": "m12"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

		got := episodesByKey(episodes)
		for number, want := range map[int]string{10: "m9", 11: "m10", 12: "m11", 13: "m12"} {
			if id := got[structureKey{1, number}].ProviderIDs["tmdb"]; id != want {
				t.Fatalf("S1E%d tmdb = %q, want %q (episodes %+v)", number, id, want, episodes)
			}
		}
	})
	t.Run("specials stay unmatched", func(t *testing.T) {
		// Providers number specials independently: TMDB's featurette is
		// S0E1, TVDB's S0E1 is a trailer.
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(0, 1, "2023-05-04", map[string]string{"tmdb": "m-featurette"}),
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(0, 1, "2023-05-05", map[string]string{"tvdb": "t-trailer"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		if len(episodes) != 1 || episodes[0].ProviderIDs["tvdb"] != "" {
			t.Fatalf("episodes = %+v, want the special left unbridged", episodes)
		}
	})
	t.Run("a season a stronger match shows numbered apart stays unmatched", func(t *testing.T) {
		// A shared ID pairs TVDB's E2 with TMDB's E1, so equal numbers do not
		// name the same episode in this season.
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-07", map[string]string{"tmdb": "m1", "tvdb": "t2"}),
			datedEpisode(1, 2, "2024-03-07", map[string]string{"tmdb": "m2"}),
			datedEpisode(1, 3, "2024-03-07", map[string]string{"tmdb": "m3"}),
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1"}),
			datedEpisode(1, 2, "2024-03-08", map[string]string{"tvdb": "t2"}),
			datedEpisode(1, 3, "2024-03-08", map[string]string{"tvdb": "t3"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		got := episodesByKey(episodes)
		if id := got[structureKey{1, 3}].ProviderIDs["tvdb"]; id != "" {
			t.Fatalf("S1E3 tvdb = %q, want nothing bridged (episodes %+v)", id, episodes)
		}
	})
	t.Run("a season numbered apart stays unmatched", func(t *testing.T) {
		// A one-day drop: TVDB splits the pilot in two, so its season has
		// one more episode and every number after the first is one ahead.
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-07", map[string]string{"tmdb": "m1"}),
			datedEpisode(1, 2, "2024-03-07", map[string]string{"tmdb": "m2"}),
			datedEpisode(1, 3, "2024-03-07", map[string]string{"tmdb": "m3"}),
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1"}),
			datedEpisode(1, 2, "2024-03-08", map[string]string{"tvdb": "t2"}),
			datedEpisode(1, 3, "2024-03-08", map[string]string{"tvdb": "t3"}),
			datedEpisode(1, 4, "2024-03-08", map[string]string{"tvdb": "t4"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		for _, e := range episodes {
			if id := e.ProviderIDs["tvdb"]; id != "" {
				t.Fatalf("S%dE%d tvdb = %q, want nothing bridged (episodes %+v)", e.SeasonNumber, e.EpisodeNumber, id, episodes)
			}
		}
	})
}

// TMDB's DVD order again, where only a default-order place says which TVDB
// episode is which.
func TestMergeSeriesStructure_AlternateOrderPlaces(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tmdb, tvdb []EpisodeResult
		want       []string // TVDB ID of TMDB S1E1, S1E2, ...
	}{
		{
			// TVDB dates the swapped pair a day later, so only the gap
			// before the shared ID pairs it.
			name: "gap before a matched episode",
			tmdb: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2024-03-07", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(2)},
				{SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2024-03-07", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(1)},
				{SeasonNumber: 1, EpisodeNumber: 3, AirDate: "2024-03-14", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3), ProviderIDs: map[string]string{"imdb": "tt3"}},
			},
			tvdb: []EpisodeResult{
				datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1"}),
				datedEpisode(1, 2, "2024-03-08", map[string]string{"tvdb": "t2"}),
				datedEpisode(1, 3, "2024-03-15", map[string]string{"tvdb": "t3", "imdb": "tt3"}),
			},
			want: []string{"t2", "t1", "t3"},
		},
		{
			// TMDB gives S1E2 no default numbers, so its place is unknown:
			// its own numbers belong to the other order.
			name: "episode without default numbers",
			tmdb: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2024-03-07", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3)},
				{SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2024-03-07"},
			},
			tvdb: []EpisodeResult{
				datedEpisode(1, 3, "2024-03-07", map[string]string{"tvdb": "t3"}),
				datedEpisode(1, 4, "2024-03-07", map[string]string{"tvdb": "t4"}),
			},
			want: []string{"t3", ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmdb := providerStructure{slug: "tmdb", episodes: tc.tmdb}
			tvdb := providerStructure{slug: "tvdb", episodes: tc.tvdb}
			_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")
			got := episodesByKey(episodes)
			for i, want := range tc.want {
				if id := got[structureKey{1, i + 1}].ProviderIDs["tvdb"]; id != want {
					t.Errorf("S1E%d tvdb = %q, want %q", i+1, id, want)
				}
			}
		})
	}
}

// One-Punch Man in TVDB's absolute order: the library's NFOs number the
// episodes as the files are named (aired order), so the aired S01E03 NFO is
// TVDB absolute 1x4, not the OVA that absolute order puts at 1x3. Merged by
// shown number, the NFO's text landed on the OVA and its season 2 NFO became
// an episode the order does not have.
func TestApplyEpisodeOrderMergesLocalEpisodesByFileNumbers(t *testing.T) {
	nfo := providerStructure{slug: "nfo", local: true, episodes: []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 3, Title: "The Obsessive Scientist", Overview: "NFO text", ProviderIDs: map[string]string{"tvdb": "0"}},
		{SeasonNumber: 2, EpisodeNumber: 1, Title: "Return of the Hero"},
	}}
	markLocalEpisodeTitles(nfo.episodes)
	tvdb := providerStructure{slug: "tvdb", seasons: []SeasonResult{{SeasonNumber: 1}}, episodes: []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 3, Title: "The Shadow That Snuck Up Too Close", ProviderIDs: map[string]string{"tvdb": "5446926"},
			DefaultSeasonNumber: intRef(0), DefaultEpisodeNumber: intRef(2)},
		{SeasonNumber: 1, EpisodeNumber: 4, Title: "The Obsessive Scientist", Overview: "TVDB text", ProviderIDs: map[string]string{"tvdb": "5446930"},
			DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3)},
	}}
	providers := []providerStructure{nfo, tvdb}
	order := episodeOrderSettings{EpisodeOrderSettings: EpisodeOrderSettings{Provider: "tvdb", OrderID: "absolute", Layout: episodeLayoutSeasons}}

	seasons, episodes, slug := mergeSeriesStructure(providers, []string{"nfo", "tvdb"}, "tvdb", "en")
	_, episodes, _ = applyEpisodeOrder(order, seasons, episodes, slug, providers, "en")

	got := episodesByKey(episodes)
	if len(got) != 2 {
		t.Fatalf("episodes = %+v, want TVDB's 1x3 and 1x4 only", episodes)
	}
	ova := got[structureKey{1, 3}]
	if ova.Title != "The Shadow That Snuck Up Too Close" || ova.Overview != "" || ova.FileSeasonNumber != 0 || ova.FileEpisodeNumber != 2 ||
		ova.ProviderSeasonNumber != 0 || ova.ProviderEpisodeNumber != 2 {
		t.Fatalf("1x3 = %+v, want the OVA at file and provider numbers 0x2", ova)
	}
	third := got[structureKey{1, 4}]
	if third.Overview != "NFO text" || third.FileSeasonNumber != 1 || third.FileEpisodeNumber != 3 || third.ProviderIDs["tvdb"] != "5446930" {
		t.Fatalf("1x4 = %+v, want the NFO's text at file numbers 1x3 with TVDB's id", third)
	}
}

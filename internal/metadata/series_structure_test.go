package metadata

import (
	"context"
	"fmt"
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

// TVDB has never heard of the show; TMDB, enabled for the library's episodes,
// numbers it instead.
func TestMergeSeriesStructure_FallsBackWhenPreferredHasNoEpisodes(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb"}
	tmdb := providerStructure{
		slug:     "tmdb",
		seasons:  []SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
		episodes: []EpisodeResult{structureEpisode(1, 1, "Pilot", map[string]string{"tmdb": "m1"})},
	}

	seasons, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	if len(seasons) != 1 || len(episodes) != 1 || episodes[0].Title != "Pilot" {
		t.Fatalf("seasons = %+v, episodes = %+v; want TMDB's season and episode", seasons, episodes)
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

// Double bills air two episodes on one day; both providers listing two that
// day pair them in episode order.
func TestMergeSeriesStructure_BridgesSameDayPairsInOrder(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
		datedEpisode(3, 11, "2005-10-04", map[string]string{"tvdb": "t52"}),
		datedEpisode(3, 12, "2005-10-04", map[string]string{"tvdb": "t53"}),
	}}
	tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
		datedEpisode(1, 52, "2005-10-04", map[string]string{"tmdb": "m52"}),
		datedEpisode(1, 53, "2005-10-04", map[string]string{"tmdb": "m53"}),
	}}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	got := episodesByKey(episodes)
	if got[structureKey{3, 11}].ProviderIDs["tmdb"] != "m52" || got[structureKey{3, 12}].ProviderIDs["tmdb"] != "m53" {
		t.Fatalf("episodes = %+v, want TMDB's E52/E53 on TVDB's S3E11/S3E12", episodes)
	}
}

// Providers can disagree on an air date by a day (time zones). An episode
// between two bridged neighbors, with exactly as many unbridged episodes
// between the structure provider's matching neighbors, pairs in order.
func TestMergeSeriesStructure_BridgesGapsBetweenMatchedNeighbours(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
		datedEpisode(2, 12, "2005-05-17", map[string]string{"tvdb": "t32"}),
		datedEpisode(2, 13, "2005-05-24", map[string]string{"tvdb": "t33"}),
		datedEpisode(2, 14, "2005-05-31", map[string]string{"tvdb": "t34"}),
		datedEpisode(2, 15, "2005-06-07", map[string]string{"tvdb": "t35"}),
	}}
	tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
		datedEpisode(1, 32, "2005-05-17", map[string]string{"tmdb": "m32"}),
		datedEpisode(1, 33, "2005-05-26", map[string]string{"tmdb": "m33"}),
		datedEpisode(1, 34, "2005-06-01", map[string]string{"tmdb": "m34"}),
		datedEpisode(1, 35, "2005-06-07", map[string]string{"tmdb": "m35"}),
	}}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	got := episodesByKey(episodes)
	for number, want := range map[int]string{12: "m32", 13: "m33", 14: "m34", 15: "m35"} {
		if id := got[structureKey{2, number}].ProviderIDs["tmdb"]; id != want {
			t.Fatalf("S2E%d tmdb = %q, want %q (episodes %+v)", number, id, want, episodes)
		}
	}
}

// The newest episodes come after the last bridged neighbor, often a day
// apart across time zones. As many unmatched episodes at the end of both
// lists pair in order; the same holds at the start.
func TestMergeSeriesStructure_BridgesTheRunsAtEitherEnd(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
		datedEpisode(17, 1, "2026-01-05", map[string]string{"tvdb": "t1"}),
		datedEpisode(17, 48, "2026-10-12", map[string]string{"tvdb": "t48"}),
		datedEpisode(17, 49, "2026-10-19", map[string]string{"tvdb": "t49"}),
		datedEpisode(17, 50, "2026-10-26", map[string]string{"tvdb": "t50"}),
	}}
	tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
		datedEpisode(2, 1, "2026-01-06", map[string]string{"tmdb": "m1"}),
		datedEpisode(2, 48, "2026-10-12", map[string]string{"tmdb": "m48"}),
		datedEpisode(2, 49, "2026-10-20", map[string]string{"tmdb": "m49"}),
		datedEpisode(2, 50, "2026-10-27", map[string]string{"tmdb": "m50"}),
	}}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	got := episodesByKey(episodes)
	for number, want := range map[int]string{1: "m1", 48: "m48", 49: "m49", 50: "m50"} {
		if id := got[structureKey{17, number}].ProviderIDs["tmdb"]; id != want {
			t.Fatalf("S17E%d tmdb = %q, want %q", number, id, want)
		}
	}
}

// Silo (Apple TV+): TMDB dates every episode a day before TVDB, so no date
// agrees and no neighbor anchors a gap. The same numbers a day apart still
// name the same episode; a special a day off with other numbers does not.
func TestMergeSeriesStructure_BridgesSameNumbersADayApart(t *testing.T) {
	tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
		datedEpisode(1, 1, "2023-05-04", map[string]string{"tmdb": "m1"}),
		datedEpisode(1, 2, "2023-05-04", map[string]string{"tmdb": "m2"}),
		datedEpisode(1, 3, "2023-05-11", map[string]string{"tmdb": "m3"}),
		datedEpisode(2, 1, "2024-11-14", map[string]string{"tmdb": "m11"}),
	}}
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
		datedEpisode(0, 2, "2023-05-05", map[string]string{"tvdb": "t-special"}),
		datedEpisode(1, 1, "2023-05-05", map[string]string{"tvdb": "t1"}),
		datedEpisode(1, 2, "2023-05-05", map[string]string{"tvdb": "t2"}),
		datedEpisode(1, 3, "2023-05-12", map[string]string{"tvdb": "t3"}),
		datedEpisode(2, 1, "2024-11-15", map[string]string{"tvdb": "t11"}),
	}}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

	got := episodesByKey(episodes)
	if len(got) != 4 {
		t.Fatalf("episodes = %+v, want TMDB's four", episodes)
	}
	for key, want := range map[structureKey]string{{1, 1}: "t1", {1, 2}: "t2", {1, 3}: "t3", {2, 1}: "t11"} {
		if id := got[key].ProviderIDs["tvdb"]; id != want {
			t.Fatalf("S%dE%d tvdb = %q, want %q (episodes %+v)", key.season, key.number, id, want, episodes)
		}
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

// The same numbers name the same episode only where both providers number
// the season alike: each number listed once, and no match from another
// season or another order says otherwise.
func TestMergeSeriesStructure_DayApartNeedsTheSameNumbering(t *testing.T) {
	t.Run("a season a stronger match pairs from another season stays unmatched", func(t *testing.T) {
		// TVDB ends season 1 with TMDB's S2E1, so TVDB's S2E1 is TMDB's S2E2.
		// Both list three season-2 episodes, dropped on one day, and TVDB's
		// third is not on TMDB yet, so no gap pairs them.
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-07", map[string]string{"tmdb": "m1"}),
			datedEpisode(1, 2, "2024-03-14", map[string]string{"tmdb": "m2"}),
			datedEpisode(1, 3, "2024-03-21", map[string]string{"tmdb": "m3"}),
			datedEpisode(2, 1, "2025-01-09", map[string]string{"tmdb": "m21", "tvdb": "t14"}),
			datedEpisode(2, 2, "2025-01-09", map[string]string{"tmdb": "m22"}),
			datedEpisode(2, 3, "2025-01-09", map[string]string{"tmdb": "m23"}),
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t11"}),
			datedEpisode(1, 2, "2024-03-15", map[string]string{"tvdb": "t12"}),
			datedEpisode(1, 3, "2024-03-22", map[string]string{"tvdb": "t13"}),
			datedEpisode(1, 4, "2025-01-10", map[string]string{"tvdb": "t14"}),
			datedEpisode(2, 1, "2025-01-10", map[string]string{"tvdb": "t21"}),
			datedEpisode(2, 2, "2025-01-10", map[string]string{"tvdb": "t22"}),
			datedEpisode(2, 3, "2025-01-10", map[string]string{"tvdb": "t23"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		got := episodesByKey(episodes)
		for _, number := range []int{2, 3} {
			if id := got[structureKey{2, number}].ProviderIDs["tvdb"]; id != "" {
				t.Fatalf("S2E%d tvdb = %q, want nothing bridged (episodes %+v)", number, id, episodes)
			}
		}
	})
	t.Run("a season listing a number twice stays unmatched", func(t *testing.T) {
		// TVDB lists two E1s, so which one is TMDB's E1 is a guess.
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-07", map[string]string{"tmdb": "m1"}),
			datedEpisode(1, 2, "2024-03-07", map[string]string{"tmdb": "m2"}),
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1"}),
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1b"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		for _, e := range episodes {
			if id := e.ProviderIDs["tvdb"]; id != "" {
				t.Fatalf("S%dE%d tvdb = %q, want nothing bridged (episodes %+v)", e.SeasonNumber, e.EpisodeNumber, id, episodes)
			}
		}
	})
	t.Run("an episode in another order pairs by its default numbers", func(t *testing.T) {
		// TMDB is fetched in a DVD order that swaps a two-episode premiere;
		// TVDB numbers it in aired order.
		one, two := 1, 2
		tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
			{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2024-03-07", DefaultSeasonNumber: &one, DefaultEpisodeNumber: &two, ProviderIDs: map[string]string{"tmdb": "m2"}},
			{SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2024-03-07", DefaultSeasonNumber: &one, DefaultEpisodeNumber: &one, ProviderIDs: map[string]string{"tmdb": "m1"}},
		}}
		tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
			datedEpisode(1, 1, "2024-03-08", map[string]string{"tvdb": "t1"}),
			datedEpisode(1, 2, "2024-03-08", map[string]string{"tvdb": "t2"}),
		}}

		_, episodes, _ := mergeSeriesStructure([]providerStructure{tmdb, tvdb}, []string{"tmdb", "tvdb"}, "tmdb", "en")

		got := episodesByKey(episodes)
		for number, want := range map[int]string{1: "t2", 2: "t1"} {
			if id := got[structureKey{1, number}].ProviderIDs["tvdb"]; id != want {
				t.Fatalf("S1E%d tvdb = %q, want %q (episodes %+v)", number, id, want, episodes)
			}
		}
	})
}

// A bridged episode fills empty fields, but never the structure provider's
// numbers: season 0 (specials) is a number, not an empty field. One Piece's
// "Dream 9" special is TVDB S0E39 and TMDB S15E?; it must stay S0E39.
func TestMergeSeriesStructure_BridgeKeepsTheStructureNumbers(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{
		{SeasonNumber: 0, EpisodeNumber: 39, AirDate: "2013-04-07", ProviderIDs: map[string]string{"tvdb": "4543896"}},
	}}
	tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{
		{SeasonNumber: 15, EpisodeNumber: 99, AirDate: "2013-04-07", Overview: "Crossover.", ProviderIDs: map[string]string{"tmdb": "1154317"}},
	}}

	_, episodes, _ := mergeSeriesStructure([]providerStructure{tvdb, tmdb}, []string{"tvdb", "tmdb"}, "tvdb", "en")

	if len(episodes) != 1 || episodes[0].SeasonNumber != 0 || episodes[0].EpisodeNumber != 39 || episodes[0].Overview != "Crossover." {
		t.Fatalf("episodes = %+v, want TVDB's S0E39 with TMDB's overview", episodes)
	}
}

// With no chosen provider, the first remote provider of the Episodes chain
// numbers the series, whatever order the Seasons chain fetched them in. A
// provider only in the Seasons chain never numbers it, and its failure does
// not block the episode providers.
func TestStructureProvider_FollowsTheEpisodesChain(t *testing.T) {
	withEpisodes := func(slug string) providerStructure {
		return providerStructure{slug: slug, seasons: []SeasonResult{{SeasonNumber: 1}},
			episodes: []EpisodeResult{structureEpisode(1, 1, "", map[string]string{slug: "1"})}}
	}
	failedTVDB := providerStructure{slug: "tvdb", failed: true}
	cases := []struct {
		name      string
		providers []providerStructure
		chain     []string
		preferred string
		want      string
	}{
		{"episodes chain order", []providerStructure{withEpisodes("tvdb"), withEpisodes("tmdb")}, []string{"tmdb", "tvdb"}, "", "tmdb"},
		{"preferred first", []providerStructure{withEpisodes("tvdb"), withEpisodes("tmdb")}, []string{"tmdb", "tvdb"}, "tvdb", "tvdb"},
		{"season-only failure", []providerStructure{failedTVDB, withEpisodes("tmdb")}, []string{"tmdb"}, "", "tmdb"},
		{"episode provider failure", []providerStructure{failedTVDB, withEpisodes("tmdb")}, []string{"tvdb", "tmdb"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			if p := structureProvider(tc.providers, tc.chain, tc.preferred); p != nil {
				got = p.slug
			}
			if got != tc.want {
				t.Fatalf("structure provider = %q, want %q", got, tc.want)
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

func makeTestProviderStructures(seasonChain, episodeChain []string, providers ...providerStructure) *providerStructures {
	s := newProviderStructures()
	s.seasonChain = seasonChain
	s.episodeChain = episodeChain
	for _, p := range providers {
		dst := s.of(p.slug, p.local)
		dst.failed = p.failed
		dst.seasonsAuthoritative = p.seasonsAuthoritative
		dst.seasons = p.seasons
		dst.episodes = p.episodes
	}
	return s
}

func TestMergeDefaultSeriesStructure_SecondaryFillsOnlyExistingSlots(t *testing.T) {
	tvdb := providerStructure{
		slug:                 "tvdb",
		seasonsAuthoritative: true,
		seasons:              []SeasonResult{{SeasonNumber: 1, Title: "Season 1"}, {SeasonNumber: 2, Title: "Season 2"}},
		episodes: []EpisodeResult{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "E1", AirDate: "2024-10-03"},
			{SeasonNumber: 2, EpisodeNumber: 10, Title: "TBA", AirDate: "2026-12-07"},
		},
	}
	tmdb := providerStructure{
		slug:                 "tmdb",
		seasonsAuthoritative: true,
		seasons:              []SeasonResult{{SeasonNumber: 1, Overview: "TMDB S1 overview"}, {SeasonNumber: 3, Title: "TMDB S3"}},
		episodes: []EpisodeResult{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "E1", Overview: "TMDB E1 overview"},
			{SeasonNumber: 1, EpisodeNumber: 35, Title: "Episode 35", AirDate: "2026-12-07"},
		},
	}
	s := makeTestProviderStructures([]string{"tvdb", "tmdb"}, []string{"tvdb", "tmdb"}, tvdb, tmdb)
	seasons, episodes, listing, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
	if failed {
		t.Fatal("failed = true, want false")
	}
	if listing.slug != "tvdb" || !listing.seasonsAuthoritative || fmt.Sprint(listing.loadedSeasons) != "[1 2]" {
		t.Fatalf("listing = %+v, want tvdb authoritative [1 2]", listing)
	}
	if len(seasons) != 2 || seasons[0].Overview != "TMDB S1 overview" || seasons[1].SeasonNumber != 2 {
		t.Fatalf("seasons = %+v, want TVDB S1 (with TMDB overview) and S2 only", seasons)
	}
	got := episodesByKey(episodes)
	if len(got) != 2 {
		t.Fatalf("episodes = %+v, want TVDB 1x1 and 2x10 only (no TMDB 1x35)", episodes)
	}
	if got[structureKey{1, 1}].Overview != "TMDB E1 overview" {
		t.Fatalf("1x1 overview = %q, want TMDB fill", got[structureKey{1, 1}].Overview)
	}
	if _, leaked := got[structureKey{1, 35}]; leaked {
		t.Fatal("TMDB 1x35 leaked into TVDB default-order structure")
	}
}

func TestMergeDefaultSeriesStructure_PreferredOrderAndFailure(t *testing.T) {
	t.Run("preferred provider after secondary still creates slots before secondary fills", func(t *testing.T) {
		tmdb := providerStructure{
			slug:     "tmdb",
			seasons:  []SeasonResult{{SeasonNumber: 1, Overview: "TMDB S1"}},
			episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Overview: "TMDB E1"}, {SeasonNumber: 1, EpisodeNumber: 35, Title: "Episode 35"}},
		}
		tvdb := providerStructure{
			slug:                 "tvdb",
			seasonsAuthoritative: true,
			seasons:              []SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
			episodes:             []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}},
		}
		s := makeTestProviderStructures([]string{"tmdb", "tvdb"}, []string{"tmdb", "tvdb"}, tmdb, tvdb)
		seasons, episodes, listing, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
		if failed || listing.slug != "tvdb" {
			t.Fatalf("failed=%v listing=%+v, want tvdb", failed, listing)
		}
		if len(seasons) != 1 || seasons[0].Overview != "TMDB S1" {
			t.Fatalf("seasons = %+v, want S1 filled by TMDB", seasons)
		}
		got := episodesByKey(episodes)
		if len(got) != 1 || got[structureKey{1, 1}].Overview != "TMDB E1" {
			t.Fatalf("episodes = %+v, want only 1x1 filled by TMDB", episodes)
		}
	})

	t.Run("transient failure on candidate remote provider stops without falling through", func(t *testing.T) {
		tvdb := providerStructure{slug: "tvdb", failed: true}
		tmdb := providerStructure{
			slug:     "tmdb",
			seasons:  []SeasonResult{{SeasonNumber: 1}},
			episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 35, Title: "Episode 35"}},
		}
		s := makeTestProviderStructures([]string{"tvdb", "tmdb"}, []string{"tvdb", "tmdb"}, tvdb, tmdb)
		seasons, episodes, _, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
		if !failed || len(seasons) != 0 || len(episodes) != 0 {
			t.Fatalf("got seasons=%d episodes=%d failed=%v, want nil/nil/true", len(seasons), len(episodes), failed)
		}
	})
}

func TestMergeDefaultSeriesStructure_AnnouncedThirdPartyAndLocalNFO(t *testing.T) {
	t.Run("announced season with zero episodes keeps first remote provider season only", func(t *testing.T) {
		tvdb := providerStructure{slug: "tvdb", seasonsAuthoritative: true, seasons: []SeasonResult{{SeasonNumber: 1, Title: "Season 1", AirDate: "2027-01-10"}}}
		tmdb := providerStructure{slug: "tmdb", seasons: []SeasonResult{{SeasonNumber: 1, Overview: "TMDB overview"}, {SeasonNumber: 2, Title: "TMDB S2", AirDate: "2027-02-01"}}}
		s := makeTestProviderStructures([]string{"tvdb", "tmdb"}, []string{"tvdb", "tmdb"}, tvdb, tmdb)
		seasons, episodes, listing, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
		if failed || listing.slug != "" || len(episodes) != 0 {
			t.Fatalf("got failed=%v listing=%+v episodes=%d, want announced season only", failed, listing, len(episodes))
		}
		if len(seasons) != 1 || seasons[0].SeasonNumber != 1 || seasons[0].Overview != "TMDB overview" {
			t.Fatalf("seasons = %+v, want TVDB S1 filled by TMDB without TMDB S2", seasons)
		}
	})

	t.Run("third-party remote provider outside renumberIDKeys owns structure without union", func(t *testing.T) {
		anidb := providerStructure{
			slug:                 "anidb",
			seasonsAuthoritative: true,
			seasons:              []SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
			episodes:             []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "AniDB E1"}},
		}
		tmdb := providerStructure{
			slug:     "tmdb",
			episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Overview: "TMDB overview"}, {SeasonNumber: 1, EpisodeNumber: 2, Title: "TMDB extra"}},
		}
		s := makeTestProviderStructures([]string{"anidb", "tmdb"}, []string{"anidb", "tmdb"}, anidb, tmdb)
		_, episodes, listing, failed := mergeDefaultSeriesStructure(s, "anidb", "en")
		if failed || listing.slug != "anidb" {
			t.Fatalf("failed=%v listing=%+v, want anidb", failed, listing)
		}
		got := episodesByKey(episodes)
		if len(got) != 1 || got[structureKey{1, 1}].Overview != "TMDB overview" {
			t.Fatalf("episodes = %+v, want only AniDB 1x1 filled by TMDB", episodes)
		}
	})

	t.Run("local NFO extras stay kept while loadedSeasons tracks only remote structure seasons", func(t *testing.T) {
		nfo := providerStructure{
			slug:     "nfo",
			local:    true,
			episodes: []EpisodeResult{{SeasonNumber: 2, EpisodeNumber: 1, Title: "Local S2E1"}},
		}
		tvdb := providerStructure{
			slug:                 "tvdb",
			seasonsAuthoritative: true,
			seasons:              []SeasonResult{{SeasonNumber: 1}, {SeasonNumber: 2}},
			episodes:             []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "TVDB S1E1"}},
		}
		s := makeTestProviderStructures([]string{"nfo", "tvdb"}, []string{"nfo", "tvdb"}, nfo, tvdb)
		_, episodes, listing, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
		if failed {
			t.Fatal("failed = true, want false")
		}
		if fmt.Sprint(listing.loadedSeasons) != "[1]" {
			t.Fatalf("loadedSeasons = %v, want [1] (local NFO in season 2 must not mark season 2 loaded)", listing.loadedSeasons)
		}
		got := episodesByKey(episodes)
		if len(got) != 2 || got[structureKey{2, 1}].Title != "Local S2E1" {
			t.Fatalf("episodes = %+v, want TVDB 1x1 and NFO 2x1", episodes)
		}
	})
}

// A library whose Seasons chain lacks the episode structure provider still
// writes the Seasons chain's seasons, for the seasons the structure's
// episodes are in.
func TestMergeDefaultSeriesStructure_SeasonsFromSeasonChain(t *testing.T) {
	tvdb := providerStructure{slug: "tvdb", episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}}}
	tmdb := providerStructure{
		slug:                 "tmdb",
		seasonsAuthoritative: true,
		seasons:              []SeasonResult{{SeasonNumber: 1, Title: "TMDB Season 1"}, {SeasonNumber: 2, Title: "TMDB Season 2"}},
	}
	s := makeTestProviderStructures([]string{"tmdb"}, []string{"tvdb"}, tvdb, tmdb)
	seasons, _, listing, failed := mergeDefaultSeriesStructure(s, "tvdb", "en")
	if failed || listing.slug != "tvdb" {
		t.Fatalf("failed=%v listing=%+v, want tvdb", failed, listing)
	}
	if len(seasons) != 1 || seasons[0].Title != "TMDB Season 1" {
		t.Fatalf("seasons = %+v, want TMDB's season 1 only", seasons)
	}
}

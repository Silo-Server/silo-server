//nolint:goconst // Repeated provider IDs and episode titles make these fixtures readable.
package metadata

import (
	"context"
	"errors"
	"maps"
	"testing"
)

// Coordinate-only promotion keeps the year guard the score-based pick applies:
// a folder named "The Office (2005)" holding S01E01 and S02E01 must not match
// the 2001 show of the same title because it has both episodes (#5373).
// Within the guard's two-year window, or without a folder year, the
// coordinates still decide.
func TestValidateSeriesMatchByEpisodesKeepsTheYearGuard(t *testing.T) {
	t.Parallel()

	provider := &numberingProvider{slug: "tvdb", episodes: map[int][]int{1: {1}, 2: {1}}}
	candidates := []MatchCandidate{matchCand("The Office", 2001, "series", map[string]string{"tvdb": "78107"}, "tvdb")}
	for _, tc := range []struct {
		folderYear int
		want       bool
	}{
		{folderYear: 2005, want: false},
		{folderYear: 2003, want: true},
		{folderYear: 0, want: true},
	} {
		hints := &MatchHints{Title: "The Office", Year: tc.folderYear, Type: "series", AllGroupFilePaths: []string{
			"/tv/The Office/Season 01/The Office - S01E01.mp4",
			"/tv/The Office/Season 02/The Office - S02E01.mp4",
		}}
		winner, errs := validateSeriesMatchByEpisodes(context.Background(), hints, candidates, []Provider{provider}, "en")
		if len(errs) != 0 {
			t.Fatalf("folder year %d: errors %v", tc.folderYear, errs)
		}
		if got := winner != nil; got != tc.want {
			t.Errorf("folder year %d: matched = %v, want %v", tc.folderYear, got, tc.want)
		}
	}
}

// A Sportarr league has no TMDB, TVDB or IMDb ID, so only its own episode list
// can confirm it (#7030). It must stay out when a result with one of those IDs
// fits too: here both have the sampled episodes, and a tie would match neither.
// Leagues number every event of a year from 1, so numbers alone can't confirm
// files whose titles mostly name other events.
func TestValidateSeriesMatchByEpisodesChecksProviderOnlyCandidates(t *testing.T) {
	t.Parallel()

	league := matchCand("AEW", 2019, "series", map[string]string{"sportarr": "lg-000195"}, "sportarr")
	show := matchCand("AEW", 2019, "series", map[string]string{"tvdb": "363456"}, "tvdb")
	titleOnlyNFO := matchCand("AEW", 2019, "series", nil, "nfo")
	sampled := map[int][]int{2025: {125}, 2026: {90}}
	sameEvents := map[int]string{2025: "Collision #125 Christmas Collision", 2026: "Dynamite #362 Rebel Heart"}
	otherEvents := map[int]string{2025: "Dynamite #311 September To Remember", 2026: "All In London"}
	for _, tc := range []struct {
		name           string
		year           int
		files          []string
		candidates     []MatchCandidate
		leagueEpisodes map[int][]int
		leagueTitles   map[int]string
		wantSource     string
	}{
		{name: "league has the episodes", candidates: []MatchCandidate{league}, leagueEpisodes: sampled, leagueTitles: sameEvents, wantSource: "sportarr"},
		{name: "league has no titles yet", candidates: []MatchCandidate{league}, leagueEpisodes: sampled, wantSource: "sportarr"},
		{name: "league lacks an episode", candidates: []MatchCandidate{league}, leagueEpisodes: map[int][]int{2025: {125}}},
		{name: "files numbered another way", candidates: []MatchCandidate{league}, leagueEpisodes: sampled, leagueTitles: otherEvents},
		{name: "one title fits by chance", files: []string{"AEW - S2024E001 - Dynamite.mkv", "AEW - S2025E125 - Dynamite.mkv", "AEW - S2026E090 - Dynamite.mkv"},
			candidates: []MatchCandidate{league}, leagueEpisodes: map[int][]int{2024: {1}, 2025: {125}, 2026: {90}},
			leagueTitles: map[int]string{2024: "Collision #29", 2025: "Collision #125", 2026: "Dynamite #362"}},
		{name: "files have dates for titles", files: []string{"AEW - S2025E125 - 2025-12-27.mkv", "AEW - S2026E090 - 2026-09-09.mkv"},
			candidates: []MatchCandidate{league}, leagueEpisodes: sampled, leagueTitles: sameEvents, wantSource: "sportarr"},
		{name: "title-only NFO beside it", year: 2019, candidates: []MatchCandidate{titleOnlyNFO, league}, leagueEpisodes: sampled, leagueTitles: sameEvents, wantSource: "sportarr"},
		{name: "TVDB result fits too", candidates: []MatchCandidate{league, show}, leagueEpisodes: sampled, leagueTitles: sameEvents, wantSource: "tvdb"},
	} {
		if tc.files == nil {
			tc.files = []string{"AEW - S2025E125 - Collision 125.mkv", "AEW - S2026E090 - Dynamite 362.mkv"}
		}
		hints := &MatchHints{Title: "AEW", Year: tc.year, Type: "series"}
		for _, file := range tc.files {
			hints.AllGroupFilePaths = append(hints.AllGroupFilePaths, "/sports/AEW/"+file)
		}
		providers := []Provider{
			titledSeasonProvider{&numberingProvider{slug: "sportarr", episodes: tc.leagueEpisodes}, tc.leagueTitles},
			&numberingProvider{slug: "tvdb", episodes: sampled},
		}
		winner, errs := validateSeriesMatchByEpisodes(context.Background(), hints, tc.candidates, providers, "en")
		if len(errs) != 0 {
			t.Fatalf("%s: errors %v", tc.name, errs)
		}
		got := ""
		if winner != nil {
			got = winner.Sources[0]
		}
		if got != tc.wantSource {
			t.Errorf("%s: matched %q, want %q", tc.name, got, tc.wantSource)
		}
	}
}

// titledSeasonProvider gives every episode of a season the same title.
type titledSeasonProvider struct {
	*numberingProvider
	titles map[int]string
}

func (p titledSeasonProvider) GetEpisodes(ctx context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	episodes, err := p.numberingProvider.GetEpisodes(ctx, req)
	for i := range episodes {
		episodes[i].Title = p.titles[req.SeasonNumber]
	}
	return episodes, err
}

// episodeSearchProvider adds canned answers, by searched title, to
// numberingProvider. Like a real plugin it has no metadata without its own ID.
type episodeSearchProvider struct {
	*numberingProvider
	results     map[string]SearchResult
	err         error
	episodesErr error
}

func (p episodeSearchProvider) Search(_ context.Context, query SearchQuery) ([]SearchResult, error) {
	if result, ok := p.results[query.Title]; ok {
		return []SearchResult{result}, p.err
	}
	return nil, p.err
}

func (p episodeSearchProvider) GetMetadata(ctx context.Context, req MetadataRequest) (*MetadataResult, error) {
	if req.ProviderIDs[p.slug] == "" {
		return &MetadataResult{}, nil
	}
	return p.numberingProvider.GetMetadata(ctx, req)
}

func (p episodeSearchProvider) GetEpisodes(ctx context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	if p.episodesErr != nil {
		return nil, p.episodesErr
	}
	return p.numberingProvider.GetEpisodes(ctx, req)
}

// An unchecked result must not hide another one's failed episode lookup, which
// is what keeps a match known only to another provider waiting.
func TestValidateSeriesMatchByEpisodesReportsEveryFailure(t *testing.T) {
	t.Parallel()

	hints := &MatchHints{Title: "AEW", Type: "series", AllGroupFilePaths: []string{"/sports/AEW/Season 2026/AEW - S2026E090.mkv"}}
	candidates := []MatchCandidate{
		matchCand("AEW", 2019, "series", map[string]string{"imdb": "tt8740790"}, "other"),
		matchCand("AEW", 2020, "series", map[string]string{"tvdb": "363456"}, "tvdb"),
	}
	provider := episodeSearchProvider{numberingProvider: &numberingProvider{slug: "tvdb"}, episodesErr: errors.New("tvdb: server error 503 after 3 retries")}
	winner, errs := validateSeriesMatchByEpisodes(context.Background(), hints, candidates, []Provider{provider}, "en")
	if winner != nil || len(errs) != 1 {
		t.Fatalf("winner = %+v, errors = %v, want no winner and the TVDB error", winner, errs)
	}
}

// A league known only to Sportarr is matched last: not when another parsed
// title finds a TVDB series, and not while a failed TVDB search may hide one. A
// 404 is an answer. A failed search or episode lookup must leave the root
// retrying rather than parked.
func TestInitialMatchPrefersOtherProvidersOverProviderOnlySeries(t *testing.T) {
	t.Parallel()

	const alternateTitle = "All Elite Wrestling"
	episodes := map[int][]int{2025: {210}, 2026: {90}}
	for _, tc := range []struct {
		name        string
		tvdb        map[string]SearchResult
		tvdbErr     error
		episodesErr error
		wantOutcome MatchOutcome
		wantIDs     map[string]string
	}{
		{name: "TVDB has nothing", tvdbErr: errors.New("tvdb: HTTP 404: not found"),
			wantOutcome: MatchOutcomeMatched, wantIDs: map[string]string{"sportarr": "lg-000195"}},
		{name: "TVDB fails", tvdbErr: errors.New("tvdb: server error 503 after 3 retries"),
			wantOutcome: MatchOutcomeProviderTransient},
		{name: "Sportarr's episodes fail", episodesErr: errors.New("sportarr: server error 503 after 3 retries"),
			wantOutcome: MatchOutcomeProviderTransient},
		{name: "TVDB knows the alternate title", tvdb: map[string]SearchResult{alternateTitle: {
			Name: alternateTitle, Provider: "tvdb", ProviderIDs: map[string]string{"tvdb": "363456"},
		}}, wantOutcome: MatchOutcomeMatched, wantIDs: map[string]string{"tvdb": "363456"}},
	} {
		h := newTestHarness()
		h.service.seasonRepo = newFakeSeasonRepo()
		h.service.episodeRepo = newFakeEpisodeRepo()
		savedIDs := newFakeProviderIDRepo()
		h.service.providerIDRepo = savedIDs
		sportarr := &numberingProvider{slug: "sportarr", title: "AEW", episodes: episodes}
		result, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
			Hints: &MatchHints{
				Title: "AEW", Type: "series",
				AlternateIdentities: []MatchIdentityHint{{Title: alternateTitle, Source: "current_path"}},
				AllGroupFilePaths: []string{
					"/sports/AEW/Season 2025/AEW - S2025E210.mkv",
					"/sports/AEW/Season 2026/AEW - S2026E090.mkv",
				},
			},
			Language: "en",
			Mode:     ModeInitialMatch,
		}, []Provider{
			episodeSearchProvider{numberingProvider: &numberingProvider{slug: "tvdb", title: alternateTitle, episodes: episodes}, results: tc.tvdb, err: tc.tvdbErr},
			episodeSearchProvider{numberingProvider: sportarr, episodesErr: tc.episodesErr, results: map[string]SearchResult{"AEW": {
				Name: "AEW", Provider: "sportarr", ProviderIDs: map[string]string{"sportarr": "lg-000195"},
			}}},
		})
		if err != nil {
			t.Fatalf("%s: ProcessWithProviders: %v", tc.name, err)
		}
		if result == nil || result.Decision == nil || result.Decision.Outcome != tc.wantOutcome || result.Updated != (tc.wantIDs != nil) {
			t.Errorf("%s: result = %#v, want outcome %s", tc.name, result, tc.wantOutcome)
			continue
		}
		if got := savedIDs.lastReplace[result.ContentID]; !maps.Equal(got, tc.wantIDs) {
			t.Errorf("%s: saved IDs %v, want %v", tc.name, got, tc.wantIDs)
		}
	}
}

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
func TestValidateSeriesMatchByEpisodesChecksProviderOnlyCandidates(t *testing.T) {
	t.Parallel()

	hints := &MatchHints{Title: "AEW", Type: "series", AllGroupFilePaths: []string{
		"/sports/AEW/Season 2025/AEW - S2025E210 - Collision 125.mkv",
		"/sports/AEW/Season 2026/AEW - S2026E090 - Dynamite 362.mkv",
	}}
	league := matchCand("AEW", 2019, "series", map[string]string{"sportarr": "lg-000195"}, "sportarr")
	show := matchCand("AEW", 2019, "series", map[string]string{"tvdb": "363456"}, "tvdb")
	sampled := map[int][]int{2025: {210}, 2026: {90}}
	for _, tc := range []struct {
		name           string
		candidates     []MatchCandidate
		leagueEpisodes map[int][]int
		wantSource     string
	}{
		{name: "league has the episodes", candidates: []MatchCandidate{league}, leagueEpisodes: sampled, wantSource: "sportarr"},
		{name: "league lacks an episode", candidates: []MatchCandidate{league}, leagueEpisodes: map[int][]int{2025: {210}}},
		{name: "TVDB result fits too", candidates: []MatchCandidate{league, show}, leagueEpisodes: sampled, wantSource: "tvdb"},
	} {
		providers := []Provider{
			&numberingProvider{slug: "sportarr", episodes: tc.leagueEpisodes},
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

// episodeSearchProvider adds canned answers, by searched title, to
// numberingProvider. Like a real plugin it has no metadata without its own ID.
type episodeSearchProvider struct {
	*numberingProvider
	results map[string]SearchResult
	err     error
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

// A league known only to Sportarr is matched last: not when another parsed
// title finds a TVDB series, and not while a failed TVDB search may hide one,
// which must leave the root retrying rather than parked. A 404 is an answer.
func TestInitialMatchPrefersOtherProvidersOverProviderOnlySeries(t *testing.T) {
	t.Parallel()

	const alternateTitle = "All Elite Wrestling"
	episodes := map[int][]int{2025: {210}, 2026: {90}}
	for _, tc := range []struct {
		name        string
		tvdb        map[string]SearchResult
		tvdbErr     error
		wantOutcome MatchOutcome
		wantIDs     map[string]string
	}{
		{name: "TVDB has nothing", tvdbErr: errors.New("tvdb: HTTP 404: not found"),
			wantOutcome: MatchOutcomeMatched, wantIDs: map[string]string{"sportarr": "lg-000195"}},
		{name: "TVDB fails", tvdbErr: errors.New("tvdb: server error 503 after 3 retries"),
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
					"/sports/AEW/Season 2025/AEW - S2025E210 - Collision 125.mkv",
					"/sports/AEW/Season 2026/AEW - S2026E090 - Dynamite 362.mkv",
				},
			},
			Language: "en",
			Mode:     ModeInitialMatch,
		}, []Provider{
			episodeSearchProvider{numberingProvider: &numberingProvider{slug: "tvdb", title: alternateTitle, episodes: episodes}, results: tc.tvdb, err: tc.tvdbErr},
			episodeSearchProvider{numberingProvider: sportarr, results: map[string]SearchResult{"AEW": {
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

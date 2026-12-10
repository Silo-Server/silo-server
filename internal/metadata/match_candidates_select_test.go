package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

const (
	adventureTimeTestTitle = "Adventure Time"
	exampleSeriesTestTitle = "Example Series"
	localizedEnglishTitle  = "Jubei-chan: The Ninja Girl"
	localizedOriginalTitle = "十兵衛ちゃん"
	localizedTVDBID        = "tvdb-series-1"
	localizedTMDBID        = "tmdb-series-1"
	testAlternateAliasKind = "alternate"
	testNFOProvider        = "nfo"
)

// matchCand builds a MatchCandidate for selection tables.
func matchCand(title string, year int, contentType string, ids map[string]string, sources ...string) MatchCandidate {
	return MatchCandidate{Title: title, Year: year, ContentType: contentType, ProviderIDs: ids, Sources: sources}
}

// TestSelectInitialMatchCandidate_LoneNoYearMovie covers a movie folder without
// a year, such as "Big Hero 6", whose title search returns a single film. One
// source and an exact title score 63, below the lone-candidate bar of 70.
func TestSelectInitialMatchCandidate_LoneNoYearMovie(t *testing.T) {
	t.Parallel()

	tmdbID := map[string]string{testTMDBProvider: "177572"}
	cases := []struct {
		name      string
		hintTitle string
		hintType  string
		candidate MatchCandidate
		wantMatch bool
	}{
		{name: "dated film with the exact title", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie, wantMatch: true,
			candidate: matchCand("Big Hero 6", 2014, anchoredItemTypeMovie, tmdbID, testTMDBProvider)},
		{name: "dated film with bracketed provider year decoration", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie, wantMatch: true,
			candidate: matchCand("Big Hero 6 (2014)", 2014, anchoredItemTypeMovie, tmdbID, testTMDBProvider)},
		{name: "undated film", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie,
			candidate: matchCand("Big Hero 6", 0, anchoredItemTypeMovie, tmdbID, testTMDBProvider)},
		{name: "result without provider IDs", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie,
			candidate: matchCand("Big Hero 6", 2014, anchoredItemTypeMovie, map[string]string{}, testTMDBProvider)},
		{name: "near title", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie,
			candidate: matchCand("Big Hero", 2014, anchoredItemTypeMovie, tmdbID, testTMDBProvider)},
		{name: "bare trailing year in candidate title", hintTitle: "Fantasia", hintType: anchoredItemTypeMovie,
			candidate: matchCand("Fantasia 2000", 2000, anchoredItemTypeMovie, tmdbID, testTMDBProvider)},
		{name: "non-corroborating source only", hintTitle: "Big Hero 6", hintType: anchoredItemTypeMovie,
			candidate: matchCand("Big Hero 6", 2014, anchoredItemTypeMovie, tmdbID, testNFOProvider)},
		{name: "series", hintTitle: "Big Hero 6", hintType: anchoredItemTypeSeries,
			candidate: matchCand("Big Hero 6", 2014, anchoredItemTypeSeries, tmdbID, testTMDBProvider)},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			hints := &MatchHints{Title: tt.hintTitle, Type: tt.hintType}
			got, ok := selectInitialMatchCandidate(hints, []MatchCandidate{tt.candidate}, nil)
			if !tt.wantMatch {
				if ok || got != nil {
					t.Fatalf("expected no match, got winner %+v", got)
				}
				return
			}
			if !ok || got == nil || got.ProviderIDs[testTMDBProvider] != "177572" {
				t.Fatalf("winner = %+v (ok=%v), want tmdb 177572", got, ok)
			}
			if !slices.Contains(got.MatchReasons, "sole_exact_title") {
				t.Fatalf("MatchReasons = %v, want sole_exact_title", got.MatchReasons)
			}
		})
	}
}

type loneNoYearTestProvider struct {
	slug    string
	search  func(SearchQuery) ([]SearchResult, error)
	details *MetadataResult
}

func (p *loneNoYearTestProvider) Slug() string       { return p.slug }
func (p *loneNoYearTestProvider) Name() string       { return p.slug }
func (p *loneNoYearTestProvider) ForTypes() []string { return []string{anchoredItemTypeMovie} }
func (p *loneNoYearTestProvider) Search(_ context.Context, q SearchQuery) ([]SearchResult, error) {
	return p.search(q)
}
func (p *loneNoYearTestProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	if req.ProviderIDs[p.slug] == "" {
		return nil, nil
	}
	return p.details, nil
}

type loneNoYearPipelineCase struct {
	name        string
	hints       *MatchHints
	providers   []Provider
	wantUpdated bool
	wantOutcome MatchOutcome
}

func runLoneNoYearPipelineCases(t *testing.T, cases []loneNoYearPipelineCase) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newTestHarness()
			result, err := harness.service.ProcessWithProviders(context.Background(), ProcessRequest{
				Mode: ModeInitialMatch, Hints: tt.hints,
			}, tt.providers)
			if err != nil {
				t.Fatalf("ProcessWithProviders() error = %v", err)
			}
			if gotUpdated := result != nil && result.Updated; gotUpdated != tt.wantUpdated {
				t.Fatalf("Updated = %v, want %v (result=%#v)", gotUpdated, tt.wantUpdated, result)
			}
			if tt.wantOutcome != "" && (result == nil || result.Decision == nil || result.Decision.Outcome != tt.wantOutcome) {
				t.Fatalf("decision = %#v, want outcome %q", result, tt.wantOutcome)
			}
		})
	}
}

func loneMovieProvider(slug, matchTitle string, matchYear int, resultTitle string, resultYear int, id string) *loneNoYearTestProvider {
	return &loneNoYearTestProvider{
		slug: slug,
		search: func(q SearchQuery) ([]SearchResult, error) {
			if (matchTitle != "" && q.Title != matchTitle) || (matchYear >= 0 && q.Year != matchYear) {
				return nil, nil
			}
			return []SearchResult{{Name: resultTitle, Year: resultYear, Provider: slug, ProviderIDs: map[string]string{slug: id}}}, nil
		},
		details: &MetadataResult{HasMetadata: true, Title: resultTitle, Year: resultYear, ProviderIDs: map[string]string{slug: id}},
	}
}

func TestInitialMatchPipeline_LoneNoYearMovieAlternateGuards(t *testing.T) {
	t.Parallel()

	bladeRunnerAlternates := queuedMatchIdentityAlternates(
		&models.MediaFile{FilePath: "/movies/Blade Runner (1982)/Blade Runner 2049.mkv"},
		&skeletonResult{Title: "Blade Runner", Year: 1982, Type: anchoredItemTypeMovie, ObservedRootPath: "/movies/Blade Runner (1982)"},
		"/movies",
	)
	runLoneNoYearPipelineCases(t, []loneNoYearPipelineCase{
		{
			name: "dated movie rejects yearless filename alternate",
			hints: &MatchHints{
				Title: "Remake", Year: 2026, Type: anchoredItemTypeMovie,
				AlternateIdentities: []MatchIdentityHint{{Title: "Remake", Year: 0, Source: "filename"}},
			},
			providers: []Provider{loneMovieProvider(testTMDBProvider, "Remake", -1, "Remake", 1995, "995")},
		},
		{
			name: "numeric title alternate still matches undated movie",
			hints: &MatchHints{
				Title: "Blade Runner", Year: 2049, Type: anchoredItemTypeMovie,
				AlternateIdentities: []MatchIdentityHint{{Title: "Blade Runner 2049", Year: 0, Source: "numeric_title"}},
			},
			providers:   []Provider{loneMovieProvider(testTMDBProvider, "Blade Runner 2049", 0, "Blade Runner 2049", 2017, "335984")},
			wantUpdated: true,
			wantOutcome: MatchOutcomeMatched,
		},
		{
			name: "folder year blocks mismatched numeric title alternate",
			hints: &MatchHints{
				Title: "Blade Runner", Year: 1982, Type: anchoredItemTypeMovie,
				AlternateIdentities: bladeRunnerAlternates,
			},
			providers: []Provider{loneMovieProvider(testTMDBProvider, "Blade Runner 2049", 0, "Blade Runner 2049", 2017, "335984")},
		},
	})
}

func TestInitialMatchPipeline_LoneNoYearMovieProviderErrorGuards(t *testing.T) {
	t.Parallel()

	failingProvider := func(matchTitle string, err error) *loneNoYearTestProvider {
		return &loneNoYearTestProvider{
			slug: testTMDBProvider,
			search: func(q SearchQuery) ([]SearchResult, error) {
				if matchTitle != "" && q.Title != matchTitle {
					return nil, nil
				}
				return nil, err
			},
		}
	}
	dune1984 := loneMovieProvider(testTVDBProvider, "", -1, "Dune", 1984, "1984")
	runLoneNoYearPipelineCases(t, []loneNoYearPipelineCase{
		{
			name:        "transient error on another remote provider blocks lone match",
			hints:       &MatchHints{Title: "Dune", Type: anchoredItemTypeMovie},
			providers:   []Provider{failingProvider("", errors.New("provider returned HTTP 503")), dune1984},
			wantOutcome: MatchOutcomeProviderTransient,
		},
		{
			name:        "unhealthy restarting remote provider blocks lone match",
			hints:       &MatchHints{Title: "Dune", Type: anchoredItemTypeMovie},
			providers:   []Provider{failingProvider("", fmt.Errorf("%w: resident plugin installation 1 is backoff", pluginhost.ErrPluginUnhealthy)), dune1984},
			wantOutcome: MatchOutcomeProviderTransient,
		},
		{
			name: "primary transient error carries into alternate lone match",
			hints: &MatchHints{
				Title: "Dune", Type: anchoredItemTypeMovie,
				AlternateIdentities: []MatchIdentityHint{{Title: "Dune Alternate", Year: 0, Source: "filename"}},
			},
			providers: []Provider{
				failingProvider("Dune", errors.New("provider returned HTTP 503")),
				loneMovieProvider(testTVDBProvider, "Dune Alternate", -1, "Dune Alternate", 1984, "1984"),
			},
			wantOutcome: MatchOutcomeProviderTransient,
		},
	})
}

//nolint:goconst // Keep the production-shaped provider fixtures readable in place.
func TestSelectInitialMatchCandidate_MissingYearConsensusAllowsResolvedCanonicalIDConflict(t *testing.T) {
	hints := &MatchHints{Title: exampleSeriesTestTitle, Type: anchoredItemTypeSeries}
	candidates := NormalizeCandidatesForLanguage([]SearchResult{
		{
			Name:     exampleSeriesTestTitle,
			Year:     2021,
			Provider: testTVDBProvider,
			ProviderIDs: map[string]string{
				testIMDBProvider: "tt0000101",
				testTMDBProvider: "101",
				testTVDBProvider: "201",
			},
		},
		{
			Name:     exampleSeriesTestTitle,
			Year:     2021,
			Provider: testTMDBProvider,
			ProviderIDs: map[string]string{
				testIMDBProvider: "tt0000101",
				testTMDBProvider: "101",
				testTVDBProvider: "999",
			},
		},
		{
			Name:        exampleSeriesTestTitle,
			Year:        1991,
			Provider:    testTMDBProvider,
			ProviderIDs: map[string]string{testTMDBProvider: "102"},
		},
	}, anchoredItemTypeSeries, "en")
	if len(candidates) != 2 {
		t.Fatalf("NormalizeCandidatesForLanguage() returned %d candidates, want 2", len(candidates))
	}
	if candidates[0].ProviderIDs[testTVDBProvider] != "" || candidates[0].ConfirmedProviderIDs[testTVDBProvider] != "201" {
		t.Fatalf("resolved TVDB identity = provider:%q confirmed:%q", candidates[0].ProviderIDs[testTVDBProvider], candidates[0].ConfirmedProviderIDs[testTVDBProvider])
	}

	got, ok := selectInitialMatchCandidate(hints, candidates, nil)
	if !ok || got == nil || got.ConfirmedProviderIDs[testTVDBProvider] != "201" {
		t.Fatalf("resolved canonical ID conflict was not retained: ok=%v candidate=%+v", ok, got)
	}
}

//nolint:goconst // Repeated titles and provider keys keep scoring fixtures explicit.
package metadata

import (
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestRegionalTitleFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, requested, title, language string
		aliases                          []TitleAlias
		want                             string
		fallback                         bool
	}{
		{"embedded translation repeated as an alias", "pt-BR", "Amigos", "pt",
			[]TitleAlias{{Title: "Amigos", Language: "pt"}}, "Amigos", true},
		{"translation only from the endpoint", "pt-BR", "Amigos", "pt", nil, "Amigos", true},
		{"exact region after other aliases", "pt-BR", "Amigos", "pt",
			[]TitleAlias{{Title: "Amigos", Language: "pt-PT"}, {Title: "Amigos do Brasil", Language: "pt_BR"}}, "Amigos do Brasil", false},
		{"other script", "zh-Hans", "六人行", "zh",
			[]TitleAlias{{Title: "六人行", Language: "zhtw"}}, "六人行", true},
		{"foreign fallback with a translated alias", "pt-BR", "Friends", "en",
			[]TitleAlias{{Title: "Amigos", Language: "pt"}}, "Amigos", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := SearchResult{
				Name: tc.title, TitleLanguage: tc.language, TitleIsFallback: true, TitleAliases: tc.aliases,
				OriginalTitle: "Friends", OriginalLanguage: "en", Provider: testTVDBProvider,
			}
			candidate := NormalizeCandidatesForLanguage([]SearchResult{result}, "movie", tc.requested)[0]
			merged := &MetadataResult{}
			mergePreferredTitleMetadata(merged, &MetadataResult{
				Title: result.Name, TitleLanguage: result.TitleLanguage, TitleIsFallback: true, TitleAliases: result.TitleAliases,
				OriginalTitle: result.OriginalTitle, OriginalLanguage: result.OriginalLanguage,
			}, tc.requested, result.Provider, true)
			if candidate.Title != tc.want || candidate.TitleIsFallback != tc.fallback ||
				merged.Title != tc.want || itemTitleMissing(merged, tc.requested) != tc.fallback {
				t.Fatalf("search %q (fallback %v), metadata %q (fallback %v), want %q (fallback %v)",
					candidate.Title, candidate.TitleIsFallback, merged.Title, merged.TitleIsFallback, tc.want, tc.fallback)
			}
		})
	}
}

func TestSelectRefreshMatchCandidate_TrustedIDCoverage(t *testing.T) {
	item := &models.MediaItem{Title: "The Matrix", Year: 1999, Type: "movie", TmdbID: "603", ImdbID: "tt0133093"}
	tests := []struct {
		name        string
		providerIDs map[string]string
		wantMatch   bool
	}{
		{name: "accepts candidate with partial trusted-ID coverage", providerIDs: map[string]string{"tmdb": "603"}, wantMatch: true},
		{name: "rejects candidate without trusted-ID matches", providerIDs: map[string]string{}},
		{name: "rejects conflicting trusted-ID candidate", providerIDs: map[string]string{"tmdb": "603", "imdb": "tt9999999"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hints := refreshMatchHints(item, storedIdentityProviderIDs(item), nil, 0)
			winner, ok := selectInitialMatchCandidate(hints, []MatchCandidate{{
				Title:       "The Matrix",
				Year:        1999,
				ContentType: "movie",
				ProviderIDs: tt.providerIDs,
				Sources:     []string{"tmdb"},
			}}, nil)
			if tt.wantMatch && (!ok || winner == nil) {
				t.Fatalf("expected candidate to be accepted")
			}
			if !tt.wantMatch && (ok || winner != nil) {
				t.Fatalf("expected candidate to be rejected, got %+v", winner)
			}
		})
	}
}

// Several providers can return the same title and year for different films.
// Keep the cost of comparing repeated spellings bounded without resolving the tie.
func TestAutomaticMatchAllocationBudget(t *testing.T) {
	hints := &MatchHints{Title: "The Island", Year: 2021, Type: "movie"}
	var candidates []MatchCandidate
	for _, id := range []string{"11", "12", "13", "14", "15", "16", "17", "18"} {
		candidates = append(candidates, MatchCandidate{
			Title: hints.Title, OriginalTitle: hints.Title, Year: hints.Year,
			ContentType: hints.Type, Sources: []string{"tmdb"}, ProviderIDs: map[string]string{"tmdb": id},
			TitleAliases: []TitleAlias{{Title: hints.Title, Language: "en"}},
		})
	}
	allocs := testing.AllocsPerRun(10, func() {
		if _, ok, rejected := selectInitialMatch(hints, candidates, nil); ok || rejected.rule != MatchRejectionAmbiguous {
			t.Fatalf("expected an ambiguous match, got ok=%v, rejection=%v", ok, rejected.rule)
		}
	})
	if allocs > 100 {
		t.Fatalf("automatic selection allocated %.0f times, want at most 100", allocs)
	}
}

func TestProviderIDAllocationBudget(t *testing.T) {
	for _, tc := range []struct {
		valid, blank, maxAllocs int
	}{
		{30, 0, 6},   // Repeated growth when many providers supplied IDs.
		{1, 1024, 3}, // Reserving buckets for every discarded ID.
	} {
		ids := make(map[string]string)
		for i := range tc.valid + tc.blank {
			key := "external" + strconv.Itoa(i)
			if i < tc.valid {
				ids[key] = "value"
			} else {
				ids[key] = " "
			}
		}
		allocs := testing.AllocsPerRun(50, func() {
			if got := sanitizeCandidateProviderIDs(ids); len(got) != tc.valid {
				t.Fatalf("kept %d provider IDs, want %d", len(got), tc.valid)
			}
		})
		if allocs > float64(tc.maxAllocs) {
			t.Errorf("cleaning %d valid and %d blank IDs allocated %.0f times, want at most %d", tc.valid, tc.blank, allocs, tc.maxAllocs)
		}
	}
}

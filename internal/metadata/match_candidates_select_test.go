package metadata

import (
	"slices"
	"testing"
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

// TestSelectInitialMatchCandidate_SingleProviderExactTie covers one provider
// returning different works that share the folder's exact title and year. Only
// a unique literal spelling settles the tie at search time; identical spellings
// stay ambiguous so downstream runtime or episode validation can decide.
func TestSelectInitialMatchCandidate_SingleProviderExactTie(t *testing.T) {
	t.Parallel()

	result := func(title string, year int, id string) SearchResult {
		return SearchResult{
			Name: title, Year: year, Provider: testTMDBProvider,
			ProviderIDs: map[string]string{testTMDBProvider: id},
			Overview:    "Overview " + id, ImageURL: "https://image.example/" + id + ".jpg",
		}
	}
	cases := []struct {
		name    string
		hints   MatchHints
		results []SearchResult
		wantID  string // empty: ambiguous
	}{
		{name: "identical title and year stays ambiguous without runtime evidence", hints: MatchHints{Title: "Arrival", Year: 2016, Type: "movie"},
			results: []SearchResult{result("Arrival", 2016, "329865"), result("Arrival", 2016, "472349")}},
		{name: "literal spelling beats an earlier numeric spelling", hints: MatchHints{Title: "Nine", Year: 2009, Type: "movie"},
			results: []SearchResult{result("9", 2009, "12244"), result("Nine", 2009, "22894")}, wantID: "22894"},
		{name: "series exact tie stays ambiguous for episode validator", hints: MatchHints{Title: "Ghosts", Year: 2021, Type: "series"},
			results: []SearchResult{result("Ghosts", 2021, "100"), result("Ghosts", 2021, "200")}},
		{name: "cross reference does not make a tie come from two providers", hints: MatchHints{Title: "Arrival", Year: 2016, Type: "movie"},
			results: []SearchResult{
				{Name: "Arrival", Year: 2016, Provider: testTVDBProvider, ProviderIDs: map[string]string{testTVDBProvider: "100", testTMDBProvider: "101"}},
				{Name: "Arrival", Year: 2016, Provider: testTVDBProvider, ProviderIDs: map[string]string{testTVDBProvider: "200"}},
			}},
		{name: "no folder year", hints: MatchHints{Title: "Arrival", Type: "movie"},
			results: []SearchResult{result("Arrival", 2016, "329865"), result("Arrival", 2016, "472349")}},
		{name: "second provider in the tie", hints: MatchHints{Title: "Arrival", Year: 2016, Type: "movie"},
			results: []SearchResult{result("Arrival", 2016, "329865"), result("Arrival", 2016, "472349"),
				{Name: "Arrival", Year: 2016, Provider: testTVDBProvider, ProviderIDs: map[string]string{testTVDBProvider: "555"}}}},
		{name: "fuzzy titles", hints: MatchHints{Title: "Arrival", Year: 2016, Type: "movie"},
			results: []SearchResult{result("The Arrival", 2016, "1"), result("An Arrival", 2016, "2")}},
		{name: "localized alias does not block primary literal title", hints: MatchHints{Title: "Nine", Year: 2009, Type: "movie"},
			results: []SearchResult{
				{
					Name: "9 (FR)", TitleLanguage: "fr", OriginalTitle: "9", Year: 2009,
					Provider:     testTMDBProvider,
					ProviderIDs:  map[string]string{testTMDBProvider: "12244"},
					TitleAliases: []TitleAlias{{Title: "Nine", Language: "en"}},
					ImageURL:     "tmdb://poster.jpg", Overview: "Overview.",
				},
				result("Nine", 2009, "22894"),
			}, wantID: "22894"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			candidates := NormalizeCandidatesForLanguage(tc.results, tc.hints.Type, "en")
			winner, ok := selectInitialMatchCandidate(&tc.hints, candidates, []string{testTMDBProvider})
			switch {
			case tc.wantID == "" && ok:
				t.Fatalf("matched %v, want ambiguous", winner.ProviderIDs)
			case tc.wantID != "" && (!ok || winner.ProviderIDs[testTMDBProvider] != tc.wantID):
				t.Fatalf("winner = %v (ok %v), want tmdb %s", winner, ok, tc.wantID)
			}
		})
	}
}

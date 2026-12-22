package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// TestInitialMatchFallsBackToEnglishTitles covers a folder named in English in
// a library with another metadata language. Search results carry only the
// library-language and original titles, so the folder's title is missing from
// them. Searches are recorded as "language:title" because each one costs a
// provider request.
//
//nolint:funlen // One table of the fallback's rules over the same few works.
func TestInitialMatchFallsBackToEnglishTitles(t *testing.T) {
	t.Parallel()
	row := func(id, language, title string) SearchResult {
		return SearchResult{
			Name: title, TitleLanguage: language, OriginalTitle: "原題" + id, OriginalLanguage: "ja",
			Year: 2022, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: id},
		}
	}
	// Each work answers in Russian or English, whatever title was searched.
	works := func(ids ...string) func(string, string) ([]SearchResult, error) {
		return func(language, _ string) ([]SearchResult, error) {
			var out []SearchResult
			for _, id := range ids {
				title := "Человек-фонарь"
				if language == "en" {
					title = "Lantern Man"
				}
				out = append(out, row(id, language, title))
			}
			return out, nil
		}
	}
	// A second provider that answers in Russian and fails in English.
	englishOutage := func(q SearchQuery) ([]SearchResult, error) {
		if q.Language == "en" {
			return nil, errors.New("tvdb: server error 503 after 3 retries")
		}
		return []SearchResult{{
			Name: "Фонарщик", Year: 2021, Provider: testTVDBProvider, ProviderIDs: map[string]string{testTVDBProvider: "9"},
		}}, nil
	}
	hints := func(kind string) *MatchHints { return &MatchHints{Title: "Lantern Man", Year: 2022, Type: kind} }

	cases := []struct {
		name         string
		language     string
		hints        *MatchHints
		search       func(language, title string) ([]SearchResult, error)
		rival        func(SearchQuery) ([]SearchResult, error) // a second provider
		wantOutcome  MatchOutcome
		wantTitle    string // the matched candidate's title
		wantSearches []string
	}{
		{
			name: "series", language: "ru", hints: hints("series"), search: works("1"),
			wantOutcome: MatchOutcomeMatched, wantTitle: "Человек-фонарь",
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "movie", language: "ru", hints: hints("movie"), search: works("1"),
			wantOutcome: MatchOutcomeMatched, wantTitle: "Человек-фонарь",
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "library-language match asks once", language: "ru",
			hints:  &MatchHints{Title: "Человек-фонарь", Year: 2022, Type: "movie"},
			search: works("1"), wantOutcome: MatchOutcomeMatched, wantTitle: "Человек-фонарь",
			wantSearches: []string{"ru:Человек-фонарь"},
		},
		{
			name: "English library asks once", language: "en",
			hints:  &MatchHints{Title: "Unrelated", Year: 2022, Type: "movie"},
			search: works("1"), wantOutcome: MatchOutcomeCandidateRejected,
			wantSearches: []string{"en:Unrelated"},
		},
		{
			name: "two works sharing the English title stay unmatched", language: "ru", hints: hints("movie"),
			search: works("1", "2"), wantOutcome: MatchOutcomeCandidateRejected,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "provider without title languages keeps the library title", language: "ru", hints: hints("movie"),
			search: func(language, title string) ([]SearchResult, error) {
				out, err := works("1")(language, title)
				if language == "en" {
					out[0].TitleLanguage = ""
				} else {
					out[0].Name, out[0].TitleLanguage, out[0].TitleIsFallback = out[0].OriginalTitle, "ja", true
				}
				return out, err
			},
			wantOutcome: MatchOutcomeMatched, wantTitle: "原題1",
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "English result without a provider ID can't be the match", language: "ru", hints: hints("movie"),
			search: func(language, title string) ([]SearchResult, error) {
				out, err := works("1")(language, title)
				out[0].ProviderIDs = nil
				return out, err
			},
			wantOutcome:  MatchOutcomeCandidateRejected,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "failed English search is retried later", language: "ru", hints: hints("movie"),
			search: func(language, title string) ([]SearchResult, error) {
				if language == "en" {
					return nil, errors.New("tmdb: server error 503 after 3 retries")
				}
				return works("1")(language, title)
			},
			wantOutcome:  MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			// The second provider's work may carry the same English title.
			name: "English match waits while a rival's titles are missing", language: "ru", hints: hints("movie"),
			search:       works("1"),
			rival:        englishOutage,
			wantOutcome:  MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			// Work 1's details list the folder's title, but work 2 is the one
			// called that in English.
			name: "alias match waits for the failed half of the English search", language: "ru",
			hints: &MatchHints{Title: "Laternenmann", Year: 2022, Type: "movie"},
			search: func(language, title string) ([]SearchResult, error) {
				out, err := works("1")(language, title)
				if language == "en" {
					out = append(out, row("2", "en", "Laternenmann"))
				}
				return out, err
			},
			rival:        englishOutage,
			wantOutcome:  MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Laternenmann", "en:Laternenmann"},
		},
		{
			name: "work found only by a partly failed English search waits too", language: "ru",
			hints: &MatchHints{Title: "Laternenmann", Year: 2022, Type: "movie"},
			search: func(language, title string) ([]SearchResult, error) {
				if language != "en" {
					return nil, nil
				}
				return works("1")(language, title)
			},
			rival:        englishOutage,
			wantOutcome:  MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Laternenmann", "en:Laternenmann"},
		},
		{
			name: "alternate identity", language: "ru",
			hints: &MatchHints{
				Title: "Disc One", Year: 2022, Type: "movie",
				AlternateIdentities: []MatchIdentityHint{{Title: "Lantern Man", Year: 2022, Source: "filename"}},
			},
			search: func(language, title string) ([]SearchResult, error) {
				if title == "Disc One" {
					return nil, nil
				}
				return works("1")(language, title)
			},
			wantOutcome: MatchOutcomeMatched, wantTitle: "Человек-фонарь",
			wantSearches: []string{"ru:Disc One", "ru:Lantern Man", "en:Disc One", "en:Lantern Man"},
		},
		{
			// The provider's details list the folder's regional title, which
			// outranks an English match for the weaker filename guess.
			name: "primary alias comes before an English alternate", language: "ru",
			hints: &MatchHints{
				Title: "Laternenmann", Year: 2022, Type: "movie",
				AlternateIdentities: []MatchIdentityHint{{Title: "Lantern Man", Year: 2022, Source: "filename"}},
			},
			search: works("1"), wantOutcome: MatchOutcomeMatched, wantTitle: "Человек-фонарь",
			wantSearches: []string{"ru:Laternenmann", "ru:Lantern Man", "en:Laternenmann"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var searches []string
			provider := &loneNoYearTestProvider{
				slug: testTMDBProvider,
				search: func(q SearchQuery) ([]SearchResult, error) {
					searches = append(searches, q.Language+":"+q.Title)
					return tc.search(q.Language, q.Title)
				},
				details: &MetadataResult{
					HasMetadata: true, Title: "Человек-фонарь", Year: 2022,
					TitleAliases: []TitleAlias{{Title: "Laternenmann"}}, TitleAliasesComplete: true,
				},
			}
			providers := []Provider{provider}
			if tc.rival != nil {
				providers = append(providers, &loneNoYearTestProvider{slug: testTVDBProvider, search: tc.rival})
			}
			result, err := newTestHarness().service.ProcessWithProviders(context.Background(), ProcessRequest{
				Mode: ModeInitialMatch, Hints: tc.hints, Language: tc.language,
			}, providers)
			if err != nil {
				t.Fatal(err)
			}
			if result == nil || result.Decision == nil || result.Decision.Outcome != tc.wantOutcome {
				t.Fatalf("result = %+v, want outcome %q", result, tc.wantOutcome)
			}
			if tc.wantTitle != "" && result.Decision.TopCandidates[0].Title != tc.wantTitle {
				t.Fatalf("matched candidate = %+v, want title %q", result.Decision.TopCandidates[0], tc.wantTitle)
			}
			if !slices.Equal(searches, tc.wantSearches) {
				t.Fatalf("searches = %q, want %q", searches, tc.wantSearches)
			}
		})
	}
}

// languageEpisodeProvider names its one series and the episodes of its one
// season in the language asked for.
type languageEpisodeProvider struct {
	loneNoYearTestProvider
	episodeLanguages []string
}

func (p *languageEpisodeProvider) GetSeasons(context.Context, SeasonsRequest) ([]SeasonResult, error) {
	return []SeasonResult{{SeasonNumber: 1}}, nil
}

func (p *languageEpisodeProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	p.episodeLanguages = append(p.episodeLanguages, req.Language)
	titles := []string{"Первый огонь", "Долгая ночь", "Последняя искра"}
	if req.Language == "en" {
		titles = []string{"First Flame", "The Long Night", "Last Spark"}
	}
	episodes := make([]EpisodeResult, len(titles))
	for i, title := range titles {
		episodes[i] = EpisodeResult{SeasonNumber: 1, EpisodeNumber: i + 1, Title: title}
	}
	return episodes, nil
}

// A series folder without a year needs its episode titles to confirm the
// match, and files named in English only agree with English episode titles,
// even when the library-language search already returned the English name.
func TestInitialMatchComparesEnglishEpisodeTitles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		files       []string
		wantOutcome MatchOutcome
		wantEnglish bool // English episode titles were requested
	}{
		{"files named after episodes", []string{"S01E01 - First Flame", "S01E02 - The Long Night", "S01E03 - Last Spark"}, MatchOutcomeMatched, true},
		{"numbered files have no titles to compare", []string{"S01E01", "S01E02", "S01E03"}, MatchOutcomeCandidateRejected, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &languageEpisodeProvider{loneNoYearTestProvider: loneNoYearTestProvider{
				slug: testTMDBProvider,
				search: func(SearchQuery) ([]SearchResult, error) {
					return []SearchResult{{
						Name: "Lantern Man", TitleLanguage: "en", Year: 2022, Provider: testTMDBProvider,
						ProviderIDs: map[string]string{testTMDBProvider: "1"},
					}}, nil
				},
				details: &MetadataResult{HasMetadata: true, Title: "Человек-фонарь", Year: 2022},
			}}
			hints := &MatchHints{Title: "Lantern Man", Type: "series"}
			for _, file := range tc.files {
				hints.AllGroupFilePaths = append(hints.AllGroupFilePaths, "/tv/Lantern Man/Season 01/Lantern Man - "+file+".mkv")
			}
			service := newTestHarness().service
			service.seasonRepo, service.episodeRepo = newFakeSeasonRepo(), newFakeEpisodeRepo()
			result, err := service.ProcessWithProviders(context.Background(), ProcessRequest{
				Mode: ModeInitialMatch, Language: "ru", Hints: hints,
			}, []Provider{provider})
			if err != nil {
				t.Fatal(err)
			}
			if result == nil || result.Decision == nil || result.Decision.Outcome != tc.wantOutcome {
				t.Fatalf("result = %+v, want outcome %q", result, tc.wantOutcome)
			}
			if got := slices.Contains(provider.episodeLanguages, "en"); got != tc.wantEnglish {
				t.Fatalf("episode titles requested in %q, want English requested = %t", provider.episodeLanguages, tc.wantEnglish)
			}
		})
	}
}

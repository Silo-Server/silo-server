package metadata

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
)

// languageTitleProvider answers searches with titles in the language asked for,
// as the TMDB plugin does. Its details list one more, regional title.
type languageTitleProvider struct {
	slug     string
	search   func(language, title string) ([]SearchResult, error)
	searches []string // "language:title" per search
}

func (p *languageTitleProvider) Slug() string { return p.slug }
func (p *languageTitleProvider) Name() string { return p.slug }

func (p *languageTitleProvider) Search(_ context.Context, q SearchQuery) ([]SearchResult, error) {
	p.searches = append(p.searches, q.Language+":"+q.Title)
	return p.search(q.Language, q.Title)
}

func (p *languageTitleProvider) GetMetadata(context.Context, MetadataRequest) (*MetadataResult, error) {
	return &MetadataResult{
		HasMetadata: true, Title: "Человек-фонарь", Year: 2022,
		TitleAliases: []TitleAlias{{Title: "Laternenmann"}}, TitleAliasesComplete: true,
	}, nil
}

func (p *languageTitleProvider) GetSeasons(context.Context, SeasonsRequest) ([]SeasonResult, error) {
	return []SeasonResult{{SeasonNumber: 1}}, nil
}

func (p *languageTitleProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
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

// lanternMen is a search that finds these works under every title. They share
// their Russian and English names.
func lanternMen(ids ...string) func(language, title string) ([]SearchResult, error) {
	return func(language, _ string) ([]SearchResult, error) {
		title := "Человек-фонарь"
		if language == "en" {
			title = "Lantern Man"
		}
		var out []SearchResult
		for _, id := range ids {
			out = append(out, SearchResult{
				Name: title, TitleLanguage: language, OriginalTitle: "原題" + id, OriginalLanguage: "ja",
				Year: 2022, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: id},
			})
		}
		return out, nil
	}
}

// A folder named in English in a library with another metadata language matches
// by the English titles, under the same rules as in an English library.
// Searches are compared because each one costs a provider request.
func TestInitialMatchFallsBackToEnglishTitles(t *testing.T) {
	t.Parallel()
	// A second provider that answers in Russian and fails in English.
	englishOutage := func(language, _ string) ([]SearchResult, error) {
		if language == "en" {
			return nil, errors.New("tvdb: server error 503 after 3 retries")
		}
		return nil, nil
	}
	exceptDiscOne := func(language, title string) ([]SearchResult, error) {
		if title == "Disc One" {
			return nil, nil
		}
		return lanternMen("1")(language, title)
	}
	movie := func(title string, alternates ...string) *MatchHints {
		hints := &MatchHints{Title: title, Year: 2022, Type: "movie"}
		for _, alternate := range alternates {
			hints.AlternateIdentities = append(hints.AlternateIdentities, MatchIdentityHint{Title: alternate, Year: 2022, Source: "filename"})
		}
		return hints
	}

	for _, tc := range []struct {
		name         string
		language     string
		hints        *MatchHints
		search       func(language, title string) ([]SearchResult, error)
		rival        func(language, title string) ([]SearchResult, error) // a second provider
		wantOutcome  MatchOutcome
		wantSearches []string
	}{
		{
			name: "English folder name", language: "ru", hints: movie("Lantern Man"), search: lanternMen("1"),
			wantOutcome: MatchOutcomeMatched, wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			// A match in the library's language stands, even one by file name.
			name: "library-language match is not searched again", language: "ru", hints: movie("Disc One", "Человек-фонарь"),
			search: exceptDiscOne, wantOutcome: MatchOutcomeMatched,
			wantSearches: []string{"ru:Disc One", "ru:Человек-фонарь"},
		},
		{
			name: "English library searches once", language: "en", hints: movie("Unrelated"), search: lanternMen("1"),
			wantOutcome: MatchOutcomeCandidateRejected, wantSearches: []string{"en:Unrelated"},
		},
		{
			name: "book searches once", language: "ru", hints: &MatchHints{Title: "Lantern Man", Year: 2022, Type: "ebook"},
			search: lanternMen("1"), wantOutcome: MatchOutcomeCandidateRejected, wantSearches: []string{"ru:Lantern Man"},
		},
		{
			name: "two works sharing the English title stay unmatched", language: "ru", hints: movie("Lantern Man"),
			search: lanternMen("1", "2"), wantOutcome: MatchOutcomeCandidateRejected,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			// The failed provider may know another work by this title.
			name: "English match waits while a provider is failing", language: "ru", hints: movie("Lantern Man"),
			search: lanternMen("1"), rival: englishOutage, wantOutcome: MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
		{
			name: "so does a match by the details' titles", language: "ru", hints: movie("Laternenmann"),
			search: lanternMen("1"), rival: englishOutage, wantOutcome: MatchOutcomeProviderTransient,
			wantSearches: []string{"ru:Laternenmann", "en:Laternenmann"},
		},
		{
			name: "file name", language: "ru", hints: movie("Disc One", "Lantern Man"),
			search: exceptDiscOne, wantOutcome: MatchOutcomeMatched,
			wantSearches: []string{"ru:Disc One", "ru:Lantern Man", "en:Disc One", "en:Lantern Man"},
		},
		{
			// The folder's own title, confirmed by the details, outranks an
			// English match for the weaker file name.
			name: "folder title comes before the file name", language: "ru", hints: movie("Laternenmann", "Lantern Man"),
			search: lanternMen("1"), wantOutcome: MatchOutcomeMatched,
			wantSearches: []string{"ru:Laternenmann", "ru:Lantern Man", "en:Laternenmann"},
		},
		{
			// A series folder without a year needs its episode titles, which
			// agree with these file names only in English. That holds even when
			// both searches return the same series titles.
			name: "English episode names", language: "ru",
			hints: &MatchHints{Title: "Lantern Man", Type: "series", AllGroupFilePaths: []string{
				"/tv/Lantern Man/Season 01/Lantern Man - S01E01 - First Flame.mkv",
				"/tv/Lantern Man/Season 01/Lantern Man - S01E02 - The Long Night.mkv",
				"/tv/Lantern Man/Season 01/Lantern Man - S01E03 - Last Spark.mkv",
			}},
			search:      func(_, title string) ([]SearchResult, error) { return lanternMen("1")("en", title) },
			wantOutcome: MatchOutcomeMatched, wantSearches: []string{"ru:Lantern Man", "en:Lantern Man"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &languageTitleProvider{slug: testTMDBProvider, search: tc.search}
			providers := []Provider{provider}
			if tc.rival != nil {
				providers = append(providers, &languageTitleProvider{slug: testTVDBProvider, search: tc.rival})
			}
			service := newTestHarness().service
			service.seasonRepo, service.episodeRepo = newFakeSeasonRepo(), newFakeEpisodeRepo()
			result, err := service.ProcessWithProviders(t.Context(), ProcessRequest{
				Mode: ModeInitialMatch, Hints: tc.hints, Language: tc.language,
			}, providers)
			if err != nil {
				t.Fatal(err)
			}
			if result == nil || result.Decision == nil || result.Decision.Outcome != tc.wantOutcome {
				t.Fatalf("result = %+v, want outcome %q", result, tc.wantOutcome)
			}
			if !slices.Equal(provider.searches, tc.wantSearches) {
				t.Fatalf("searches = %q, want %q", provider.searches, tc.wantSearches)
			}
		})
	}
}

// A sports league known only to Sportarr is the last resort (#7030) in every
// language: an English title that finds a TMDB series wins, and a failed
// English search may hide one, so the league waits.
func TestInitialMatchPrefersEnglishTitlesOverProviderOnlySeries(t *testing.T) {
	t.Parallel()
	tmdbResults := lanternMen("1")
	episodes := map[int][]int{2025: {210}, 2026: {90}}
	for _, tc := range []struct {
		name        string
		search      func(language, title string) ([]SearchResult, error)
		wantOutcome MatchOutcome
		wantIDs     map[string]string
	}{
		{
			name: "English title of the file name",
			search: func(language, title string) ([]SearchResult, error) {
				if title != "Lantern Man" {
					return nil, nil
				}
				return tmdbResults(language, title)
			},
			wantOutcome: MatchOutcomeMatched, wantIDs: map[string]string{testTMDBProvider: "1"},
		},
		{
			name:        "no English title",
			search:      func(string, string) ([]SearchResult, error) { return nil, nil },
			wantOutcome: MatchOutcomeMatched, wantIDs: map[string]string{"sportarr": "lg-000195"},
		},
		{
			name: "English search for the file name fails",
			search: func(language, title string) ([]SearchResult, error) {
				if language == "en" && title == "Lantern Man" {
					return nil, errors.New("tmdb: server error 503 after 3 retries")
				}
				return nil, nil
			},
			wantOutcome: MatchOutcomeProviderTransient,
		},
	} {
		service := newTestHarness().service
		service.seasonRepo, service.episodeRepo = newFakeSeasonRepo(), newFakeEpisodeRepo()
		savedIDs := newFakeProviderIDRepo()
		service.providerIDRepo = savedIDs
		result, err := service.ProcessWithProviders(t.Context(), ProcessRequest{
			Mode: ModeInitialMatch, Language: "ru",
			Hints: &MatchHints{
				Title: "AEW", Year: 2022, Type: "series",
				AlternateIdentities: []MatchIdentityHint{{Title: "Lantern Man", Year: 2022, Source: "filename"}},
				AllGroupFilePaths:   []string{"/sports/AEW/AEW - S2025E210.mkv", "/sports/AEW/AEW - S2026E90.mkv"},
			},
		}, []Provider{
			&languageTitleProvider{slug: testTMDBProvider, search: tc.search},
			episodeSearchProvider{
				numberingProvider: &numberingProvider{slug: "sportarr", title: "AEW", episodes: episodes},
				results:           map[string]SearchResult{"AEW": {Name: "AEW", Provider: "sportarr", ProviderIDs: map[string]string{"sportarr": "lg-000195"}}},
			},
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if result == nil || result.Decision == nil || result.Decision.Outcome != tc.wantOutcome {
			t.Errorf("%s: result = %+v, want outcome %q", tc.name, result, tc.wantOutcome)
			continue
		}
		if got := savedIDs.lastReplace[result.ContentID]; !maps.Equal(got, tc.wantIDs) {
			t.Errorf("%s: saved IDs %v, want %v", tc.name, got, tc.wantIDs)
		}
	}
}

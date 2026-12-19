package catalog

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestCatalogScopedLibraryRequestPreservesGlobalDisabledLibraries(t *testing.T) {
	req := CatalogRequest{Query: QueryDefinition{LibraryIDs: []int{7}}}
	viewerAccess := AccessFilter{DisabledLibraryIDs: []int{9}}

	searchAccess, _, earlyEmpty := catalogSearchAccess(req, viewerAccess)
	if earlyEmpty {
		t.Fatal("catalogSearchAccess returned early empty for an enabled requested library")
	}
	if !slices.Equal(searchAccess.AllowedLibraryIDs, []int{7}) {
		t.Fatalf("search allowed libraries = %v, want [7]", searchAccess.AllowedLibraryIDs)
	}
	if !slices.Equal(searchAccess.DisabledLibraryIDs, []int{9}) {
		t.Fatalf("search disabled libraries = %v, want [9]", searchAccess.DisabledLibraryIDs)
	}

	browseFilters, earlyEmpty, err := catalogBrowseFilters(req, viewerAccess)
	if err != nil {
		t.Fatalf("catalogBrowseFilters: %v", err)
	}
	if earlyEmpty {
		t.Fatal("catalogBrowseFilters returned early empty for an enabled requested library")
	}
	if browseFilters.LibraryID != 7 {
		t.Fatalf("browse library = %d, want 7", browseFilters.LibraryID)
	}
	if !slices.Equal(browseFilters.DisabledLibraryIDs, []int{9}) {
		t.Fatalf("browse disabled libraries = %v, want [9]", browseFilters.DisabledLibraryIDs)
	}
}

func TestCatalogSearchAccessPreservesAccountID(t *testing.T) {
	searchAccess, _, earlyEmpty := catalogSearchAccess(CatalogRequest{}, AccessFilter{UserID: 7})
	if earlyEmpty {
		t.Fatal("catalogSearchAccess returned early empty")
	}
	if searchAccess.UserID != 7 {
		t.Fatalf("search account = %d, want 7", searchAccess.UserID)
	}
}

func TestValidateCatalogQueryRequest_RejectsPersonalizedSortWithoutProfileScopedSurface(t *testing.T) {
	req := CatalogRequest{
		Source: CatalogSourceQuery,
		Query: QueryDefinition{
			Match: "all",
			Sort:  QuerySort{Field: "progress", Order: "desc"},
		},
	}

	if err := validateCatalogQueryRequest(req, false); err == nil {
		t.Fatal("expected progress sort to be rejected for shared query sources")
	}
}

// /catalog/query and the personal sources, such as the watchlist, take a
// keyword rule, and refuse one with no keyword.
func TestValidateCatalogRequestsTakeKeywordRules(t *testing.T) {
	rule := func(value any) QueryDefinition {
		return QueryDefinition{Match: "all", Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "keyword", Op: "is", Value: value}}}}}
	}
	validate := map[string]func(CatalogRequest) error{
		"query": func(req CatalogRequest) error {
			req.Source = CatalogSourceQuery
			return validateCatalogQueryRequest(req, true)
		},
		"watchlist": func(req CatalogRequest) error {
			req.Source = CatalogSourceWatchlist
			return validateCatalogPersonalRequest(req, true)
		},
	}
	for source, check := range validate {
		if err := check(CatalogRequest{Query: rule("anime")}); err != nil {
			t.Errorf("%s: keyword rule refused: %v", source, err)
		}
		if err := check(CatalogRequest{Query: rule("  ")}); err == nil {
			t.Errorf("%s: blank keyword accepted", source)
		}
	}
}

type recordingFacetFetcher struct {
	mu               sync.Mutex
	peopleKinds      []models.PersonKind
	searchPeopleKind models.PersonKind
	searchMediaScope string
}

func (s *recordingFacetFetcher) DistinctArrayColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) DistinctScalarColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) Resolutions(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) JSONBLanguages(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) SubtitleLanguages(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) PeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	s.mu.Lock()
	s.peopleKinds = append(s.peopleKinds, kind)
	s.mu.Unlock()
	if kind == models.PersonKindAuthor {
		return []string{"Author"}, nil
	}
	return []string{"Narrator"}, nil
}

func (s *recordingFacetFetcher) AudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return nil, nil
}

func (s *recordingFacetFetcher) SearchColumnValues(ctx context.Context, column facetColumn, filters BrowseFilters, baseRelation string, mediaScope string, search facetSearch) ([]FacetValue, bool, error) {
	return nil, false, nil
}

func (s *recordingFacetFetcher) SearchPeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string, prefix string, limit int) ([]FacetValue, bool, error) {
	s.mu.Lock()
	s.searchPeopleKind = kind
	s.searchMediaScope = mediaScope
	s.mu.Unlock()
	return []FacetValue{{Value: "Author", Count: 1}}, false, nil
}

func (s *recordingFacetFetcher) SearchAudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string, prefix string, limit int) ([]FacetValue, bool, error) {
	return nil, false, nil
}

// fakeSearchProvider is a CatalogSearchProvider stub that returns a fixed
// CatalogSearchResult so resolveDirectSearchSource's field plumbing can be
// exercised without a database or live search backend.
type fakeSearchProvider struct {
	result   *CatalogSearchResult
	requests []CatalogSearchRequest
}

func (f *fakeSearchProvider) Search(_ context.Context, req CatalogSearchRequest) (*CatalogSearchResult, error) {
	f.requests = append(f.requests, req)
	return f.result, nil
}

// TestFilterCatalogNamePrefixHashMatchesLetterIndex checks the in-memory
// filter files # the way the letter index does: digits, symbols, other
// scripts, and an empty title, but not accented Latin initials, which fold to
// their letter.
func TestFilterCatalogNamePrefixHashMatchesLetterIndex(t *testing.T) {
	items := []*models.MediaItem{
		{Title: "1923"},
		{Title: "#Alive"},
		{Title: "Ωmega"},
		{Title: "The Hobbit", SortTitle: "Hobbit, The"},
		{Title: "Élite"},
		{Title: "Alpha"},
		{Title: ""},
	}
	var got []string
	for _, item := range filterCatalogNamePrefix(items, "#") {
		got = append(got, item.Title)
	}
	if want := []string{"1923", "#Alive", "Ωmega", ""}; !slices.Equal(got, want) {
		t.Fatalf("name prefix # kept %q, want %q", got, want)
	}
}

func resolveDirectSearchForTest(t *testing.T, def QueryDefinition, access AccessFilter) CatalogSearchRequest {
	t.Helper()
	fake := &fakeSearchProvider{result: &CatalogSearchResult{}}
	resolver := &CatalogResolver{searchProvider: fake}
	_, err := resolver.resolveDirectSearchSource(t.Context(), CatalogRequest{
		Source:       CatalogSourceQuery,
		SearchQuery:  "holiday",
		Limit:        12,
		CursorPaging: true,
		Query:        def,
	}, access)
	if err != nil {
		t.Fatalf("resolveDirectSearchSource: %v", err)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("search calls = %d, want 1", len(fake.requests))
	}
	return fake.requests[0]
}

func TestResolveDirectSearchExtractsExcludedMediaTypeRules(t *testing.T) {
	t.Run("standalone type is_not episode clears groups and populates ExcludedMediaTypes", func(t *testing.T) {
		got := resolveDirectSearchForTest(t, QueryDefinition{
			Match: "all",
			Groups: []QueryGroup{{
				Match: "all",
				Rules: []QueryRule{{Field: "type", Op: "is_not", Value: "episode"}},
			}},
		}, AccessFilter{})
		if !slices.Equal(got.Access.ExcludedMediaTypes, []string{"episode"}) {
			t.Fatalf("ExcludedMediaTypes = %v, want [episode]", got.Access.ExcludedMediaTypes)
		}
		if len(got.Definition.Groups) != 0 {
			t.Fatalf("remaining groups = %#v, want empty", got.Definition.Groups)
		}
	})

	t.Run("type is_not alongside another AND rule keeps the other rule", func(t *testing.T) {
		got := resolveDirectSearchForTest(t, QueryDefinition{
			Match: "all",
			Groups: []QueryGroup{{
				Match: "all",
				Rules: []QueryRule{
					{Field: "type", Op: "is_not", Value: "episode"},
					{Field: "genre", Op: "is", Value: "Drama"},
				},
			}},
		}, AccessFilter{})
		if !slices.Equal(got.Access.ExcludedMediaTypes, []string{"episode"}) {
			t.Fatalf("ExcludedMediaTypes = %v, want [episode]", got.Access.ExcludedMediaTypes)
		}
		if len(got.Definition.Groups) != 1 || len(got.Definition.Groups[0].Rules) != 1 || got.Definition.Groups[0].Rules[0].Field != "genre" {
			t.Fatalf("remaining groups = %#v, want single genre rule", got.Definition.Groups)
		}
	})

	t.Run("merges and deduplicates with incoming ExcludedMediaTypes", func(t *testing.T) {
		got := resolveDirectSearchForTest(t, QueryDefinition{
			Match: "all",
			Groups: []QueryGroup{{
				Match: "all",
				Rules: []QueryRule{
					{Field: "type", Op: "is_not", Value: "episode"},
					{Field: "type", Op: "is_not", Value: "episode"},
					{Field: "type", Op: "is_not", Value: "audiobook"},
				},
			}},
		}, AccessFilter{ExcludedMediaTypes: []string{"audiobook"}})
		if !slices.Equal(got.Access.ExcludedMediaTypes, []string{"audiobook", "episode"}) {
			t.Fatalf("ExcludedMediaTypes = %v, want [audiobook episode]", got.Access.ExcludedMediaTypes)
		}
		if len(got.Definition.Groups) != 0 {
			t.Fatalf("remaining groups = %#v, want empty", got.Definition.Groups)
		}
	})
}

func TestResolveDirectSearchKeepsNonExtractableTypeRules(t *testing.T) {
	t.Run("OR rules and OR groups stay in Definition.Groups", func(t *testing.T) {
		for _, def := range []QueryDefinition{
			{
				Match: "all",
				Groups: []QueryGroup{{
					Match: "any",
					Rules: []QueryRule{
						{Field: "type", Op: "is_not", Value: "episode"},
						{Field: "genre", Op: "is", Value: "Drama"},
					},
				}},
			},
			{
				Match: "any",
				Groups: []QueryGroup{
					{Match: "all", Rules: []QueryRule{{Field: "type", Op: "is_not", Value: "episode"}}},
					{Match: "all", Rules: []QueryRule{{Field: "genre", Op: "is", Value: "Drama"}}},
				},
			},
		} {
			got := resolveDirectSearchForTest(t, def, AccessFilter{})
			if len(got.Access.ExcludedMediaTypes) != 0 {
				t.Fatalf("ExcludedMediaTypes = %v, want empty for OR definition %#v", got.Access.ExcludedMediaTypes, def)
			}
			if len(got.Definition.Groups) != len(def.Groups) {
				t.Fatalf("remaining groups = %#v, want %d groups", got.Definition.Groups, len(def.Groups))
			}
		}
	})

	t.Run("non-canonical or unknown type is_not values stay in Definition.Groups", func(t *testing.T) {
		for _, value := range []any{"Episode", " episode ", "video", "episode\\", "unknown", 123} {
			got := resolveDirectSearchForTest(t, QueryDefinition{
				Match: "all",
				Groups: []QueryGroup{{
					Match: "all",
					Rules: []QueryRule{{Field: "type", Op: "is_not", Value: value}},
				}},
			}, AccessFilter{})
			if len(got.Access.ExcludedMediaTypes) != 0 {
				t.Fatalf("value %#v: ExcludedMediaTypes = %v, want empty", value, got.Access.ExcludedMediaTypes)
			}
			if len(got.Definition.Groups) != 1 {
				t.Fatalf("value %#v: remaining groups = %#v, want 1", value, got.Definition.Groups)
			}
		}
	})
}

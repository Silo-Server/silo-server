package jellycompat

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// stubBrowseSource is a deterministic browseSource for testing
// directContentService without a Postgres pool.
type stubBrowseSource struct {
	items            []*models.MediaItem
	total            int
	calls            []stubBrowseCall
	crossLibraryCall []stubCrossLibraryCall
}

type stubBrowseCall struct {
	filters      catalog.BrowseFilters
	includeTotal bool
}

type stubCrossLibraryCall struct {
	base       catalog.BrowseFilters
	libraryIDs []int
}

func (s *stubBrowseSource) BrowsePage(_ context.Context, filters catalog.BrowseFilters, includeTotal bool) (*catalog.BrowseResult, error) {
	s.calls = append(s.calls, stubBrowseCall{filters: filters, includeTotal: includeTotal})

	start := min(max(filters.Offset, 0), len(s.items))
	end := min(start+min(max(filters.Limit, 0), filters.MaxLimit), len(s.items))
	total := 0
	if includeTotal {
		total = s.total
	}
	return &catalog.BrowseResult{
		Items:   append([]*models.MediaItem(nil), s.items[start:end]...),
		Total:   total,
		HasMore: end < len(s.items),
	}, nil
}

func (s *stubBrowseSource) BrowseRecentlyAddedAcrossLibraries(_ context.Context, base catalog.BrowseFilters, libraryIDs []int) (*catalog.BrowseResult, error) {
	s.crossLibraryCall = append(s.crossLibraryCall, stubCrossLibraryCall{base: base, libraryIDs: libraryIDs})
	end := min(max(base.Limit, 0), len(s.items))
	return &catalog.BrowseResult{
		Items:   append([]*models.MediaItem(nil), s.items[:end]...),
		Total:   s.total,
		HasMore: end < len(s.items),
	}, nil
}

func (s *stubBrowseSource) ListGenres(_ context.Context, _ catalog.BrowseFilters) ([]string, error) {
	return nil, nil
}

type recordingCatalogSearchProvider struct {
	requests []catalog.CatalogSearchRequest
	result   *catalog.CatalogSearchResult
}

func (p *recordingCatalogSearchProvider) Search(_ context.Context, req catalog.CatalogSearchRequest) (*catalog.CatalogSearchResult, error) {
	p.requests = append(p.requests, req)
	if p.result != nil {
		return p.result, nil
	}
	return &catalog.CatalogSearchResult{}, nil
}

func TestSearchItemsUsesCatalogSearchProviderWithCompatScope(t *testing.T) {
	libraryID := 7
	provider := &recordingCatalogSearchProvider{
		result: &catalog.CatalogSearchResult{
			Items: []*models.MediaItem{{
				ContentID: "movie-1",
				Type:      "movie",
				Title:     "Dune",
			}},
			Total:   12,
			HasMore: true,
		},
	}
	svc := &directContentService{
		searchProvider: provider,
		accessFilter: func(context.Context, int, string) catalog.AccessFilter {
			return catalog.AccessFilter{
				AllowedLibraryIDs:  []int{1, 2},
				ExcludedMediaTypes: []string{"ebook"},
				MaturityLimits:     access.MaturityLimits{MaxContentRating: "PG-13"},
			}
		},
	}

	result, err := svc.SearchItems(context.Background(), &Session{
		StreamAppUserID: 22,
		ProfileID:       "profile-1",
	}, SearchItemsOptions{
		Query:     "dune",
		Limit:     5,
		Offset:    10,
		LibraryID: &libraryID,
		SkipTotal: true,
	})
	if err != nil {
		t.Fatalf("SearchItems error: %v", err)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(provider.requests))
	}
	req := provider.requests[0]
	if req.Query != "dune" || req.Limit != 5 || req.Offset != 10 || !req.SkipTotal {
		t.Fatalf("provider request shape = %#v", req)
	}
	if want := []string{"movie", "series", "episode"}; !slices.Equal(req.ItemTypes, want) {
		t.Fatalf("ItemTypes = %#v, want %#v", req.ItemTypes, want)
	}
	if req.Access.PresentationLibraryID == nil || *req.Access.PresentationLibraryID != libraryID {
		t.Fatalf("PresentationLibraryID = %#v, want %d", req.Access.PresentationLibraryID, libraryID)
	}
	for _, mediaType := range []string{"ebook", "audiobook", "podcast"} {
		if !slices.Contains(req.Access.ExcludedMediaTypes, mediaType) {
			t.Fatalf("ExcludedMediaTypes = %#v, missing %q", req.Access.ExcludedMediaTypes, mediaType)
		}
	}
	if result.Total != 12 || !result.HasMore || len(result.Items) != 1 || result.Items[0].Title != "Dune" {
		t.Fatalf("result = %#v", result)
	}
}

// oneEpisodeSeries is an episode source in which every series has one episode.
type oneEpisodeSeries struct{ episodeListSource }

func (oneEpisodeSeries) ListBySeriesIDs(_ context.Context, ids []string) (map[string][]*models.Episode, error) {
	out := make(map[string][]*models.Episode, len(ids))
	for _, id := range ids {
		out[id] = []*models.Episode{{ContentID: id + "-episode"}}
	}
	return out, nil
}

// batchSizeUserData records the largest favorites lookup.
type batchSizeUserData struct {
	mockUserDataService
	largest int
}

func (u *batchSizeUserData) ListFavoritesByMediaItems(_ context.Context, _ *Session, ids []string) (map[string]bool, error) {
	u.largest = max(u.largest, len(ids))
	return nil, nil
}

// Jellyfin returns every match when Limit is absent, and Seerr syncs a library
// from one such request (#5312). The library is larger than an explicit
// Limit's 1,000-row cap, and every series on it carries its watch state.
func TestItemsWithoutLimitReturnsWholeLibrary(t *testing.T) {
	const count = compatBrowseMaxLimit + 1
	source := &stubBrowseSource{total: count}
	for i := range count {
		source.items = append(source.items, &models.MediaItem{ContentID: fmt.Sprintf("series-%04d", i), Type: "series"})
	}
	h := newCollectionsTestHandler(&fakeCollectionSource{}, nil, nil)
	userData := &batchSizeUserData{}
	h.userData = userData
	h.content = &directContentService{
		catalogUserState: true,
		browseRepo:       source,
		episodeRepo:      oneEpisodeSeries{},
		storeProvider:    compatTestUserStoreProvider{store: newJellycompatUserStore(t)},
	}
	for _, tc := range []struct {
		query       string
		want, total int
	}{
		{"", count, count},
		{"&Limit=24", 24, count},
		{"&Limit=0", 0, count},
		{"&Limit=5000", compatBrowseMaxLimit, count},
		{"&MediaTypes=Audio", 0, 0},
		{"&HasThemeSong=true", 24, count},
	} {
		result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Series,Movie,Others&Recursive=true&SortBy=SortName"+tc.query)
		if len(result.Items) != tc.want || result.TotalRecordCount != tc.total {
			t.Fatalf("%q: items = %d total = %d, want %d of %d", tc.query, len(result.Items), result.TotalRecordCount, tc.want, tc.total)
		}
		for i, item := range result.Items {
			if item.UserData == nil || item.UserData.UnplayedItemCount != 1 {
				t.Fatalf("%q: item %d user data = %+v, want one unplayed episode", tc.query, i, item.UserData)
			}
		}
		// A second catalog read would reshuffle a random order between pages.
		if tc.query == "" && len(source.calls) != 1 {
			t.Fatalf("catalog reads = %d, want 1", len(source.calls))
		}
	}
	// SQLite caps the IDs one lookup can name.
	if userData.largest > compatBrowseMaxLimit {
		t.Fatalf("largest favorites lookup = %d IDs, want at most %d", userData.largest, compatBrowseMaxLimit)
	}
}

// slotCheckWriter records how many whole-list slots are held when the reply is
// written.
type slotCheckWriter struct {
	*httptest.ResponseRecorder
	held int
}

func (w *slotCheckWriter) Write(p []byte) (int, error) {
	w.held = len(wholeListSlots)
	return w.ResponseRecorder.Write(p)
}

// Two slots serve every reply without a row limit. A client that leaves while
// waiting must not read the library, and one that stops reading its reply must
// not keep a slot: this listener has no write timeout.
func TestItemsWithoutLimitWaitsForASlot(t *testing.T) {
	source := &stubBrowseSource{items: []*models.MediaItem{{ContentID: "movie-1", Type: "movie"}}, total: 1}
	h := newCollectionsTestHandler(&fakeCollectionSource{}, nil, nil)
	h.content = &directContentService{catalogUserState: true, browseRepo: source}
	h.userData = &resumeFilteringUserData{}
	const library, played = "/Items?IncludeItemTypes=Movie&Recursive=true", "/Items?IsPlayed=true&Recursive=true"
	serve := func(ctx context.Context, path string) *slotCheckWriter {
		w := &slotCheckWriter{ResponseRecorder: httptest.NewRecorder()}
		ctx = context.WithValue(ctx, compatSessionKey, collectionsTestSession())
		h.HandleItems(w, httptest.NewRequestWithContext(ctx, "GET", path, nil))
		return w
	}

	wholeListSlots <- struct{}{}
	wholeListSlots <- struct{}{}
	t.Cleanup(func() {
		for len(wholeListSlots) > 0 {
			<-wholeListSlots
		}
	})
	gone, leave := context.WithCancel(t.Context())
	leave()
	serve(gone, library)
	if w := serve(gone, played); w.Code == 200 {
		t.Fatal("a played list was built with both slots held")
	}
	if len(source.calls) != 0 || len(wholeListSlots) != 2 {
		t.Fatalf("canceled wait: catalog reads = %d slots held = %d, want 0 and 2", len(source.calls), len(wholeListSlots))
	}

	// The second slot stays held, so the reply can only use the freed one.
	served := make(chan *slotCheckWriter)
	go func() { served <- serve(t.Context(), library) }()
	select {
	case w := <-served:
		t.Fatalf("status = %d with both slots held, want the request to wait", w.Code)
	case <-time.After(50 * time.Millisecond):
	}
	<-wholeListSlots
	if w := <-served; w.Code != 200 || len(source.calls) != 1 || w.held != 1 {
		t.Fatalf("status = %d catalog reads = %d slots held while writing = %d, want 200, 1, and 1", w.Code, len(source.calls), w.held)
	}
	if w := serve(t.Context(), played); w.Code != 200 || w.held != 1 {
		t.Fatalf("played list: status = %d slots held while writing = %d, want 200 and 1", w.Code, w.held)
	}
}

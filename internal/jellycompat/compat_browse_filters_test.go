package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type manyStudiosContent struct{ countingContentService }

func (*manyStudiosContent) ListItemFilters(context.Context, *Session, url.Values) (*upstreamItemFiltersResponse, error) {
	studios := make([]string, 30)
	for i := range studios {
		studios[i] = fmt.Sprintf("Studio %02d", i)
	}
	return &upstreamItemFiltersResponse{Studios: studios}, nil
}

// Jellyfin returns every studio when Limit is absent, and Wholphin's studio
// letter jump counts studios before a letter.
func TestStudiosListsAllWithoutLimitAndHonorsNameBounds(t *testing.T) {
	h := &ItemsHandler{content: &manyStudiosContent{}, codec: NewResourceIDCodec(), mapper: &mapper{serverID: "studio-server"}}
	for _, tc := range []struct {
		query     string
		wantItems int
		wantTotal int
	}{
		{"", 30, 30},
		{"?searchTerm=studio+1", 10, 10},
		{"?Limit=5", 5, 30},
		{"?NameLessThan=Studio+10&Limit=0", 0, 10},
		{"?NameStartsWithOrGreater=Studio+25", 5, 5},
	} {
		req := httptest.NewRequest(http.MethodGet, "/Studios"+tc.query, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
		rec := httptest.NewRecorder()
		h.HandleStudios(rec, req)
		var result queryResultDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Items) != tc.wantItems || result.TotalRecordCount != tc.wantTotal {
			t.Errorf("%q: items=%d total=%d, want %d and %d", tc.query, len(result.Items), result.TotalRecordCount, tc.wantItems, tc.wantTotal)
		}
		for _, item := range result.Items {
			if item.ServerID != h.mapper.serverID {
				t.Fatalf("%q: %s ServerId = %q, want %q", tc.query, item.Name, item.ServerID, h.mapper.serverID)
			}
		}
	}
}

type countingBrowseSource struct {
	stubBrowseSource
	counts int
}

func (s *countingBrowseSource) BrowseCount(context.Context, catalog.BrowseFilters) (int, error) {
	s.counts++
	return 58490, nil
}

// Limit=0 runs only the catalog count, not a sorted page query.
func TestBrowseLimitZeroCountsWithoutPage(t *testing.T) {
	browse := &countingBrowseSource{}
	query := parseItemsQuery(httptest.NewRequest(http.MethodGet, "/Items?IncludeItemTypes=Movie&Recursive=true&NameLessThan=M&Limit=0", nil), NewResourceIDCodec())
	result, err := newDirectContentServiceForTest(browse, nil).BrowseItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, buildBrowseParams(query))
	if err != nil {
		t.Fatal(err)
	}
	if browse.counts != 1 || len(browse.calls) != 0 || result.Total != 58490 || len(result.Items) != 0 {
		t.Fatalf("counts=%d pages=%d result=%+v", browse.counts, len(browse.calls), result)
	}
}

type genreFiltersBrowseSource struct {
	stubBrowseSource
	genreFilters []catalog.BrowseFilters
}

func (s *genreFiltersBrowseSource) ListGenres(_ context.Context, filters catalog.BrowseFilters) ([]string, error) {
	s.genreFilters = append(s.genreFilters, filters)
	return nil, nil
}

// Favorites, played history and requests for named items read records, so the
// catalog browse and its Filters2 values keep movies the viewer's quality
// ceiling rules out, whether the catalog or the configured user store resolves
// the state; other browses, unplayed included, do not.
func TestBrowseKeepsRuledOutMoviesForRecordReads(t *testing.T) {
	store := newJellycompatUserStore(t)
	codec := NewResourceIDCodec()
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"/Items?IncludeItemTypes=Movie&Recursive=true", false},
		{"/Items?IncludeItemTypes=Movie&Recursive=true&Filters=IsUnplayed", false},
		{"/Items?IncludeItemTypes=Movie&Recursive=true&Filters=IsFavorite", true},
		{"/Items?IncludeItemTypes=Movie&Recursive=true&Filters=IsPlayed&SortBy=SortName", true},
		{"/Items?IncludeItemTypes=Movie&Recursive=true&IsPlayed=true", true},
		{"/Items?Ids=" + codec.EncodeStringID(EncodedIDItem, "movie-1") + "&IncludeItemTypes=Movie", true},
	} {
		for _, catalogUserState := range []bool{true, false} {
			browse := &genreFiltersBrowseSource{}
			svc := &directContentService{browseRepo: browse, storeProvider: compatTestUserStoreProvider{store: store}, catalogUserState: catalogUserState}
			query := parseItemsQuery(httptest.NewRequest(http.MethodGet, tc.query, nil), codec)
			if _, err := svc.BrowseItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, buildBrowseParams(query)); err != nil {
				t.Fatalf("%s (catalog state %v): %v", tc.query, catalogUserState, err)
			}
			if len(browse.calls) == 0 {
				t.Fatalf("%s (catalog state %v): no catalog browse", tc.query, catalogUserState)
			}
			if got := browse.calls[0].filters.KeepRuledOutMovies; got != tc.want {
				t.Errorf("%s (catalog state %v): KeepRuledOutMovies = %v, want %v", tc.query, catalogUserState, got, tc.want)
			}
			if _, err := svc.ListItemFilters(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, buildBrowseParams(query)); err != nil {
				t.Fatalf("%s filters: %v", tc.query, err)
			}
			if got := browse.genreFilters[0].KeepRuledOutMovies; got != tc.want {
				t.Errorf("%s (catalog state %v): filter values KeepRuledOutMovies = %v, want %v", tc.query, catalogUserState, got, tc.want)
			}
		}
	}
}

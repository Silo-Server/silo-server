package jellycompat

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type mixedIDsContent struct {
	*librariesContentService
	browse  func(url.Values) (*upstreamBrowseResponse, error)
	details []string
}

func (s *mixedIDsContent) BrowseItems(_ context.Context, _ *Session, p url.Values) (*upstreamBrowseResponse, error) {
	return s.browse(p)
}
func (s *mixedIDsContent) GetItemDetail(_ context.Context, _ *Session, id string, _ *int) (*upstreamItemDetail, error) {
	s.details = append(s.details, id)
	return &upstreamItemDetail{ContentID: id, Type: "movie", Title: map[string]string{"a": "Alpha", "b": "Bravo"}[id]}, nil
}
func (s *mixedIDsContent) GetItemDetailsByIDs(ctx context.Context, session *Session, ids []string, libraryID *int, _ detailBatchOptions) (map[string]*upstreamItemDetail, error) {
	out := make(map[string]*upstreamItemDetail, len(ids))
	for _, id := range ids {
		out[id], _ = s.GetItemDetail(ctx, session, id, libraryID)
	}
	return out, nil
}

func TestMixedSpecificIDsBrowseFailureDoesNotReturnCollections(t *testing.T) {
	h := newCollectionsTestHandler(&fakeCollectionSource{}, nil, nil)
	content := &mixedIDsContent{librariesContentService: h.content.(*librariesContentService), browse: func(url.Values) (*upstreamBrowseResponse, error) { return nil, errors.New("catalog unavailable") }}
	h.content = content
	ids := h.codec.EncodeStringID(EncodedIDItem, "a") + "," + collectionsViewID
	req := httptest.NewRequest("GET", "/Items?Ids="+url.QueryEscape(ids)+"&IsFavorite=true", nil)
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
	rec := httptest.NewRecorder()
	h.HandleItems(rec, req)
	if rec.Code != 500 || len(content.details) != 0 {
		t.Fatalf("status=%d details=%v", rec.Code, content.details)
	}
}

func TestSpecificIDsWithoutLimitReturnEveryNamedItem(t *testing.T) {
	ids := make([]string, 30)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	for _, tc := range []struct {
		name, query string
		wantCount   int
		wantLimit   string // catalog browse limit; empty when the request must not browse
	}{
		{name: "by ID", wantCount: 30},
		{name: "by ID with Limit", query: "&Limit=10", wantCount: 10},
		{name: "by ID from StartIndex", query: "&StartIndex=24", wantCount: 6},
		{name: "with type filter", query: "&IncludeItemTypes=Series", wantCount: 30, wantLimit: "30"},
		{name: "with type filter and Limit", query: "&IncludeItemTypes=Series&Limit=10", wantCount: 10, wantLimit: "10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCollectionsTestHandler(&fakeCollectionSource{}, nil, nil)
			content := &mixedIDsContent{librariesContentService: h.content.(*librariesContentService)}
			content.browse = func(p url.Values) (*upstreamBrowseResponse, error) {
				if tc.wantLimit == "" || p.Get("limit") != tc.wantLimit {
					t.Fatalf("browse limit=%q, want %q", p.Get("limit"), tc.wantLimit)
				}
				limit, _ := strconv.Atoi(p.Get("limit"))
				result := &upstreamBrowseResponse{Total: len(ids)}
				for _, id := range ids[:limit] {
					result.Items = append(result.Items, upstreamListItem{ContentID: id, Type: "series"})
				}
				return result, nil
			}
			h.content = content
			encoded := make([]string, len(ids))
			for i, id := range ids {
				encoded[i] = h.codec.EncodeStringID(EncodedIDItem, id)
			}
			result := performItemsRequest(t, h, "/Items?Ids="+url.QueryEscape(strings.Join(encoded, ","))+tc.query)
			if len(result.Items) != tc.wantCount || result.TotalRecordCount != len(ids) {
				t.Fatalf("items=%d total=%d, want %d/%d", len(result.Items), result.TotalRecordCount, tc.wantCount, len(ids))
			}
		})
	}
}

// sortTitledMovies serves full details whose SortTitle orders differently
// from the display title, so a sort that loses SortName shows up as a
// different order.
type sortTitledMovies struct {
	*mixedBrowseMoviesWithLibraries
}

func (s *sortTitledMovies) GetItemDetail(_ context.Context, _ *Session, contentID string, _ *int) (*upstreamItemDetail, error) {
	detail := richTestDetail(contentID, "movie", map[string]string{"movie-1": "A Tale", "movie-2": "B Story"}[contentID])
	detail.SortTitle = map[string]string{"movie-1": "Zeta", "movie-2": "Alpha"}[contentID]
	return &detail, nil
}

func (s *sortTitledMovies) GetItemDetailsByIDs(ctx context.Context, session *Session, ids []string, libraryID *int, _ detailBatchOptions) (map[string]*upstreamItemDetail, error) {
	out := map[string]*upstreamItemDetail{}
	for _, id := range ids {
		out[id], _ = s.GetItemDetail(ctx, session, id, libraryID)
	}
	return out, nil
}

// TestIdsListHonorsFieldsAndSortsBySortName: an Ids list sends only the
// detail fields Fields asks for, and SortBy=SortName still orders its items
// by their sort titles when SortName is left out of the response.
func TestIdsListHonorsFieldsAndSortsBySortName(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         []string // detail fields each movie carries
	}{
		{"no Fields", "", nil},
		{"Fields=SortName,Overview", "&Fields=SortName,Overview", []string{"SortName", "Overview"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			movies := &mixedBrowseMovies{}
			h, _ := newMixedBrowseHandler(movies)
			h.userData = &favoriteMoviesUserData{}
			h.content = &sortTitledMovies{&mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}}
			h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{
				{ID: "collection-1", LibraryID: 1, Title: "Collection", Visibility: "visible"},
			}}
			ids := h.codec.EncodeStringID(EncodedIDCollection, "collection-1") + "," +
				h.codec.EncodeStringID(EncodedIDItem, "movie-1") + "," +
				h.codec.EncodeStringID(EncodedIDItem, "movie-2")
			result := performItemsRequest(t, h, "/Items?Ids="+ids+"&SortBy=SortName"+tc.fields)
			var names []string
			for _, item := range result.Items {
				names = append(names, item.Name)
				if item.Type != "Movie" {
					continue
				}
				got := map[string]bool{"SortName": item.SortName != "", "Overview": item.Overview != "", "People": item.People != nil,
					"MediaSources": item.MediaSources != nil, "MediaStreams": item.MediaStreams != nil, "Chapters": item.Chapters != nil}
				for field, present := range got {
					if present != slices.Contains(tc.want, field) {
						t.Errorf("%s: %s present=%v, want %v", item.Name, field, present, !present)
					}
				}
			}
			if want := []string{"B Story", "Collection", "A Tale"}; !slices.Equal(names, want) { // Alpha < Collection < Zeta
				t.Fatalf("order = %v, want %v", names, want)
			}
		})
	}
}

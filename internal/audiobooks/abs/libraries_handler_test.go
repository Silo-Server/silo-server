package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// listingStore serves one library and records the listing queries it gets.
type listingStore struct {
	noopMediaStore
	items     []*models.MediaItem
	collapsed []CollapsedAudiobook
	authors   []ShelfAuthor
	narrators []NarratorSummary

	queries  []ItemsQuery
	limits   []int
	streamed bool
}

func (s *listingStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{{ID: 7, Name: "Books", Type: "audiobooks"}}, nil
}

func (s *listingStore) ListAudiobooks(_ context.Context, _ int64, limit, _ int, _ catalog.AccessFilter, q ItemsQuery) ([]*models.MediaItem, int, error) {
	s.queries = append(s.queries, q)
	s.limits = append(s.limits, limit)
	if q.Filter.Kind == FilterRecent || q.Filter.Kind == FilterProgress && q.Filter.Value != ProgressInProgress {
		return nil, 0, nil
	}
	return s.items, len(s.items), nil
}

func (s *listingStore) StreamAudiobooks(_ context.Context, _ int64, _ catalog.AccessFilter, q ItemsQuery, onTotal func(int) error, emit func([]*models.MediaItem) error) error {
	s.queries = append(s.queries, q)
	s.streamed = true
	if len(s.items) == 0 {
		return nil
	}
	if err := onTotal(len(s.items)); err != nil {
		return err
	}
	return emit(s.items)
}

func (s *listingStore) ListAudiobooksCollapsed(_ context.Context, _ int64, _, _ int, _ catalog.AccessFilter, q ItemsQuery) ([]CollapsedAudiobook, int, error) {
	s.queries = append(s.queries, q)
	return s.collapsed, len(s.collapsed), nil
}

func (s *listingStore) ListNewestAuthorsShelf(context.Context, int64, int, catalog.AccessFilter) ([]ShelfAuthor, int, error) {
	return s.authors, len(s.authors), nil
}

func (s *listingStore) ListLibraryNarrators(context.Context, int64, catalog.AccessFilter) ([]NarratorSummary, error) {
	return s.narrators, nil
}

func seriesBook(id, title, series string, index float64) *models.MediaItem {
	return &models.MediaItem{ContentID: id, Type: "audiobook", Title: title,
		AudiobookSeries: []models.AudiobookSeriesMembership{{Name: series, Key: SeriesID(series), Index: &index}}}
}

func getLibrary(t *testing.T, h *Handler, fn http.HandlerFunc, path string) (int, string) {
	t.Helper()
	rec := dispatchABSWithParams(http.MethodGet, path, map[string]string{"libraryId": "7"}, nil, "1", "p1", fn)
	return rec.Code, rec.Body.String()
}

// The items envelope carries exactly ABS's keys: a missing limit is the whole
// library, sortBy and filterBy appear only when sent, and paging values are
// coerced or rejected as the ABS library middleware does.
func TestLibraryItemsEnvelopeAndPaging(t *testing.T) {
	book := &models.MediaItem{ContentID: "b1", Type: "audiobook", Title: "The ADTS Book"}
	for _, tc := range []struct {
		name, query string
		wantCode    int
		wantBody    string
		wantKeys    []string
		wantLimit   float64
		streamed    bool
	}{
		{name: "no limit lists the whole library", query: "", wantCode: 200, streamed: true,
			wantKeys: []string{"collapseseries", "include", "limit", "mediaType", "minified", "offset", "page", "results", "sortDesc", "total"}},
		{name: "sort and filter are echoed", query: "?limit=2&page=1&sort=media.metadata.title&filter=issues&minified=1", wantCode: 200, wantLimit: 2,
			wantKeys: []string{"collapseseries", "filterBy", "include", "limit", "mediaType", "minified", "offset", "page", "results", "sortBy", "sortDesc", "total"}},
		{name: "a limit that is not a number is 0", query: "?limit=abc", wantCode: 200, streamed: true,
			wantKeys: []string{"collapseseries", "include", "limit", "mediaType", "minified", "offset", "page", "results", "sortDesc", "total"}},
		{name: "a negative limit is rejected", query: "?limit=-1", wantCode: 400, wantBody: "Invalid request. limit must be a positive integer"},
		{name: "a fractional page is rejected", query: "?limit=2&page=1.5", wantCode: 400, wantBody: "Invalid request. page must be a positive integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &listingStore{items: []*models.MediaItem{book}}
			h := New(Dependencies{MediaStore: store})
			code, body := getLibrary(t, h, h.handleLibraryItems, "/api/libraries/7/items"+tc.query)
			if code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body=%s", code, tc.wantCode, body)
			}
			if tc.wantBody != "" {
				if body != tc.wantBody {
					t.Errorf("body = %q, want %q", body, tc.wantBody)
				}
				return
			}
			var env map[string]any
			if err := json.Unmarshal([]byte(body), &env); err != nil {
				t.Fatalf("decode: %v; body=%s", err, body)
			}
			var keys []string
			for k := range env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if !slices.Equal(keys, tc.wantKeys) {
				t.Errorf("keys = %v, want %v", keys, tc.wantKeys)
			}
			if env["limit"] != tc.wantLimit || env["mediaType"] != "book" || store.streamed != tc.streamed {
				t.Errorf("limit = %v, mediaType = %v, streamed = %v; want %v, book, %v", env["limit"], env["mediaType"], store.streamed, tc.wantLimit, tc.streamed)
			}
			if tc.wantLimit == 2 && env["offset"] != float64(2) {
				t.Errorf("offset = %v, want 2", env["offset"])
			}
			// Items are always the minified shape, with ABS's titleIgnorePrefix.
			item := env["results"].([]any)[0].(map[string]any)
			meta := item["media"].(map[string]any)["metadata"].(map[string]any)
			if _, full := item["libraryFiles"]; full || meta["titleIgnorePrefix"] != "ADTS Book, The" {
				t.Errorf("item = %v, want the minified shape with titleIgnorePrefix \"ADTS Book, The\"", item)
			}
		})
	}
}

// Filter values decode as ABS decodes them: URL-decoded, then base64, so
// padding a client percent-encoded twice still decodes. A filter outside the
// value groups is a group of its own.
func TestLibraryItemsFilterDecoding(t *testing.T) {
	for _, tc := range []struct {
		name, filter string
		want         Filter
	}{
		{"padding encoded twice", "series.bGFiIHNhZ2E%253D", Filter{Kind: FilterSeries, Value: "lab saga"}},
		{"progress with padding", "progress.bm90LXN0YXJ0ZWQ%3D", Filter{Kind: FilterProgress, Value: ProgressNotStarted}},
		{"url-safe base64 without padding", "narrators.Tm9haCBSZWFkZXI", Filter{Kind: FilterNarrators, Value: "Noah Reader"}},
		{"plain no-series", "series.no-series", Filter{Kind: FilterSeries, Value: SentinelNoSeries}},
		{"bare group", "issues", Filter{Kind: FilterIssues}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &listingStore{}
			h := New(Dependencies{MediaStore: store})
			if code, body := getLibrary(t, h, h.handleLibraryItems, "/api/libraries/7/items?limit=5&filter="+tc.filter); code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", code, body)
			}
			if len(store.queries) != 1 || store.queries[0].Filter != tc.want {
				t.Errorf("filter = %+v, want %+v", store.queries, tc.want)
			}
		})
	}
}

// A collapsed entry carries ABS's collapsedSeries fields, and a series filter
// with collapseseries=1 lists the series' books by sequence, each naming its
// place in the series.
func TestLibraryItemsCollapsedSeries(t *testing.T) {
	first := seriesBook("b1", "The First", "The Saga", 1)
	store := &listingStore{
		items:     []*models.MediaItem{first},
		collapsed: []CollapsedAudiobook{{Item: first, Series: &CollapsedSeriesInfo{ID: "the saga", Name: "The Saga", Sequence: "1", NumBooks: 3, BookIDs: []string{"b1", "b2"}}}},
	}
	h := New(Dependencies{MediaStore: store})

	_, body := getLibrary(t, h, h.handleLibraryItems, "/api/libraries/7/items?limit=10&collapseseries=1")
	var env struct {
		Results []struct {
			CollapsedSeries map[string]any `json:"collapsedSeries"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil || len(env.Results) != 1 {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	cs := env.Results[0].CollapsedSeries
	if cs["nameIgnorePrefix"] != "Saga" || cs["sequence"] != "1" || cs["numBooks"] != float64(3) || len(cs["libraryItemIds"].([]any)) != 2 {
		t.Errorf("collapsedSeries = %v", cs)
	}

	_, body = getLibrary(t, h, h.handleLibraryItems, "/api/libraries/7/items?limit=10&collapseseries=1&sort=bogus&filter=series.dGhlIHNhZ2E%3D")
	var seriesEnv map[string]any
	if err := json.Unmarshal([]byte(body), &seriesEnv); err != nil {
		t.Fatalf("decode: %v", err)
	}
	q := store.queries[len(store.queries)-1]
	if q.Sort != SortSequence || seriesEnv["collapseseries"] != true || seriesEnv["sortBy"] != nil {
		t.Errorf("series filter query = %+v, envelope = %v; want a sequence sort, collapseseries echoed and the invalid sort dropped", q, seriesEnv)
	}
	series := seriesEnv["results"].([]any)[0].(map[string]any)["media"].(map[string]any)["metadata"].(map[string]any)["series"]
	if want := map[string]any{"id": "the saga", "name": "The Saga", "sequence": "1"}; !mapsEqual(series, want) {
		t.Errorf("metadata.series = %v, want %v", series, want)
	}
}

func mapsEqual(got any, want map[string]any) bool {
	m, ok := got.(map[string]any)
	if !ok || len(m) != len(want) {
		return false
	}
	for k, v := range want {
		if m[k] != v {
			return false
		}
	}
	return true
}

// Home shelves use ABS's ids and labels and leave out the empty ones.
func TestPersonalizedOmitsEmptyShelves(t *testing.T) {
	store := &listingStore{
		items:   []*models.MediaItem{{ContentID: "b1", Type: "audiobook", Title: "Listening"}},
		authors: []ShelfAuthor{{AuthorSummary: AuthorSummary{ID: "9", Name: "Ada Lab", NumBooks: 2}, AddedAt: time.UnixMilli(1000), UpdatedAt: time.UnixMilli(2000)}},
	}
	h := New(Dependencies{MediaStore: store})
	code, body := getLibrary(t, h, h.handlePersonalized, "/api/libraries/7/personalized")
	if code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", code, body)
	}
	var shelves []map[string]any
	if err := json.Unmarshal([]byte(body), &shelves); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var ids []string
	for _, s := range shelves {
		ids = append(ids, s["id"].(string))
	}
	if !slices.Equal(ids, []string{"continue-listening", "newest-authors"}) {
		t.Fatalf("shelves = %v, want only continue-listening and newest-authors", ids)
	}
	if s := shelves[1]; s["label"] != "Newest Authors" || s["labelStringKey"] != "LabelNewestAuthors" || s["type"] != "authors" || s["total"] != float64(1) {
		t.Errorf("newest-authors shelf = %v", s)
	}
	// Continue Listening skips progress hidden from it; Recently Added asks
	// for the books added in the last 60 days.
	if q := store.queries[0]; !q.SkipHiddenProgress || q.Sort != SortProgress || !q.Desc {
		t.Errorf("continue listening query = %+v", q)
	}
	if q := store.queries[1]; q.Filter.Kind != FilterRecent || q.Sort != SortAddedAt || !q.Desc {
		t.Errorf("recently added query = %+v", q)
	}
}

// Narrator IDs are the URL-encoded base64 of the name, the value the
// narrators filter takes, listed in natural order.
func TestLibraryNarratorsIDs(t *testing.T) {
	store := &listingStore{narrators: []NarratorSummary{{Name: "Reader 10", NumBooks: 1}, {Name: "Noah Reader", NumBooks: 2}, {Name: "reader 9", NumBooks: 1}}}
	h := New(Dependencies{MediaStore: store})
	_, body := getLibrary(t, h, h.handleLibraryNarrators, "/api/libraries/7/narrators")
	var got struct {
		Narrators []struct {
			ID, Name string
			NumBooks int
		}
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var names []string
	for _, n := range got.Narrators {
		names = append(names, n.Name)
	}
	if !slices.Equal(names, []string{"Noah Reader", "reader 9", "Reader 10"}) || got.Narrators[0].ID != "Tm9haCBSZWFkZXI%3D" || got.Narrators[0].NumBooks != 2 {
		t.Errorf("narrators = %+v", got.Narrators)
	}
}

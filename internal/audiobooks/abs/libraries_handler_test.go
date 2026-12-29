package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// listingStore serves one library and records the listing queries it gets.
type listingStore struct {
	noopMediaStore
	items []*models.MediaItem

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

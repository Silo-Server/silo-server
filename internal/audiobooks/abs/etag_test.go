package abs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
)

type etagTestMediaStore struct {
	listingStore
	byID       map[string]*models.MediaItem
	filesByID  map[string][]*models.MediaFile
	filterData FilterData
	libAuthors []AuthorSummary
}

func (s *etagTestMediaStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	return s.byID[id], nil
}

func (s *etagTestMediaStore) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := make(map[string]*models.MediaItem, len(ids))
	for _, id := range ids {
		if it := s.byID[id]; it != nil {
			out[id] = it
		}
	}
	return out, nil
}

func (s *etagTestMediaStore) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	return s.filesByID[id], nil
}

func (s *etagTestMediaStore) LibraryFilterData(context.Context, int64, catalog.AccessFilter) (FilterData, error) {
	return s.filterData, nil
}

func (s *etagTestMediaStore) ListLibraryAuthors(context.Context, int64, int, int, string, bool, catalog.AccessFilter) ([]AuthorSummary, int, error) {
	return s.libAuthors, len(s.libAuthors), nil
}

type stubRecommender struct {
	ids []string
	err error
}

func (r stubRecommender) Similar(context.Context, string, int) ([]string, error) {
	return r.ids, r.err
}

func TestIfNoneMatchMatchesRFC9110(t *testing.T) {
	const tag = `W/"0123456789abcdef0123456789abcdef"`
	cases := []struct {
		name    string
		headers []string
		want    bool
	}{
		{name: "exact weak match", headers: []string{tag}, want: true},
		{name: "strong client matches weak server", headers: []string{`"0123456789abcdef0123456789abcdef"`}, want: true},
		{name: "lowercase weak prefix rejected", headers: []string{`w/"0123456789abcdef0123456789abcdef"`}, want: false},
		{name: "wildcard matches", headers: []string{"*"}, want: true},
		{name: "wildcard with whitespace matches", headers: []string{"  *  "}, want: true},
		{name: "comma inside quoted tag does not split", headers: []string{`"a,b", ` + tag}, want: true},
		{name: "multiple header lines", headers: []string{`"other"`, tag}, want: true},
		{name: "non-matching list", headers: []string{`W/"aaaa", "bbbb"`}, want: false},
		{name: "unterminated quote", headers: []string{`"0123456789abcdef0123456789abcdef`}, want: false},
		{name: "trailing garbage rejected", headers: []string{`"0123456789abcdef0123456789abcdef"junk`}, want: false},
		{name: "trailing garbage before comma skips to valid next", headers: []string{`"bad"junk, ` + tag}, want: true},
		{name: "empty header", headers: []string{""}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ifNoneMatchMatches(tc.headers, tag); got != tc.want {
				t.Errorf("ifNoneMatchMatches(%v, %q) = %v, want %v", tc.headers, tag, got, tc.want)
			}
		})
	}
}

func TestWriteJSONCachedBehavior(t *testing.T) {
	payload := map[string]any{"ok": true, "title": "Dune"}

	t.Run("unwrapped GET 200 and 304", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		writeJSONCached(rec, req, payload)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		etag := rec.Header().Get("ETag")
		if !strings.HasPrefix(etag, `W/"`) {
			t.Fatalf("ETag = %q, want weak ETag", etag)
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, no-cache" {
			t.Errorf("Cache-Control = %q, want private, no-cache", got)
		}
		if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
			t.Errorf("Vary = %v, want [Accept-Encoding]", got)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
			t.Errorf("Content-Length = %q, want %d", got, rec.Body.Len())
		}

		rec304 := httptest.NewRecorder()
		req304 := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		req304.Header.Set("If-None-Match", etag)
		writeJSONCached(rec304, req304, payload)
		if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
			t.Fatalf("304 = (%d, %d B), want (304, 0 B)", rec304.Code, rec304.Body.Len())
		}
		if got := rec304.Header().Get("ETag"); got != etag {
			t.Errorf("304 ETag = %q, want %q", got, etag)
		}
		if got := rec304.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
			t.Errorf("304 Vary = %v, want [Accept-Encoding]", got)
		}
	})

	t.Run("HEAD omits body and honors If-None-Match", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodHead, "/api/test", nil)
		writeJSONCached(rec, req, payload)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("HEAD = (%d, %d B), want (200, 0 B)", rec.Code, rec.Body.Len())
		}
		if rec.Header().Get("Content-Length") == "" || rec.Header().Get("ETag") == "" {
			t.Fatalf("HEAD missing Content-Length or ETag: %v", rec.Header())
		}
		rec304 := httptest.NewRecorder()
		req304 := httptest.NewRequest(http.MethodHead, "/api/test", nil)
		req304.Header.Set("If-None-Match", rec.Header().Get("ETag"))
		writeJSONCached(rec304, req304, payload)
		if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
			t.Fatalf("HEAD 304 = (%d, %d B), want (304, 0 B)", rec304.Code, rec304.Body.Len())
		}
	})

	t.Run("POST never returns 304", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/test", nil)
		req.Header.Set("If-None-Match", "*")
		writeJSONCached(rec, req, payload)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST status = %d, want 200", rec.Code)
		}
	})

	t.Run("marshal error returns 500 without ETag", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		writeJSONCached(rec, req, make(chan int))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if got := rec.Header().Get("ETag"); got != "" {
			t.Errorf("ETag = %q, want empty on 500", got)
		}
	})
}

type etagTestResp struct {
	status        int
	header        http.Header
	contentLength int64
	body          []byte
}

func newETagTestMediaStore(now time.Time) *etagTestMediaStore {
	idx := 1.0
	book1 := &models.MediaItem{
		ContentID:       "ab-1",
		Type:            "audiobook",
		Title:           "Dune",
		Tagline:         "Fear is the mind-killer",
		Overview:        strings.Repeat("Arrakis is a desert planet rich with spice melange. ", 10),
		Year:            1965,
		Runtime:         1260,
		Genres:          []string{"Science Fiction", "Classic"},
		Studios:         []string{"Macmillan Audio"},
		PosterPath:      "tmdb/ab-1/poster.jpg",
		People:          []models.ItemPerson{{ID: 10, Name: "Frank Herbert", Kind: models.PersonKindAuthor}, {ID: 11, Name: "Scott Brick", Kind: models.PersonKindNarrator}},
		AudiobookSeries: []models.AudiobookSeriesMembership{{Name: "Dune Saga", Key: "dune-saga", Index: &idx}},
		AddedAt:         &now,
		UpdatedAt:       now,
	}
	book2 := &models.MediaItem{
		ContentID: "ab-2",
		Type:      "audiobook",
		Title:     "Dune Messiah",
		Overview:  strings.Repeat("Twelve years after the events of Dune, Paul Muad'Dib rules the galaxy. ", 10),
		Year:      1969,
		Runtime:   540,
		Genres:    []string{"Science Fiction"},
		People:    []models.ItemPerson{{ID: 10, Name: "Frank Herbert", Kind: models.PersonKindAuthor}},
		AddedAt:   &now,
		UpdatedAt: now,
	}
	return &etagTestMediaStore{
		listingStore: listingStore{
			items:   []*models.MediaItem{book1, book2},
			authors: []ShelfAuthor{{AuthorSummary: AuthorSummary{ID: "10", Name: "Frank Herbert", NumBooks: 2}, AddedAt: now, UpdatedAt: now}},
		},
		byID: map[string]*models.MediaItem{"ab-1": book1, "ab-2": book2},
		filesByID: map[string][]*models.MediaFile{
			"ab-1": {{ID: 1, MediaFolderID: 7, FilePath: "/books/dune/01.m4b", FileSize: 123456, Duration: 3600, PreciseDuration: 3600, CodecAudio: "aac", Container: "m4b"}},
		},
		filterData: FilterData{
			Authors:   []NamedID{{ID: "10", Name: "Frank Herbert"}},
			Genres:    []string{"Science Fiction"},
			Tags:      []string{},
			Series:    []NamedID{{ID: "dune-saga", Name: "Dune Saga"}},
			Narrators: []string{"Scott Brick"},
			Languages: []string{"English"},
			BookCount: 2,
			LoadedAt:  now.UnixMilli(),
		},
		libAuthors: []AuthorSummary{{ID: "10", Name: "Frank Herbert", NumBooks: 2, AddedAt: now, UpdatedAt: now}},
	}
}

func newETagTestServer(t *testing.T) func(string, map[string]string) etagTestResp {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	h := New(Dependencies{
		MediaStore:  newETagTestMediaStore(now),
		Recommender: stubRecommender{ids: []string{"ab-2"}},
		ProgressStore: &listedProgressStore{rows: []ProgressRow{
			{UserID: "1", ProfileID: "p1", ContentID: "ab-1", CurrentSeconds: 120, DurationSeconds: 3600, ProgressPct: 0.03, UpdatedAt: now},
		}},
	})

	// Mirror cmd/silo/abs_listener.go + Handler.Mount: httpstream.CompressExcept
	// wrapping accessLog (statusRecorder) wrapping the route handlers.
	router := chi.NewRouter()
	router.Use(httpstream.CompressExcept(SkipMediaCompression))
	router.Use(h.accessLog)
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Auth") == "ok" {
				r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, ctxAuth{UserID: "1", ProfileID: "p1"}))
			}
			next.ServeHTTP(w, r)
		})
	})
	router.Get("/api/libraries", h.handleLibraries)
	router.Get("/api/libraries/{libraryId}", h.handleLibraryDetail)
	router.Get("/api/libraries/{libraryId}/filterdata", h.handleLibraryFilterData)
	router.Get("/api/libraries/{libraryId}/personalized", h.handlePersonalized)
	router.Get("/api/libraries/{libraryId}/items", h.handleLibraryItems)
	router.Get("/api/libraries/{libraryId}/authors", h.handleLibraryAuthors)
	router.Get("/api/items/{id}", h.handleItem)
	router.Get("/api/items/{id}/similar", h.handleSimilarItems)
	router.Get("/api/me/items-in-progress", h.handleItemsInProgress)

	srv := httptest.NewServer(router)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		srv.Close()
	})

	return func(path string, hdrs map[string]string) etagTestResp {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return etagTestResp{
			status:        resp.StatusCode,
			header:        resp.Header.Clone(),
			contentLength: resp.ContentLength,
			body:          body,
		}
	}
}

func TestABSEndpointsWeakETagCompressionAndAuthOrder(t *testing.T) {
	doReq := newETagTestServer(t)

	// Auth must execute before any 304 evaluation.
	for _, path := range []string{"/api/items/ab-1", "/api/items/ab-1/similar", "/api/me/items-in-progress", "/api/libraries/7/personalized"} {
		resp := doReq(path, map[string]string{"If-None-Match": "*"})
		if resp.status != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s with If-None-Match:* = %d, want 401", path, resp.status)
		}
	}

	// Missing item with If-None-Match:* must return 404, not 304.
	if resp404 := doReq("/api/items/missing-book", map[string]string{"X-Test-Auth": "ok", "If-None-Match": "*"}); resp404.status != http.StatusNotFound {
		t.Errorf("missing item with If-None-Match:* = %d, want 404", resp404.status)
	}

	endpoints := []string{
		"/api/libraries",
		"/api/libraries/7",
		"/api/libraries/7?include=filterdata",
		"/api/libraries/7/filterdata",
		"/api/libraries/7/personalized",
		"/api/libraries/7/items?limit=10&page=0",
		"/api/libraries/7/authors",
		"/api/libraries/7/authors?limit=10&page=0",
		"/api/items/ab-1",
		"/api/items/ab-1?expanded=1",
		"/api/items/ab-1?expanded=1&include=progress",
		"/api/items/ab-1/similar",
		"/api/me/items-in-progress",
	}

	for _, path := range endpoints {
		t.Run(path, func(t *testing.T) {
			cold := doReq(path, map[string]string{"X-Test-Auth": "ok", "Accept-Encoding": "gzip"})
			if cold.status != http.StatusOK {
				t.Fatalf("cold %s status = %d, want 200", path, cold.status)
			}
			etag := cold.header.Get("ETag")
			if !strings.HasPrefix(etag, `W/"`) {
				t.Fatalf("cold %s ETag = %q, want weak ETag", path, etag)
			}
			if got := cold.header.Get("Cache-Control"); got != "private, no-cache" {
				t.Errorf("cold %s Cache-Control = %q, want private, no-cache", path, got)
			}
			if got := cold.header.Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Errorf("cold %s Vary = %v, want single [Accept-Encoding]", path, got)
			}
			if cold.contentLength != int64(len(cold.body)) {
				t.Errorf("cold %s Content-Length = %d, want exact %d (no chunked framing)", path, cold.contentLength, len(cold.body))
			}

			warm := doReq(path, map[string]string{
				"X-Test-Auth":     "ok",
				"Accept-Encoding": "gzip",
				"If-None-Match":   etag,
			})
			if warm.status != http.StatusNotModified || len(warm.body) != 0 {
				t.Fatalf("warm %s = (%d, %d B), want (304, 0 B)", path, warm.status, len(warm.body))
			}
			if got := warm.header.Get("ETag"); got != etag {
				t.Errorf("warm %s ETag = %q, want %q", path, got, etag)
			}
			if got := warm.header.Get("Cache-Control"); got != "private, no-cache" {
				t.Errorf("warm %s Cache-Control = %q, want private, no-cache", path, got)
			}
			if got := warm.header.Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Errorf("warm %s Vary = %v, want single [Accept-Encoding]", path, got)
			}
		})
	}

	// Verify single Vary: Accept-Encoding also holds for identity / omitted
	// Accept-Encoding and tiny (<256 B) responses behind CompressExcept + accessLog.
	for _, ae := range []string{"", "identity", "zstd, br, gzip"} {
		hdrs := map[string]string{"X-Test-Auth": "ok"}
		if ae != "" {
			hdrs["Accept-Encoding"] = ae
		}
		resp := doReq("/api/libraries/7", hdrs)
		if resp.status != http.StatusOK {
			t.Fatalf("Accept-Encoding=%q status = %d, want 200", ae, resp.status)
		}
		if got := resp.header.Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
			t.Errorf("Accept-Encoding=%q Vary = %v, want single [Accept-Encoding]", ae, got)
		}
		if resp.contentLength != int64(len(resp.body)) {
			t.Errorf("Accept-Encoding=%q Content-Length = %d, want exact %d", ae, resp.contentLength, len(resp.body))
		}
	}
}

func TestHandleSimilarItemsReturnsMinifiedShape(t *testing.T) {
	idx := 2.0
	book := &models.MediaItem{
		ContentID:       "ab-2",
		Type:            "audiobook",
		Title:           "Dune Messiah",
		Overview:        "Twelve years after Dune.",
		Year:            1969,
		Runtime:         540,
		Genres:          []string{"Science Fiction"},
		People:          []models.ItemPerson{{ID: 10, Name: "Frank Herbert", Kind: models.PersonKindAuthor}, {ID: 11, Name: "Scott Brick", Kind: models.PersonKindNarrator}},
		AudiobookSeries: []models.AudiobookSeriesMembership{{Name: "Dune Saga", Key: "dune-saga", Index: &idx}},
	}
	store := &etagTestMediaStore{
		byID: map[string]*models.MediaItem{"ab-2": book},
	}
	h := New(Dependencies{
		MediaStore:  store,
		Recommender: stubRecommender{ids: []string{"ab-2"}},
	})

	rec := dispatchABSWithParams(http.MethodGet, "/api/items/ab-1/similar", map[string]string{"id": "ab-1"}, nil, "1", "p1", h.handleSimilarItems)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var env map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env["minified"] != true {
		t.Errorf("minified = %v, want true", env["minified"])
	}
	results, ok := env["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("results = %#v, want 1 item", env["results"])
	}
	item := results[0].(map[string]any)
	if _, hasFull := item["libraryFiles"]; hasFull {
		t.Errorf("similar item unexpectedly contains expanded field libraryFiles")
	}
	media := item["media"].(map[string]any)
	for _, expandedKey := range []string{"audioFiles", "tracks", "chapters"} {
		if _, has := media[expandedKey]; has {
			t.Errorf("similar item media unexpectedly contains expanded field %q", expandedKey)
		}
	}
	meta := media["metadata"].(map[string]any)
	if meta["authorName"] != "Frank Herbert" || meta["narratorName"] != "Scott Brick" || meta["seriesName"] != "Dune Saga #2" {
		t.Errorf("minified metadata = %v", meta)
	}
	if _, hasAuthors := meta["authors"]; hasAuthors {
		t.Errorf("minified metadata unexpectedly contains expanded authors[] array")
	}
}

func TestStreamLibraryItemsHasNoEmbeddedNewlines(t *testing.T) {
	store := &listingStore{
		items: []*models.MediaItem{
			{ContentID: "b1", Type: "audiobook", Title: "First Book"},
			{ContentID: "b2", Type: "audiobook", Title: "Second Book"},
			{ContentID: "b3", Type: "audiobook", Title: "Third Book"},
		},
	}
	h := New(Dependencies{MediaStore: store})
	code, body := getLibrary(t, h, h.handleLibraryItems, "/api/libraries/7/items")
	if code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", code, body)
	}
	if strings.Contains(body, "\n") {
		t.Fatalf("streamed items body contains embedded/trailing newlines: %q", body)
	}
	var env struct {
		Results []MinifiedLibraryItem `json:"results"`
		Total   int                   `json:"total"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if env.Total != 3 || len(env.Results) != 3 {
		t.Fatalf("decoded (total=%d, len=%d), want (3, 3)", env.Total, len(env.Results))
	}

	// Empty stream still uses writeJSONCached and supports 304.
	emptyStore := &listingStore{}
	eh := New(Dependencies{MediaStore: emptyStore})
	rec := dispatchABSWithParams(http.MethodGet, "/api/libraries/7/items", map[string]string{"libraryId": "7"}, nil, "1", "p1", eh.handleLibraryItems)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("ETag"), `W/"`) {
		t.Fatalf("empty stream = (%d, ETag=%q), want (200, weak ETag)", rec.Code, rec.Header().Get("ETag"))
	}
}

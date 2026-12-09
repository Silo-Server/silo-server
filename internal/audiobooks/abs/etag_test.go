package abs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// TestWriteJSONTaggedRevalidates drives the tagged writer through the ABS
// listener's compressor: a 304 must carry the Vary its 200 gets, and a body
// over the cap goes out untagged.
func TestWriteJSONTaggedRevalidates(t *testing.T) {
	small := map[string]any{"libraryItems": []string{strings.Repeat("book ", 100)}}
	large := map[string]any{"libraryItems": []string{strings.Repeat("x", maxTaggedJSON)}}
	var payload any
	handler := httpstream.CompressExcept(SkipMediaCompression)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONTagged(w, r, payload)
	}))
	get := func(ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/me/items-in-progress", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	payload = small
	first := get("")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || !strings.HasPrefix(tag, `W/"`) {
		t.Fatalf("first GET = %d with ETag %q, want 200 with a weak tag", first.Code, tag)
	}
	if got := first.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("Cache-Control = %q, want private, no-cache", got)
	}

	for _, field := range []string{tag, `"other", ` + tag, "*"} {
		rec := get(field)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
			t.Fatalf("If-None-Match %s = %d with %d body bytes, want 304 and none", field, rec.Code, rec.Body.Len())
		}
		if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
			t.Errorf("304 Vary = %q, want [Accept-Encoding]", got)
		}
		if got := rec.Header().Get("ETag"); got != tag {
			t.Errorf("304 ETag = %q, want %q", got, tag)
		}
	}

	if rec := get(`W/"stale"`); rec.Code != http.StatusOK {
		t.Errorf("stale If-None-Match = %d, want 200", rec.Code)
	}

	// Past the cap the body streams out untagged and whole.
	rec := httptest.NewRecorder()
	writeJSONTagged(rec, httptest.NewRequest(http.MethodGet, "/api/libraries/7/authors", nil), large)
	want, _ := json.Marshal(large)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != "" || rec.Body.String() != string(want)+"\n" {
		t.Errorf("large body = %d with ETag %q and %d body bytes, want 200 untagged with %d", rec.Code, rec.Header().Get("ETag"), rec.Body.Len(), len(want)+1)
	}
}

// TestTaggedRoutesThroughRouter drives the mounted router: a request without
// a token gets 401 even with a current tag, HEAD gets the tag and no body, a
// progress write changes the next response and its tag, and a page sorted at
// random goes out untagged.
func TestTaggedRoutesThroughRouter(t *testing.T) {
	c := newABSRouterClient(t)
	send := func(method, path, token, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		c.router.ServeHTTP(rec, req)
		return rec
	}
	const inProgress = "/api/me/items-in-progress"

	first := send(http.MethodGet, inProgress, c.token, "")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("GET = %d with ETag %q, want 200 tagged", first.Code, tag)
	}
	if rec := send(http.MethodGet, inProgress, c.token, tag); rec.Code != http.StatusNotModified {
		t.Errorf("GET with its tag = %d, want 304", rec.Code)
	}
	if rec := send(http.MethodGet, inProgress, "", tag); rec.Code != http.StatusUnauthorized || rec.Header().Get("ETag") != "" {
		t.Errorf("GET without a token = %d with ETag %q, want 401 untagged", rec.Code, rec.Header().Get("ETag"))
	}
	if rec := send(http.MethodHead, inProgress, c.token, ""); rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag {
		t.Errorf("HEAD = %d with %d body bytes and ETag %q, want 200, none and %q", rec.Code, rec.Body.Len(), rec.Header().Get("ETag"), tag)
	}

	c.expect(http.MethodPatch, "/api/me/progress/book", `{"currentTime":100,"duration":300}`, http.StatusOK, "OK")
	after := send(http.MethodGet, inProgress, c.token, tag)
	if newTag := after.Header().Get("ETag"); after.Code != http.StatusOK || newTag == "" || newTag == tag || !strings.Contains(after.Body.String(), `"id":"book"`) {
		t.Errorf("GET after a progress write = %d with ETag %q and body %s, want 200 listing the book under a new tag", after.Code, newTag, after.Body.String())
	}

	for _, path := range []string{"/api/libraries/7/items?limit=10&sort=random", "/api/libraries/7/series?limit=10&sort=random"} {
		if rec := send(http.MethodGet, path, c.token, ""); rec.Code != http.StatusOK || rec.Header().Get("ETag") != "" {
			t.Errorf("GET %s = %d with ETag %q, want 200 untagged", path, rec.Code, rec.Header().Get("ETag"))
		}
	}
}

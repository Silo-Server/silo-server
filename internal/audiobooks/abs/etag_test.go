package abs

import (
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

	payload = large
	if rec := get(""); rec.Code != http.StatusOK || rec.Header().Get("ETag") != "" {
		t.Errorf("large body = %d with ETag %q, want 200 untagged", rec.Code, rec.Header().Get("ETag"))
	}
}

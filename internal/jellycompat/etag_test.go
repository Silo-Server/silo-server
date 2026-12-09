package jellycompat

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWriteJSONWithETag: a reply up to maxETagBody gets a weak ETag and a
// GET naming it gets a 304; a longer reply goes out whole without a
// validator, and a request method other than GET or HEAD never gets a 304.
func TestWriteJSONWithETag(t *testing.T) {
	small := map[string]string{"Name": "Item"}
	large := map[string]string{"Overview": strings.Repeat("x", maxETagBody)}
	serve := func(method string, v any, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/Items", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		writeJSONWithETag(rec, req, v)
		return rec
	}

	first := serve(http.MethodGet, small, "")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || !strings.HasPrefix(etag, `W/"`) || first.Header().Get("Cache-Control") != compatJSONCacheControl {
		t.Fatalf("small reply: status=%d header=%v", first.Code, first.Header())
	}
	if got := serve(http.MethodGet, small, etag); got.Code != http.StatusNotModified || got.Body.Len() != 0 || got.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("revalidation: status=%d body=%q header=%v", got.Code, got.Body.String(), got.Header())
	}
	if got := serve(http.MethodPost, small, etag); got.Code != http.StatusOK {
		t.Errorf("POST naming the tag: status=%d, want 200", got.Code)
	}

	got := serve(http.MethodGet, large, "*")
	want, _ := json.Marshal(large)
	if got.Code != http.StatusOK || got.Header().Get("ETag") != "" || !bytes.Equal(bytes.TrimSpace(got.Body.Bytes()), want) {
		t.Errorf("large reply: status=%d ETag=%q body length %d, want 200 without ETag and %d bytes", got.Code, got.Header().Get("ETag"), got.Body.Len(), len(want))
	}

	// A reused buffer that a reply outgrows grows no further than maxETagBody.
	body := &etagBody{w: httptest.NewRecorder(), buf: make([]byte, 0, maxETagBody*3/4)}
	if _, err := body.Write(make([]byte, maxETagBody*7/8)); err != nil || body.streaming || cap(body.buf) > maxETagBody {
		t.Errorf("held %d bytes in a buffer of %d (streaming=%v, err=%v), want at most %d", len(body.buf), cap(body.buf), body.streaming, err, maxETagBody)
	}
}

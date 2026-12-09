package jellycompat

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/trickplay"
)

type countingConditionalTrickplay struct {
	data        []byte
	etag        string
	bodyOpens   int
	statOpens   int
	notModCalls int
}

func (c *countingConditionalTrickplay) OpenSheet(_ context.Context, _, _, _ int) (io.ReadCloser, string, bool, error) {
	c.bodyOpens++
	return io.NopCloser(bytes.NewReader(c.data)), c.etag, true, nil
}

func (c *countingConditionalTrickplay) OpenSheetConditional(_ context.Context, _, _, _ int, opts trickplay.SheetOpenOptions) (trickplay.OpenedSheet, bool, error) {
	if opts.IfNoneMatch != "" && trickplay.ETagMatches(opts.IfNoneMatch, c.etag) {
		c.notModCalls++
		return trickplay.OpenedSheet{ETag: c.etag, NotModified: true}, true, nil
	}
	if opts.MetadataOnly {
		c.statOpens++
		return trickplay.OpenedSheet{ETag: c.etag, Size: int64(len(c.data)), HasSize: true}, true, nil
	}
	c.bodyOpens++
	return trickplay.OpenedSheet{
		Body:    io.NopCloser(bytes.NewReader(c.data)),
		ETag:    c.etag,
		Size:    int64(len(c.data)),
		HasSize: true,
	}, true, nil
}

func TestHandleTrickplaySheetPreS3ETagContentLengthAndCachePolicy(t *testing.T) {
	handler, _ := newTwoVersionPlaybackInfoHandler(t)
	payload := bytes.Repeat([]byte("abcd"), 4096) // 16384 bytes
	sheets := &countingConditionalTrickplay{data: payload, etag: `"900-0"`}
	handler.Trickplay = sheets

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(context.WithValue(r.Context(), compatSessionKey, &Session{Token: "token-1"}))
			next.ServeHTTP(w, r)
		})
	})
	router.Get(compatTrickplaySheetRoute, handler.HandleTrickplaySheet)
	router.Head(compatTrickplaySheetRoute, handler.HandleTrickplaySheet)

	itemID := handler.codec.EncodeStringID(EncodedIDItem, "movie-1")
	sourceID := handler.codec.EncodeIntID(EncodedIDMediaSource, 42)
	pinnedPath := "/Videos/" + itemID + "/Trickplay/300/0.jpg?MediaSourceId=" + sourceID

	// 1. Source-pinned GET emits exact Content-Length and 24h private Cache-Control (not immutable).
	rec := getWithToken(router, pinnedPath)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(payload) {
		t.Fatalf("pinned GET: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(payload))
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=86400" {
		t.Fatalf("pinned Cache-Control = %q, want private, max-age=86400", got)
	}
	if sheets.bodyOpens != 1 {
		t.Fatalf("bodyOpens = %d, want 1", sheets.bodyOpens)
	}

	// 2. Conditional GET with matching If-None-Match does NOT open body from storage.
	notMod := getWithToken(router, pinnedPath, "If-None-Match", `W/"900-0"`)
	if notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 || notMod.Header().Get("ETag") != `"900-0"` || notMod.Header().Get("Cache-Control") != "private, max-age=86400" {
		t.Fatalf("pinned 304: status=%d len=%d headers=%v", notMod.Code, notMod.Body.Len(), notMod.Header())
	}
	if sheets.bodyOpens != 1 || sheets.notModCalls != 1 {
		t.Fatalf("304 should skip storage body read: bodyOpens=%d notModCalls=%d", sheets.bodyOpens, sheets.notModCalls)
	}

	// 2b. Multi-header If-None-Match (RFC 9110 §5.3) matches across header lines with 0 storage body reads.
	multiReq := httptest.NewRequest(http.MethodGet, pinnedPath, nil)
	multiReq.Header.Set("X-Emby-Token", "token")
	multiReq.Header.Add("If-None-Match", `"899-0"`)
	multiReq.Header.Add("If-None-Match", `"900-0"`)
	multiRec := httptest.NewRecorder()
	router.ServeHTTP(multiRec, multiReq)
	if multiRec.Code != http.StatusNotModified || multiRec.Body.Len() != 0 || sheets.bodyOpens != 1 || sheets.notModCalls != 2 {
		t.Fatalf("multi-header 304: status=%d len=%d bodyOpens=%d notModCalls=%d", multiRec.Code, multiRec.Body.Len(), sheets.bodyOpens, sheets.notModCalls)
	}

	// 3. HEAD uses MetadataOnly (0 body opens) and emits exact Content-Length.
	headReq := httptest.NewRequest(http.MethodHead, pinnedPath, nil)
	headReq.Header.Set("X-Emby-Token", "token")
	headRec := httptest.NewRecorder()
	router.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("pinned HEAD: status=%d len=%d headers=%v", headRec.Code, headRec.Body.Len(), headRec.Header())
	}
	if sheets.bodyOpens != 1 || sheets.statOpens != 1 {
		t.Fatalf("HEAD should stat only: bodyOpens=%d statOpens=%d", sheets.bodyOpens, sheets.statOpens)
	}

	// 4. Unpinned item-level URL keeps private, no-cache so version switches revalidate.
	unpinned := getWithToken(router, "/Videos/"+itemID+"/Trickplay/300/0.jpg")
	if unpinned.Code != http.StatusOK || unpinned.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("unpinned GET: status=%d Cache-Control=%q", unpinned.Code, unpinned.Header().Get("Cache-Control"))
	}
}

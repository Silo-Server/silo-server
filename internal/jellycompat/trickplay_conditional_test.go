package jellycompat

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/trickplay"
)

type countingConditionalTrickplay struct {
	data      []byte
	etag      string
	bodyOpens int
	statOpens int
}

func (c *countingConditionalTrickplay) OpenSheet(_ context.Context, _, _, _ int, opts trickplay.SheetOpenOptions) (trickplay.OpenedSheet, bool, error) {
	sheet := openedFakeSheet("", c.etag, opts)
	switch {
	case sheet.NotModified:
	case opts.MetadataOnly:
		c.statOpens++
		sheet = trickplay.OpenedSheet{ETag: c.etag, Size: int64(len(c.data)), HasSize: true}
	default:
		c.bodyOpens++
		sheet = trickplay.OpenedSheet{Body: io.NopCloser(bytes.NewReader(c.data)), ETag: c.etag, Size: int64(len(c.data)), HasSize: true}
	}
	return sheet, true, nil
}

// TestHandleTrickplaySheetPassesPreconditionsAndHead pins what the handler
// hands the reader: every If-None-Match line, and HEAD as a metadata-only
// read. A source-pinned URL still revalidates: regeneration keeps the URL. It
// goes through the production router, so a HEAD route it lacks answers 405.
func TestHandleTrickplaySheetPassesPreconditionsAndHead(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token", StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	codec := NewResourceIDCodec()
	codec.SetMediaSourceOwnerLookup(mediaSourceOwners{42: "movie-1"})
	payload := bytes.Repeat([]byte("abcd"), 4096)
	sheets := &countingConditionalTrickplay{data: payload, etag: `"900-0"`}
	router := NewRouter(Dependencies{
		Config:         cfg,
		SessionStore:   sessions,
		PlaybackStore:  NewPlaybackSessionStore(time.Hour, nil),
		ContentService: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{subtitleSelectionVersion()}}},
		IDCodec:        codec,
		Trickplay:      sheets,
	})

	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	sourceID := codec.EncodeIntID(EncodedIDMediaSource, 42)
	pinnedPath := "/Videos/" + itemID + "/Trickplay/300/0.jpg?MediaSourceId=" + sourceID

	rec := getWithToken(router, pinnedPath)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(payload) || rec.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("pinned GET: status=%d len=%d headers=%v", rec.Code, rec.Body.Len(), rec.Header())
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("pinned Cache-Control = %q, want private, no-cache", got)
	}

	multiReq := httptest.NewRequest(http.MethodGet, pinnedPath, nil)
	multiReq.Header.Set("X-Emby-Token", "token")
	multiReq.Header.Add("If-None-Match", `"899-0"`)
	multiReq.Header.Add("If-None-Match", `W/"900-0"`)
	multiRec := httptest.NewRecorder()
	router.ServeHTTP(multiRec, multiReq)
	if multiRec.Code != http.StatusNotModified || multiRec.Body.Len() != 0 || multiRec.Header().Get("ETag") != `"900-0"` || sheets.bodyOpens != 1 {
		t.Fatalf("second If-None-Match line: status=%d len=%d bodyOpens=%d", multiRec.Code, multiRec.Body.Len(), sheets.bodyOpens)
	}

	headReq := httptest.NewRequest(http.MethodHead, pinnedPath, nil)
	headReq.Header.Set("X-Emby-Token", "token")
	headRec := httptest.NewRecorder()
	router.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("HEAD: status=%d len=%d headers=%v", headRec.Code, headRec.Body.Len(), headRec.Header())
	}
	if sheets.bodyOpens != 1 || sheets.statOpens != 1 {
		t.Fatalf("HEAD opened the body: bodyOpens=%d statOpens=%d", sheets.bodyOpens, sheets.statOpens)
	}
}

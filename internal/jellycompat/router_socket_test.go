package jellycompat

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

const compatSocketToken = "compat-socket-token"

func TestMountedCompatRouterPreservesMediaHTTPAndCompression(t *testing.T) {
	server, client, mediaURL, itemURL := newCompatSocketServer(t)

	full := compatSocketRequest(t, client, http.MethodGet, mediaURL, nil)
	etag := full.Header.Get("ETag")
	assertCompatSocketResponse(t, full, http.StatusOK, "0123456789abcdefghijklmnopqrstuvwxyz")
	_ = full.Body.Close()
	if etag == "" {
		t.Fatal("media response omitted ETag")
	}
	head := compatSocketRequest(t, client, http.MethodHead, mediaURL, nil)
	assertCompatSocketResponse(t, head, http.StatusOK, "")
	_ = head.Body.Close()
	singleRange := compatSocketRequest(t, client, http.MethodGet, mediaURL, map[string]string{"Range": "bytes=2-5"})
	assertCompatSocketResponse(t, singleRange, http.StatusPartialContent, "2345")
	_ = singleRange.Body.Close()

	gzipMedia := compatSocketRequest(t, client, http.MethodGet, mediaURL, map[string]string{"Accept-Encoding": "gzip"})
	if encoding := gzipMedia.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("media Content-Encoding = %q, want empty", encoding)
	}
	assertCompatSocketResponse(t, gzipMedia, http.StatusOK, "0123456789abcdefghijklmnopqrstuvwxyz")
	_ = gzipMedia.Body.Close()

	// Tiny JSON (<256 B) stays identity with exact Content-Length and weak ETag.
	infoResp := compatSocketRequest(t, client, http.MethodGet, server.URL+"/System/Info/Public", map[string]string{"Accept-Encoding": "gzip"})
	infoBody, err := io.ReadAll(infoResp.Body)
	_ = infoResp.Body.Close()
	if err != nil || infoResp.StatusCode != http.StatusOK || !bytes.Contains(infoBody, []byte(`"ProductName":"Jellyfin Server"`)) {
		t.Fatalf("public info invalid: status=%d body=%q err=%v", infoResp.StatusCode, infoBody, err)
	}
	if encoding := infoResp.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("tiny JSON Content-Encoding = %q, want identity", encoding)
	}
	if infoResp.ContentLength != int64(len(infoBody)) || len(infoResp.TransferEncoding) != 0 {
		t.Fatalf("tiny JSON framing: Content-Length=%d len=%d TE=%v", infoResp.ContentLength, len(infoBody), infoResp.TransferEncoding)
	}
	infoETag := infoResp.Header.Get("ETag")
	if !strings.HasPrefix(infoETag, `W/"`) {
		t.Fatalf("tiny JSON ETag = %q, want weak ETag", infoETag)
	}
	info304 := compatSocketRequest(t, client, http.MethodGet, server.URL+"/System/Info/Public", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": infoETag})
	_ = info304.Body.Close()
	if info304.StatusCode != http.StatusNotModified {
		t.Fatalf("public info revalidation status = %d, want 304", info304.StatusCode)
	}

	// Larger JSON (>=256 B) compresses with exact encoded Content-Length, single Vary, and weak ETag.
	jsonResp := compatSocketRequest(t, client, http.MethodGet, itemURL, map[string]string{
		"Accept-Encoding": "gzip",
		"X-Emby-Token":    compatSocketToken,
	})
	defer func() { _ = jsonResp.Body.Close() }()
	if encoding := jsonResp.Header.Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("JSON Content-Encoding = %q, want gzip", encoding)
	}
	if vary := jsonResp.Header.Values("Vary"); !compatHeaderContains(vary, "Accept-Encoding") {
		t.Fatalf("JSON Vary = %q, want Accept-Encoding", vary)
	}
	if len(jsonResp.TransferEncoding) != 0 || jsonResp.ContentLength <= 0 {
		t.Fatalf("compressed JSON framing: Content-Length=%d TE=%v", jsonResp.ContentLength, jsonResp.TransferEncoding)
	}
	itemETag := jsonResp.Header.Get("ETag")
	if !strings.HasPrefix(itemETag, `W/"`) {
		t.Fatalf("item ETag = %q, want weak ETag", itemETag)
	}
	zr, err := gzip.NewReader(jsonResp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = zr.Close() }()
	body, err := io.ReadAll(zr)
	if err != nil || !bytes.Contains(body, []byte(`"Name":"Socket Movie"`)) {
		t.Fatalf("compressed JSON body invalid: body=%q err=%v", body, err)
	}
	item304 := compatSocketRequest(t, client, http.MethodGet, itemURL, map[string]string{
		"Accept-Encoding": "gzip",
		"X-Emby-Token":    compatSocketToken,
		"If-None-Match":   itemETag,
	})
	_ = item304.Body.Close()
	if item304.StatusCode != http.StatusNotModified {
		t.Fatalf("item revalidation status = %d, want 304", item304.StatusCode)
	}
}

func newCompatSocketServer(t *testing.T) (*httptest.Server, *http.Client, string, string) {
	t.Helper()
	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mp4")
	if err := os.WriteFile(filePath, []byte("0123456789abcdefghijklmnopqrstuvwxyz"), 0o644); err != nil {
		t.Fatalf("write media: %v", err)
	}
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	store := NewSessionStore(time.Hour, nil)
	if err := store.Put(Session{Token: compatSocketToken, StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
		t.Fatalf("put compat session: %v", err)
	}
	codec := NewResourceIDCodec()
	contentID := "socket-movie"
	detail := &upstreamItemDetail{
		ContentID: contentID,
		Type:      "movie",
		Title:     "Socket Movie",
		PosterURL: "https://images.invalid/poster.jpg",
		Versions: []catalog.FileVersion{{
			FileID:    42,
			FilePath:  filePath,
			Container: "mp4",
			Duration:  3600,
			FileSize:  36,
			AddedAt:   time.Now(),
		}},
	}
	router := NewRouter(Dependencies{
		Config:         cfg,
		SessionStore:   store,
		IDCodec:        codec,
		ContentService: &stubContentService{detail: detail},
		FileResolver:   testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: filePath}},
		SessionMgr:     &testCompatSessionManager{},
	})
	server := httptest.NewUnstartedServer(router)
	server.Start()
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)
	itemID := codec.EncodeStringID(EncodedIDItem, contentID)
	mediaURL := server.URL + "/Videos/" + itemID + "/stream.mp4?static=true&api_key=" + compatSocketToken
	itemURL := server.URL + "/Items/" + itemID
	return server, client, mediaURL, itemURL
}

func compatSocketRequest(t *testing.T, client *http.Client, method, url string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, url, err)
	}
	return resp
}

func assertCompatSocketResponse(t *testing.T, resp *http.Response, wantStatus int, wantBody string) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != wantStatus || string(body) != wantBody {
		t.Fatalf("status/body = %d, %q; want %d, %q", resp.StatusCode, body, wantStatus, wantBody)
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("media Content-Encoding = %q, want empty", encoding)
	}
}

func compatHeaderContains(values []string, want string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

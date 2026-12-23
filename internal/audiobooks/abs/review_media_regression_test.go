package abs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestShareDownloadExcludesSubfolderBookAndIgnoredDir guards S2: a downloadable
// share ZIP must contain only the authorized book's indexed files and its own
// sidecars, never separate books in subfolders, extras folders, or .siloignore
// subtrees.
func TestShareDownloadExcludesSubfolderBookAndIgnoredDir(t *testing.T) {
	hb := newH2Harness(t)
	bookDir := filepath.Dir(hb.media.files["b1"][0].FilePath)
	for _, f := range hb.media.files["b1"] {
		f.ObservedRootPath = bookDir
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(bookDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("cover.jpg", "book-cover")
	mustWrite("OtherBook/ch01.mp3", "secret-book-audio")
	mustWrite("OtherBook/notes.txt", "secret-book-notes")
	mustWrite("NestedMultiDisc/cover.jpg", "nested-book-cover")
	mustWrite("NestedMultiDisc/book2.epub", "nested-book-epub")
	mustWrite("NestedMultiDisc/Disc 1/ch01.mp3", "nested-book-audio")
	mustWrite("Bonus/extra.mp3", "bonus-audio")
	mustWrite("Private/.siloignore", "")
	mustWrite("Private/secret.txt", "ignored-secret")
	mustWrite("unindexed.mp3", "unindexed-audio")

	rec := hb.do("1", http.MethodPost, "/api/share/mediaitem",
		`{"slug":"s-scoped","mediaItemType":"book","mediaItemId":"b1","expiresAt":0,"isDownloadable":true}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create share = %d %s", rec.Code, rec.Body)
	}
	page := hb.do("", http.MethodGet, "/public/share/s-scoped", "", "")
	if page.Code != http.StatusOK {
		t.Fatalf("open share = %d %s", page.Code, page.Body)
	}
	cookie := page.Result().Cookies()[0].Value
	dl := hb.do("", http.MethodGet, "/public/share/s-scoped/download", "", cookie)
	if dl.Code != http.StatusOK {
		t.Fatalf("share download = %d %s", dl.Code, dl.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(dl.Body.Bytes()), int64(dl.Body.Len()))
	if err != nil {
		t.Fatalf("zip reader: %v", err)
	}
	names := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"01.mp3", "02.mp3", "cover.jpg"} {
		if !names[want] {
			t.Errorf("share zip missing %q; got %v", want, names)
		}
	}
	for _, forbid := range []string{
		"OtherBook/ch01.mp3", "OtherBook/notes.txt",
		"NestedMultiDisc/cover.jpg", "NestedMultiDisc/book2.epub", "NestedMultiDisc/Disc 1/ch01.mp3",
		"Bonus/extra.mp3", "Private/secret.txt", "unindexed.mp3",
	} {
		if names[forbid] {
			t.Errorf("share zip leaked %q", forbid)
		}
	}
}

// TestItemFolderFileSetsSandboxAndAttachmentForHTML guards SW6: non-audio
// sidecar files served via /api/items/{id}/file/{ino} must send sandbox CSP,
// nosniff, and Content-Disposition: attachment for active markup types.
func TestItemFolderFileSetsSandboxAndAttachmentForHTML(t *testing.T) {
	hb := newH2Harness(t)
	bookDir := filepath.Dir(hb.media.files["b1"][0].FilePath)
	for _, f := range hb.media.files["b1"] {
		f.ObservedRootPath = bookDir
	}
	htmlPath := filepath.Join(bookDir, "notes.html")
	if err := os.WriteFile(htmlPath, []byte("<html><script>alert(1)</script></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := hb.do("2", http.MethodGet, "/api/items/b1/file/"+inoForPath(htmlPath), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("file status = %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("CSP = %q, want sandbox", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Errorf("Content-Disposition = %q, want attachment", got)
	}
}

// TestSharePageGeneratesServerSessionIDAndScopesCookiePath guards A-A1#2:
// opening a public share ignores attacker-chosen UUIDv4 cookie values and
// scopes the session cookie Path to the share slug.
func TestSharePageGeneratesServerSessionIDAndScopesCookiePath(t *testing.T) {
	hb := newH2Harness(t)
	if rec := hb.do("1", http.MethodPost, "/api/share/mediaitem",
		`{"slug":"alpha","mediaItemType":"book","mediaItemId":"b1","expiresAt":0}`, ""); rec.Code != http.StatusCreated {
		t.Fatalf("create share = %d %s", rec.Code, rec.Body)
	}
	attackerID := "11111111-1111-4111-8111-111111111111"
	rec := hb.do("", http.MethodGet, "/public/share/alpha", "", attackerID)
	if rec.Code != http.StatusOK {
		t.Fatalf("open share = %d %s", rec.Code, rec.Body)
	}
	var sessionCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == shareSessionCookie {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing share_session_id cookie")
	}
	if sessionCookie.Value == attackerID {
		t.Errorf("adopted client-supplied cookie UUID %q as new share session ID", attackerID)
	}
	if sessionCookie.Path != "/public/share/alpha" {
		t.Errorf("cookie Path = %q, want /public/share/alpha", sessionCookie.Path)
	}

	// Opening the same share under /abs/public/share/{slug} must advertise
	// track URLs under /abs/public/share/{slug}/track/ so the scoped cookie
	// is sent on track requests.
	absRec := hb.do("", http.MethodGet, "/abs/public/share/alpha", "", "")
	if absRec.Code != http.StatusOK {
		t.Fatalf("open /abs share = %d %s", absRec.Code, absRec.Body)
	}
	var absCookie *http.Cookie
	for _, c := range absRec.Result().Cookies() {
		if c.Name == shareSessionCookie {
			absCookie = c
		}
	}
	if absCookie == nil || absCookie.Path != "/abs/public/share/alpha" {
		t.Fatalf("/abs cookie = %+v, want Path=/abs/public/share/alpha", absCookie)
	}
	var absPayload struct {
		PlaybackSession struct {
			AudioTracks []struct {
				ContentURL string `json:"contentUrl"`
			} `json:"audioTracks"`
		} `json:"playbackSession"`
	}
	if err := json.Unmarshal(absRec.Body.Bytes(), &absPayload); err != nil {
		t.Fatalf("unmarshal /abs share response: %v", err)
	}
	if len(absPayload.PlaybackSession.AudioTracks) == 0 ||
		!strings.HasPrefix(absPayload.PlaybackSession.AudioTracks[0].ContentURL, "/abs/public/share/alpha/track/") {
		t.Errorf("/abs share track contentUrl = %+v, want prefix /abs/public/share/alpha/track/", absPayload.PlaybackSession.AudioTracks)
	}
}

// TestPublicFeedSlugGuessesAreRateLimited guards T44 and O8/S11: repeated
// unauthenticated misses on /feed/{slug} from one IP hit 429 Too Many Requests,
// while valid live feed and episode requests are not throttled past 60 calls.
func TestPublicFeedSlugGuessesAreRateLimited(t *testing.T) {
	hb := newH2Harness(t)
	if rec := hb.do("1", http.MethodPost, "/api/feeds/item/b1/open",
		`{"serverAddress":"https://books.example.test","slug":"live-feed"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("open live feed = %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 70; i++ {
		rec := hb.do("", http.MethodGet, "/feed/live-feed/item/11/media.mp3", "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("valid feed episode request #%d = %d, want 200", i+1, rec.Code)
		}
	}
	limited := false
	for i := 0; i < 65 && !limited; i++ {
		rec := hb.do("", http.MethodGet, "/feed/nonexistent-guess", "", "")
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			if rec.Header().Get("Retry-After") == "" {
				t.Error("429 response missing Retry-After header")
			}
		}
	}
	if !limited {
		t.Fatal("public feed slug lookups were never rate-limited")
	}
}

type posterStub struct {
	*catalogStub
	poster string
}

func (p *posterStub) AudiobookPosterPath(_ context.Context, _ string) (string, error) {
	return p.poster, nil
}

// TestCoverTranscodeBlocksLoopbackSSRF guards T2/A-A3#1: unauthenticated
// cover transcoding must not fetch loopback/private HTTP targets.
func TestCoverTranscodeBlocksLoopbackSSRF(t *testing.T) {
	var hits atomic.Int32
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBuf.Bytes())
	}))
	defer srv.Close()

	media := &posterStub{catalogStub: newCatalogStub("Dune"), poster: "local/covers/b1.webp"}
	h := New(Dependencies{
		Config:     &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		TokenStore: newMemTokenStore(),
		MediaStore: media,
		CoverResolver: func(_ context.Context, _, _ string) string {
			return srv.URL + "/cover.png"
		},
	})
	r := chi.NewRouter()
	h.Mount(r)

	req := httptest.NewRequest(http.MethodGet, "/api/items/b1/cover?format=jpeg", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("loopback cover transcode status = %d, want 404", rec.Code)
	}
	if hits.Load() != 0 {
		t.Errorf("loopback server received %d requests, want 0", hits.Load())
	}
}

func assertABSPrivateNoStore(t *testing.T, h http.Header, wantVary ...string) {
	t.Helper()
	if got := h.Values("Cache-Control"); len(got) != 1 || got[0] != "private, no-store" {
		t.Errorf("Cache-Control = %q, want [\"private, no-store\"]", got)
	}
	if got := h.Get("CDN-Cache-Control"); got != "no-store" {
		t.Errorf("CDN-Cache-Control = %q, want no-store", got)
	}
	if got := h.Get("Surrogate-Control"); got != "no-store" {
		t.Errorf("Surrogate-Control = %q, want no-store", got)
	}
	if len(wantVary) > 0 {
		seen := map[string]bool{}
		for _, line := range h.Values("Vary") {
			for field := range strings.SplitSeq(line, ",") {
				if field = strings.ToLower(strings.TrimSpace(field)); field != "" {
					seen[field] = true
				}
			}
		}
		for _, field := range wantVary {
			if !seen[strings.ToLower(field)] {
				t.Errorf("Vary = %q, want it to include %q", h.Values("Vary"), field)
			}
		}
	}
}

// TestABSMediaByteRoutesSendPrivateCacheControl verifies that authorized
// Audiobookshelf audio, folder-file, download, public-track, and share byte
// responses forbid shared-cache storage and never send Cache-Control: public.
func TestABSMediaByteRoutesSendPrivateCacheControl(t *testing.T) {
	hb := newH2Harness(t)
	bookDir := filepath.Dir(hb.media.files["b1"][0].FilePath)
	for _, f := range hb.media.files["b1"] {
		f.ObservedRootPath = bookDir
	}
	audioIno := inoForPath(hb.media.files["b1"][0].FilePath)
	notePath := filepath.Join(bookDir, "notes.txt")
	if err := os.WriteFile(notePath, []byte("private notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	noteIno := inoForPath(notePath)

	t.Run("audio file stream", func(t *testing.T) {
		rec := hb.do("2", http.MethodGet, "/api/items/b1/file/"+audioIno, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		assertABSPrivateNoStore(t, rec.Header(), "Authorization")
	})

	t.Run("audio file download", func(t *testing.T) {
		rec := hb.do("2", http.MethodGet, "/api/items/b1/file/"+audioIno+"/download", "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		assertABSPrivateNoStore(t, rec.Header(), "Authorization")
	})

	t.Run("non-audio folder file", func(t *testing.T) {
		rec := hb.do("2", http.MethodGet, "/api/items/b1/file/"+noteIno, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		assertABSPrivateNoStore(t, rec.Header(), "Authorization")
	})

	t.Run("book zip download", func(t *testing.T) {
		rec := hb.do("2", http.MethodGet, "/api/items/b1/download", "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		assertABSPrivateNoStore(t, rec.Header(), "Authorization")
	})

	t.Run("public session track", func(t *testing.T) {
		deps := absPublicTrackDeps(t, "sid-cache-1", "book-1", "42", []byte("audio-bytes"))
		server := absTelemetryServer(t, nil, deps)
		resp, err := server.Client().Get(server.URL + "/public/session/sid-cache-1/track/1")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		assertABSPrivateNoStore(t, resp.Header)
	})

	t.Run("share track and download vary on Cookie", func(t *testing.T) {
		if rec := hb.do("1", http.MethodPost, "/api/share/mediaitem",
			`{"slug":"s-cache","mediaItemType":"book","mediaItemId":"b1","expiresAt":0,"isDownloadable":true}`, ""); rec.Code != http.StatusCreated {
			t.Fatalf("create share = %d %s", rec.Code, rec.Body)
		}
		page := hb.do("", http.MethodGet, "/public/share/s-cache", "", "")
		if page.Code != http.StatusOK {
			t.Fatalf("open share = %d %s", page.Code, page.Body)
		}
		cookie := page.Result().Cookies()[0].Value
		for _, path := range []string{"/public/share/s-cache/track/1", "/public/share/s-cache/download"} {
			rec := hb.do("", http.MethodGet, path, "", cookie)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
			}
			assertABSPrivateNoStore(t, rec.Header(), "Cookie")
		}
	})
}

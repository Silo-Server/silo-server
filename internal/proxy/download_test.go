package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

func newDownloadProxyServer(t *testing.T, secret string) *Server {
	t.Helper()
	return newSecretProxy(testRuntime(), nil, secret)
}

func TestProxyDownloadServesAuthorizedRange(t *testing.T) {
	const secret = "download-proxy-secret"
	dir := t.TempDir()
	path := filepath.Join(dir, "prepared movie.mp4")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	token := signToken(t, streamtoken.Claims{
		SessionID:        "download-1",
		MediaPath:        path,
		PlayMethod:       streamtoken.PlayMethodDownload,
		UserID:           7,
		ProfileID:        "profile-1",
		MediaFileID:      42,
		DownloadFilename: "Heat (1995).mp4",
	}, secret, time.Minute)

	req := httptest.NewRequest(http.MethodGet, "/downloads/file/"+token, nil)
	req.Header.Set("Range", "bytes=2-5")
	rr := httptest.NewRecorder()
	newDownloadProxyServer(t, secret).Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != "2345" {
		t.Fatalf("body = %q, want %q", rr.Body.String(), "2345")
	}
	// The API names the download; the file's own name stays on the server.
	if got := rr.Header().Get("Content-Disposition"); !strings.Contains(got, "Heat") || strings.Contains(got, "prepared movie") {
		t.Fatalf("Content-Disposition = %q", got)
	}
}

func TestProxyDownloadRelaysNodeLocalArtifactRange(t *testing.T) {
	const secret = "download-proxy-secret"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/downloads/artifacts/artifact-1" {
			t.Errorf("origin path = %q", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if !nodeauthtest.Signed(r, secret) {
			t.Errorf("origin request is not signed: Authorization = %q", r.Header.Get("Authorization"))
			http.Error(w, "unexpected authorization", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Range"); got != "bytes=2-5" {
			t.Errorf("origin Range = %q", got)
			http.Error(w, "unexpected range", http.StatusBadRequest)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Disposition", `attachment; filename="artifact-1.mp4"`)
		w.Header().Set("Content-Length", "4")
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "2345")
	}))
	defer origin.Close()
	token := signToken(t, streamtoken.Claims{
		SessionID:          "download-remote-1",
		PlayMethod:         streamtoken.PlayMethodDownload,
		TranscodeNode:      origin.URL,
		DownloadArtifactID: "artifact-1",
		DownloadFilename:   "Movie Final.mp4",
		UserID:             7,
	}, secret, time.Minute)

	req := httptest.NewRequest(http.MethodGet, "/downloads/file/"+token, nil)
	req.Header.Set("Range", "bytes=2-5")
	rr := httptest.NewRecorder()
	newDownloadProxyServer(t, secret).Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" {
		t.Fatalf("status = %d body = %q", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Range"); got != "bytes 2-5/10" {
		t.Fatalf("Content-Range = %q", got)
	}
	if got := rr.Header().Get("Content-Disposition"); !strings.Contains(got, "Movie Final.mp4") || strings.Contains(got, "artifact-1.mp4") {
		t.Fatalf("Content-Disposition = %q", got)
	}
}

func TestProxyDownloadRejectsExpiredToken(t *testing.T) {
	const secret = "download-proxy-secret"
	token := signToken(t, streamtoken.Claims{
		SessionID:  "download-expired",
		MediaPath:  "/media/movie.mkv",
		PlayMethod: streamtoken.PlayMethodDownload,
	}, secret, -time.Minute)

	req := httptest.NewRequest(http.MethodHead, "/downloads/file/"+token, nil)
	rr := httptest.NewRecorder()
	newDownloadProxyServer(t, secret).Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
}

// Download and probe tokens name the proxy the API issued them for. Another
// proxy refuses them, so a token leaked from one proxy's traffic cannot draw
// bytes or probe capacity from a sibling. Tokens from an API that predates the
// binding carry none and keep working until they expire.
func TestProxyBoundTokensServeOnlyOnTheirProxy(t *testing.T) {
	const (
		secret  = "download-proxy-secret"
		proxyA  = 11
		proxyB  = 12
		unbound = 0
	)
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mp4")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	download := func(bound int) string {
		return "/downloads/file/" + signToken(t, streamtoken.Claims{
			SessionID: "download-1", MediaPath: path, PlayMethod: streamtoken.PlayMethodDownload, UserID: 7, ProxyNodeID: bound,
		}, secret, time.Minute)
	}
	// The API's preflight is a HEAD with the token it is about to redirect
	// to, so HEAD must refuse exactly what GET refuses.
	routes := map[string]struct {
		method string
		target func(bound int) string
	}{
		"download":      {http.MethodGet, download},
		"download HEAD": {http.MethodHead, download},
		"probe": {http.MethodGet, func(bound int) string {
			return "/stream/bandwidth-probe/" + signToken(t, streamtoken.Claims{
				PlayMethod: streamtoken.PlayMethodBandwidthProbe, UserID: 7, ProxyNodeID: bound,
			}, secret, time.Minute) + "?size=16"
		}},
	}
	for _, tc := range []struct {
		name       string
		bound      int
		self       int
		selfKnown  bool
		wantStatus int
	}{
		{"bound to this proxy", proxyA, proxyA, true, http.StatusOK},
		{"bound to another proxy", proxyA, proxyB, true, http.StatusForbidden},
		{"bound, proxy cannot name itself", proxyA, 0, false, http.StatusServiceUnavailable},
		{"legacy token without a binding", unbound, proxyB, true, http.StatusOK},
	} {
		for name, route := range routes {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				srv := newDownloadProxyServer(t, secret)
				srv.nodeRowID = func() (int, bool) { return tc.self, tc.selfKnown }
				rr := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rr, httptest.NewRequest(route.method, route.target(tc.bound), nil))
				if rr.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body: %s)", rr.Code, tc.wantStatus, rr.Body.String())
				}
			})
		}
	}
}

type fakeSlots struct{ err error }

func (s fakeSlots) Take(context.Context) (downloads.TransferHold, error) {
	return downloads.TransferHold{ID: "transfer", Until: time.Now().Add(time.Minute)}, s.err
}
func (fakeSlots) Renew(context.Context, string) (downloads.TransferHold, error) {
	return downloads.TransferHold{}, downloads.ErrTransferSlotLost
}
func (fakeSlots) Release(context.Context, string, downloads.TransferEnd) error { return nil }

// A download under the account's limits leaves this proxy only with a slot.
func TestProxyHeldDownloadNeedsASlot(t *testing.T) {
	const secret = "download-proxy-secret"
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	token := signToken(t, streamtoken.Claims{SessionID: "download-1", MediaPath: path, PlayMethod: streamtoken.PlayMethodHeldDownload, UserID: 7, MediaFileID: 42}, secret, time.Minute)
	slots := func(err error) func(string) downloads.TransferSlots {
		return func(string) downloads.TransferSlots { return fakeSlots{err} }
	}
	for name, tc := range map[string]struct {
		method     string
		slots      func(string) downloads.TransferSlots
		status     int
		body       bool
		retryAfter bool
	}{
		"held":                    {http.MethodGet, slots(nil), http.StatusOK, true, false},
		"limit reached":           {http.MethodGet, slots(downloads.ErrConcurrentLimitReached), http.StatusTooManyRequests, false, true},
		"core unreachable":        {http.MethodGet, slots(io.ErrUnexpectedEOF), http.StatusServiceUnavailable, false, true},
		"no core":                 {http.MethodGet, nil, http.StatusServiceUnavailable, false, false},
		"preflight takes no slot": {http.MethodHead, slots(downloads.ErrConcurrentLimitReached), http.StatusOK, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newDownloadProxyServer(t, secret)
			srv.SetDownloadSlots(tc.slots)
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, httptest.NewRequest(tc.method, "/downloads/file/"+token, nil))
			if rr.Code != tc.status || strings.Contains(rr.Body.String(), "0123456789") != tc.body || (rr.Header().Get("Retry-After") != "") != tc.retryAfter {
				t.Fatalf("status = %d, Retry-After = %q, body = %q", rr.Code, rr.Header().Get("Retry-After"), rr.Body)
			}
		})
	}
}

type releasedSlots struct {
	fakeSlots
	released chan struct{}
}

func (s releasedSlots) Release(context.Context, string, downloads.TransferEnd) error {
	close(s.released)
	return nil
}

// A client that stops reading but stays connected may not keep its account's
// slot.
func TestProxyHeldDownloadEndsWhenTheClientStalls(t *testing.T) {
	t.Setenv("SILO_STREAM_WRITE_STALL_TIMEOUT", "1")
	const secret = "download-proxy-secret"
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Far more than the socket buffers take.
	if err := os.Truncate(path, 256<<20); err != nil {
		t.Fatal(err)
	}
	token := signToken(t, streamtoken.Claims{SessionID: "download-1", MediaPath: path, PlayMethod: streamtoken.PlayMethodHeldDownload, UserID: 7, MediaFileID: 42}, secret, time.Minute)
	slots := releasedSlots{released: make(chan struct{})}
	srv := newDownloadProxyServer(t, secret)
	srv.SetDownloadSlots(func(string) downloads.TransferSlots { return slots })
	listener := httptest.NewServer(srv.Handler())
	defer listener.Close()

	conn, err := net.Dial("tcp", listener.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET /downloads/file/"+token+" HTTP/1.1\r\nHost: proxy\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slots.released:
	case <-time.After(15 * time.Second):
		t.Error("a stalled client still holds its slot")
		_ = conn.Close()
	}
}

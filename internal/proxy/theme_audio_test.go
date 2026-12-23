package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

func writeThemeAudio(t *testing.T) (string, int64, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "theme.mp3")
	if err := os.WriteFile(path, []byte(socketProxyMedia), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, info.Size(), info.ModTime().Truncate(time.Microsecond).UnixNano()
}

func themeDirectClaims(path string, size, modified int64) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "theme-direct", MediaPath: path, PlayMethod: streamtoken.PlayMethodThemeDirect, AudioOnly: true,
		UserID: 7, ProfileID: "profile-1", ThemeID: 9, ThemeSize: size, ThemeModifiedUnixNano: modified,
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 11,
	}
}

func TestThemeAudioRouteServesOnlyThemeTokens(t *testing.T) {
	const secret = "proxy-theme-secret"
	path, size, modified := writeThemeAudio(t)
	srv := newSocketProxyServer(t, secret, nil)
	srv.nodeRowID = func() (int, bool) { return 11, true }
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	sign := func(claims streamtoken.Claims) string { return signToken(t, claims, secret, time.Minute) }
	direct := themeDirectClaims(path, size, modified)
	directToken := sign(direct)

	response := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+"/stream/theme/"+directToken, map[string]string{"Range": "bytes=2-5"})
	if response.status != http.StatusPartialContent || response.body != socketProxyMedia[2:6] {
		t.Fatalf("ranged theme = %d %q", response.status, response.body)
	}
	if head := socketProxyRequest(t, server.Client(), http.MethodHead, server.URL+"/stream/theme/"+directToken, nil); head.status != http.StatusOK {
		t.Fatalf("theme HEAD = %d", head.status)
	}

	// A theme token is not authority on any video route.
	for _, route := range []string{"/stream/direct/", "/stream/remux/", "/stream/remux/audio-v2/"} {
		if got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+route+directToken, nil); got.status != http.StatusServiceUnavailable {
			t.Fatalf("theme token on %s = %d", route, got.status)
		}
	}
	// A video token is not authority on the theme route.
	video := direct
	video.PlayMethod = string(playback.PlayDirect)
	if got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+"/stream/theme/"+sign(video), nil); got.status != http.StatusServiceUnavailable {
		t.Fatalf("video token on theme route = %d", got.status)
	}
	// A theme token whose tuple does not match its method is refused.
	mismatched := direct
	mismatched.RoutingWorkload = string(noderouting.WorkloadRemux)
	mismatched.RoutingExecution = string(noderouting.ExecutionProxy)
	if got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+"/stream/theme/"+sign(mismatched), nil); got.status != http.StatusServiceUnavailable {
		t.Fatalf("mismatched theme tuple = %d", got.status)
	}
	// A replaced file is refused until a scan and a new token describe it.
	stale := direct
	stale.ThemeSize++
	if got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+"/stream/theme/"+sign(stale), nil); got.status != http.StatusNotFound {
		t.Fatalf("replaced theme = %d", got.status)
	}

	sibling := newSocketProxyServer(t, secret, nil)
	sibling.nodeRowID = func() (int, bool) { return 12, true }
	siblingServer := httptest.NewServer(sibling.Handler())
	t.Cleanup(siblingServer.Close)
	if got := socketProxyRequest(t, siblingServer.Client(), http.MethodGet, siblingServer.URL+"/stream/theme/"+directToken, nil); got.status != http.StatusServiceUnavailable {
		t.Fatalf("theme token on a sibling proxy = %d", got.status)
	}
}

package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const grantTestSecret = "media-grant-proxy-secret"

// grantViewerToken is the access token the fixture's authorizer accepts.
const grantViewerToken = "viewer-access-token"

// cardGrants authorizes grantViewerToken for the playback sessions it holds a
// recipe for, as user 7 on login-1. Everything about the token and the
// session is the core's decision (proxyauth.Decide, tested there); these
// tests are about what the proxy does with a grant.
type cardGrants map[string]playback.RecipeCard

func (g cardGrants) AuthorizeGrant(_ context.Context, sessionID, accessToken string) (*AuthorizedGrant, *GrantRefusal) {
	if accessToken != grantViewerToken {
		return nil, &GrantRefusal{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "Invalid or expired token"}
	}
	card, ok := g[sessionID]
	if !ok {
		return nil, &GrantRefusal{Status: http.StatusNotFound, Code: "playback_session_not_found", Message: "Playback session not found"}
	}
	return &AuthorizedGrant{Card: card, UserID: 7, LoginSessionID: "login-1", RelayProof: "relay-proof:" + sessionID}, nil
}

func newGrantProxyServer(t *testing.T, cards map[string]playback.RecipeCard) *Server {
	t.Helper()
	srv := newSecretProxy(testRuntime(), nodesessions.NewReportingTracker("http://proxy-1", "proxy-1", "proxy"), grantTestSecret)
	srv.SetGrantAuthorizer(cardGrants(cards))
	return srv
}

func grantRequest(t *testing.T, srv *Server, method, path, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

func writeGrantMedia(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An API key is a machine credential, not a viewer: it is refused here rather
// than validated, so scope enforcement stays on the API.
func TestProxyGrantRoutesRefuseAPIKeys(t *testing.T) {
	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{})
	srv.SetGrantAuthorizer(&memoryGrants{grant: directGrant("/media/movie.mkv", 0)})
	rr := grantRequest(t, srv, http.MethodGet, "/stream/v3/session-1", "sa_"+grantViewerToken)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (body %s)", rr.Code, rr.Body.String())
	}
}

func TestProxyGrantRoutesEnforceCommittedProxyEgress(t *testing.T) {
	path := writeGrantMedia(t, "proxy-authorized")
	base := playback.RecipeCard{
		SessionID: "base", UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
		PlayMethod: playback.PlayDirect, InputPath: path,
	}
	api := base
	api.SessionID = "api"
	api.RoutingWorkload = string(noderouting.WorkloadDirectPlay)
	api.RoutingExecution = string(noderouting.ExecutionNone)
	api.RoutingEgress = string(noderouting.EgressAPI)
	partial := base
	partial.SessionID = "partial"
	partial.RoutingWorkload = string(noderouting.WorkloadDirectPlay)
	proxy := base
	proxy.SessionID = "proxy"
	proxy.RoutingWorkload = string(noderouting.WorkloadDirectPlay)
	proxy.RoutingExecution = string(noderouting.ExecutionNone)
	proxy.RoutingEgress = string(noderouting.EgressProxy)
	proxy.RoutingEgressNodeID = 11
	legacy := base
	legacy.SessionID = "legacy"
	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{
		api.SessionID: api, partial.SessionID: partial, proxy.SessionID: proxy, legacy.SessionID: legacy,
	})
	srv.nodeRowID = func() (int, bool) { return 11, true }
	const bearer = grantViewerToken

	for _, test := range []struct {
		sessionID  string
		wantStatus int
		wantError  string
		wantBody   string
	}{
		{sessionID: "api", wantStatus: http.StatusServiceUnavailable, wantError: "routing_policy_unsatisfied"},
		{sessionID: "partial", wantStatus: http.StatusConflict, wantError: "playback_route_unbound"},
		{sessionID: "proxy", wantStatus: http.StatusOK, wantBody: "proxy-authorized"},
		{sessionID: "legacy", wantStatus: http.StatusOK, wantBody: "proxy-authorized"},
	} {
		t.Run(test.sessionID, func(t *testing.T) {
			recorder := grantRequest(t, srv, http.MethodGet, "/stream/v3/"+test.sessionID, bearer)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, test.wantStatus, recorder.Body.String())
			}
			if test.wantBody != "" {
				if recorder.Body.String() != test.wantBody {
					t.Fatalf("body = %q, want %q", recorder.Body.String(), test.wantBody)
				}
				return
			}
			var body grantErrorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Error != test.wantError {
				t.Fatalf("error = %q, want %q", body.Error, test.wantError)
			}
		})
	}

	sibling := newGrantProxyServer(t, map[string]playback.RecipeCard{proxy.SessionID: proxy})
	sibling.nodeRowID = func() (int, bool) { return 12, true }
	recorder := grantRequest(t, sibling, http.MethodGet, "/stream/v3/"+proxy.SessionID, bearer)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("sibling proxy status = %d, want 503; body = %s", recorder.Code, recorder.Body.String())
	}

	recorder = grantRequest(t, srv, http.MethodGet, "/stream/v3/"+proxy.SessionID+"/master.m3u8", bearer)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("identity grant on transcode route = %d, want 503; body = %s", recorder.Code, recorder.Body.String())
	}
}

// The web player runs on the web app's origin, and ends a transcode only at a
// segment it can read the node's mark on.
func TestProxyLetsAPageReadTheStreamEnd(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(playback.StreamEndHeader, "1")
		_, _ = w.Write([]byte("empty"))
	}))
	defer node.Close()
	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{
		"session-hls": {
			SessionID: "session-hls", UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
			PlayMethod: playback.PlayTranscode, TranscodeNodeURL: node.URL,
			TranscodeTransportID: "session-hls-plan-a", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264",
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/stream/v3/session-hls/segment/seg_00072.ts", nil)
	req.Header.Set("Authorization", "Bearer "+grantViewerToken)
	req.Header.Set("Origin", "https://silo.example")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Header().Get(playback.StreamEndHeader) != "1" ||
		!strings.Contains(rr.Header().Get("Access-Control-Expose-Headers"), playback.StreamEndHeader) {
		t.Fatalf("status = %d, headers = %v, want the node's %s, exposed", rr.Code, rr.Header(), playback.StreamEndHeader)
	}
}

// A replan can move the session to a new transport under the same session id.
// Requests from the superseded playlist name the old transport, and must be
// refused here rather than relayed to the transport the grant now names.
func TestProxyGrantTranscodeRefusesASupersededTransport(t *testing.T) {
	relayed := false
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayed = true
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer node.Close()
	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{
		"session-hls": {
			SessionID: "session-hls", UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
			PlayMethod: playback.PlayTranscode, TranscodeNodeURL: node.URL,
			TranscodeTransportID: "session-hls-plan-b", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264",
		},
	})
	for _, path := range []string{
		"/stream/v3/session-hls/master.m3u8?" + playback.TransportQueryParam + "=plan-a",
		"/stream/v3/session-hls/segment/seg_00072.m4s?" + playback.TransportQueryParam + "=plan-a",
	} {
		rr := grantRequest(t, srv, http.MethodGet, path, grantViewerToken)
		if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "playback_transport_superseded") {
			t.Fatalf("%s: status = %d, body = %s, want 404 playback_transport_superseded", path, rr.Code, rr.Body.String())
		}
		if relayed {
			t.Fatalf("%s: a superseded transport's request reached the node", path)
		}
	}
	current := grantRequest(t, srv, http.MethodGet, "/stream/v3/session-hls/master.m3u8?"+playback.TransportQueryParam+"=plan-b", grantViewerToken)
	if current.Code != http.StatusOK || !relayed {
		t.Fatalf("current transport: status = %d, relayed = %v, body = %s", current.Code, relayed, current.Body.String())
	}

	// A replan away from HLS replaces the grant with one that names no
	// transport; the last HLS playlist's requests are superseded all the same.
	direct := newGrantProxyServer(t, map[string]playback.RecipeCard{
		"session-hls": {SessionID: "session-hls", UserID: 7, ProfileID: "profile-1", MediaFileID: 42, PlayMethod: playback.PlayDirect, InputPath: "/media/movie.mkv"},
	})
	rr := grantRequest(t, direct, http.MethodGet, "/stream/v3/session-hls/segment/seg_00072.m4s?"+playback.TransportQueryParam+"=plan-b", grantViewerToken)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "playback_transport_superseded") {
		t.Fatalf("after a move to direct play: status = %d, body = %s, want 404 playback_transport_superseded", rr.Code, rr.Body.String())
	}
}

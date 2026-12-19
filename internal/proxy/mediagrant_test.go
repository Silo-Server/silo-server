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

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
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

// A transcode grant is relayed to the node exactly like the token route,
// under the grant's relay proof and with the node-facing token the relay
// authority names, which is never handed to the client.
func TestProxyGrantTranscodeRelaysToTheNodeWithTheAuthoritysToken(t *testing.T) {
	var forwarded, relayPath string
	var signed bool
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("X-Silo-Stream-Token")
		signed = nodeauthtest.Signed(r, grantTestSecret)
		relayPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\nsegment/seg_00001.m4s\n"))
	}))
	defer node.Close()

	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{
		"session-hls": {
			SessionID:            "session-hls",
			UserID:               7,
			ProfileID:            "profile-1",
			MediaFileID:          42,
			PlayMethod:           playback.PlayTranscode,
			TranscodeNodeURL:     node.URL,
			TranscodeTransportID: "session-hls-plan-a",
			InputPath:            "/media/movie.mkv",
			TargetCodecVideo:     "h264",
		},
	})

	rr := grantRequest(t, srv, http.MethodGet, "/stream/v3/session-hls/master.m3u8", grantViewerToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if relayPath != "/transcode/session-hls-plan-a/master.m3u8" {
		t.Fatalf("relay path = %q, want the plan-scoped transport manifest", relayPath)
	}
	if !signed {
		t.Fatal("node request was not signed with the relay's credential")
	}
	if forwarded != "relay-proof:session-hls" {
		t.Fatalf("the node was handed %q, want the token the relay authority named for the grant", forwarded)
	}
	// The manifest's segment URIs stay relative, so they resolve back into this
	// same credential-free family rather than a token route.
	if body := rr.Body.String(); body != "#EXTM3U\nsegment/seg_00001.m4s\n" {
		t.Fatalf("manifest body = %q, want the node's relative segment URIs", body)
	}

	segment := grantRequest(t, srv, http.MethodGet, "/stream/v3/session-hls/segment/seg_00001.m4s", grantViewerToken)
	if segment.Code != http.StatusOK {
		t.Fatalf("segment status = %d, body = %s", segment.Code, segment.Body.String())
	}
	if relayPath != "/transcode/session-hls-plan-a/segment/seg_00001.m4s" {
		t.Fatalf("segment relay path = %q", relayPath)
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

// A transcode session has no progressive body to serve, and answering one from
// the identity route would hand the client a stream the plan never described.
func TestProxyGrantIdentityRefusesATranscodeGrant(t *testing.T) {
	srv := newGrantProxyServer(t, map[string]playback.RecipeCard{
		"session-hls": {SessionID: "session-hls", UserID: 7, PlayMethod: playback.PlayTranscode, TranscodeNodeURL: "http://node-1"},
	})
	rr := grantRequest(t, srv, http.MethodGet, "/stream/v3/session-hls", grantViewerToken)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body %s)", rr.Code, rr.Body.String())
	}
}

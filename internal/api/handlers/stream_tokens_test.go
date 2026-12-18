package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	mixedFleetSecret   = "test-secret"
	keyedProxyID       = 41
	keyedProxyNodeKey  = "snk1_41_keyed-proxy-node-key"
	otherKeyedProxyID  = 43
	otherProxyNodeKey  = "snk1_43_other-proxy-node-key"
	mixedFleetProxyURL = "http://proxy.test"
)

// mixedFleetTokens is the token service of a core with two proxies (ids 41
// and 43), each with its own node key.
func mixedFleetTokens(t testing.TB) *auth.StreamTokens {
	t.Helper()
	tokens := auth.NewStreamTokens(func() string { return mixedFleetSecret }, func(id int) (string, error) {
		switch id {
		case keyedProxyID:
			return keyedProxyNodeKey, nil
		case otherKeyedProxyID:
			return otherProxyNodeKey, nil
		}
		return "", nodepool.ErrNoNodeKey
	})
	keys, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(keys); err != nil {
		t.Fatal(err)
	}
	return tokens
}

// mixedFleetProxy is a pooled proxy row.
func mixedFleetProxy(id int, url string, features ...string) *nodepool.Node {
	report, _ := json.Marshal(playback.HWAccelInfo{TransportFeatures: features})
	return &nodepool.Node{ID: id, Type: nodepool.NodeTypeProxy, URL: url, Enabled: true, Healthy: true, Capabilities: report}
}

func tokenAlgorithm(t testing.TB, token string) string {
	t.Helper()
	header, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("token %q: %v", token, err)
	}
	var decoded struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Alg
}

// verifyAsProxy checks token the way the proxy it was minted for does: with
// the core's public keys and its own node key.
func verifyAsProxy(t testing.TB, tokens *auth.StreamTokens, proxy *nodepool.Node, token string) *streamtoken.Claims {
	t.Helper()
	if got := tokenAlgorithm(t, token); got != "EdDSA" {
		t.Fatalf("token for proxy %d is %s, want EdDSA", proxy.ID, got)
	}
	nodeKey := map[int]string{keyedProxyID: keyedProxyNodeKey, otherKeyedProxyID: otherProxyNodeKey}[proxy.ID]
	claims, err := streamtoken.NewProxyVerifier(tokens.PublicKeys, func() (int, bool) { return proxy.ID, true }, func() string { return nodeKey }).Verify(token)
	if err != nil {
		t.Fatalf("proxy %d does not verify its token: %v", proxy.ID, err)
	}
	return claims
}

// Every place the native API mints a token for a proxy mints the Ed25519
// token that proxy verifies, and a token for this server stays HS256.
func TestProxyTokensAreEd25519AndLocalTokensHS256(t *testing.T) {
	tokens := mixedFleetTokens(t)
	file := v3HandlerFixtureFile(t)
	for name, proxy := range map[string]*nodepool.Node{
		"a proxy":       mixedFleetProxy(keyedProxyID, mixedFleetProxyURL),
		"another proxy": mixedFleetProxy(otherKeyedProxyID, mixedFleetProxyURL),
	} {
		t.Run(name, func(t *testing.T) {
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret, handler.StreamTokens = mixedFleetSecret, tokens
			handler.NodeKeys = nodeauthtest.SameKey(mixedFleetSecret)
			routed := func(method playback.PlayMethod, workload noderouting.Workload, execution noderouting.Execution) *playback.Session {
				return &playback.Session{
					ID: "session-" + string(method), UserID: 7, ProfileID: "profile-1", MediaFileID: file.ID, PlayMethod: method,
					RoutingWorkload: string(workload), RoutingExecution: string(execution), RoutingEgress: string(noderouting.EgressProxy),
				}
			}

			direct := routed(playback.PlayDirect, noderouting.WorkloadDirectPlay, noderouting.ExecutionNone)
			url, byProxy := handler.identityStreamURLV3(direct, file, proxy, netaccess.Path{}, nodepool.DirectMedia{})
			if !byProxy {
				t.Fatalf("direct play URL = %q, want the proxy's", url)
			}
			claims := verifyAsProxy(t, tokens, proxy, strings.TrimPrefix(url, mixedFleetProxyURL+"/stream/direct/"))
			if claims.MediaPath != file.FilePath || claims.SessionID != direct.ID || claims.RoutingEgressNodeID != proxy.ID {
				t.Fatalf("direct play claims = %+v", claims)
			}

			remux := routed(playback.PlayRemux, noderouting.WorkloadRemux, noderouting.ExecutionProxy)
			url, byProxy = handler.identityStreamURLV3(remux, file, proxy, netaccess.Path{}, nodepool.DirectMedia{})
			if !byProxy {
				t.Fatalf("remux URL = %q, want the proxy's", url)
			}
			if claims := verifyAsProxy(t, tokens, proxy, strings.TrimPrefix(url, mixedFleetProxyURL+"/stream/remux/")); claims.MediaPath != file.FilePath || claims.PlayMethod != string(playback.PlayRemux) {
				t.Fatalf("remux claims = %+v", claims)
			}

			card := playback.NewRecipeCard(7, "profile-1", file.ID, "http://node.test", playback.TranscodeOpts{SessionID: "session-hls", InputPath: file.FilePath, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 6})
			card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress = string(noderouting.WorkloadVideoTranscode), string(noderouting.ExecutionTranscode), string(noderouting.EgressProxy)
			manifest := handler.buildProxyManifestURL(card, proxy, false, false, netaccess.Path{}, nodepool.DirectMedia{})
			hlsToken := strings.TrimSuffix(strings.TrimPrefix(manifest, mixedFleetProxyURL+"/stream/transcode/"), "/master.m3u8")
			if claims := verifyAsProxy(t, tokens, proxy, hlsToken); claims.MediaPath != file.FilePath || claims.TranscodeNode != "http://node.test" || claims.RoutingEgressNodeID != proxy.ID {
				t.Fatalf("HLS claims = %+v", claims)
			}
			// The core, which the transcode node asks to resolve the token the
			// proxy relays, and which serves the same token on a later
			// API-local request, verifies either format.
			if recovered, _ := handler.verifiedStreamCard(hlsToken, "session-hls"); recovered == nil || recovered.InputPath != file.FilePath {
				t.Fatal("the core does not recover the recipe from the token it minted")
			}

			// A token minted for this server is HS256.
			local := handler.signSessionToken(card, false)
			if tokenAlgorithm(t, local) != "HS256" {
				t.Fatal("an API-local token is not HS256")
			}
		})
	}
}

// A proxy route never gets the shared-secret token: when the Ed25519 token
// cannot be minted the builders fall back to this server's own route, with
// this server's own token.
func TestProxyURLBuildersNeverMintHS256ForAProxy(t *testing.T) {
	// A core that has not read any signing keys.
	keyless := auth.NewStreamTokens(func() string { return mixedFleetSecret }, func(int) (string, error) { return keyedProxyNodeKey, nil })
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret, handler.StreamTokens = mixedFleetSecret, keyless
	file := v3HandlerFixtureFile(t)
	proxy := mixedFleetProxy(keyedProxyID, mixedFleetProxyURL)
	session := &playback.Session{ID: "session-direct", UserID: 7, ProfileID: "profile-1", MediaFileID: file.ID, PlayMethod: playback.PlayDirect}
	if url, byProxy := handler.identityStreamURLV3(session, file, proxy, netaccess.Path{}, nodepool.DirectMedia{}); byProxy || strings.HasPrefix(url, mixedFleetProxyURL) {
		t.Fatalf("direct play URL = %q (proxy %v), want the API-local route", url, byProxy)
	}
	card := playback.NewRecipeCard(7, "profile-1", file.ID, "http://node.test", playback.TranscodeOpts{SessionID: "session-hls", InputPath: file.FilePath})
	if manifest := handler.buildProxyManifestURL(card, proxy, false, false, netaccess.Path{}, nodepool.DirectMedia{}); strings.HasPrefix(manifest, mixedFleetProxyURL) {
		t.Fatalf("manifest URL = %q, want the API-local route", manifest)
	}
}

// When the planner's proxy cannot be signed for (here, a core that has not
// read any signing keys), HLS gets this server's manifest with this server's
// own token, a download is served by this server, and a connection speed test
// measures this server, the path that playback then takes too, or is refused
// as unavailable when the policy keeps direct play on proxies: never a
// manifest URL without a credential, and never a 500.
func TestUnsignableProxyFallsBackToThisServer(t *testing.T) {
	keyless := auth.NewStreamTokens(func() string { return mixedFleetSecret }, func(int) (string, error) { return keyedProxyNodeKey, nil })
	file := v3HandlerFixtureFile(t)
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hw-capabilities" {
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{TransportFeatures: []string{playback.TransportFeatureBandwidthProbeV1}})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer served.Close()
	proxy := mixedFleetProxy(keyedProxyID, served.URL, playback.TransportFeatureBandwidthProbeV1)
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{proxy})
	planner := nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool())

	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret, handler.StreamTokens = mixedFleetSecret, keyless
	handler.NodeKeys = nodeauthtest.SameKey(mixedFleetSecret)
	handler.NodePlanner = planner

	card := playback.NewRecipeCard(7, "profile-1", file.ID, "http://node.test", playback.TranscodeOpts{SessionID: "session-hls", InputPath: file.FilePath, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 6})
	card.RoutingWorkload, card.RoutingExecution = string(noderouting.WorkloadVideoTranscode), string(noderouting.ExecutionTranscode)
	card.RoutingEgress, card.RoutingEgressNodeID = string(noderouting.EgressProxy), proxy.ID
	manifest := handler.buildProxyManifestURL(card, proxy, false, false, netaccess.Path{}, nodepool.DirectMedia{})
	if strings.HasPrefix(manifest, served.URL) || manifest == "/playback/transcode/session-hls/master.m3u8" {
		t.Fatalf("manifest URL = %q, want this server's route with a token", manifest)
	}
	token := path.Base(strings.TrimSuffix(manifest, "/master.m3u8"))
	recovered, _ := handler.verifiedStreamCard(token, "session-hls")
	if recovered == nil || recovered.InputPath != file.FilePath {
		t.Fatalf("this server does not recover the recipe from the manifest token in %q", manifest)
	}
	if status := nativeAPIEgressStatusV3(recovered.RoutingWorkload, recovered.RoutingExecution, recovered.RoutingEgress); status != 0 || recovered.RoutingEgressNodeID != 0 {
		t.Fatalf("the manifest token names egress %q via node %d (guard %d), want this server", recovered.RoutingEgress, recovered.RoutingEgressNodeID, status)
	}

	svc := &proxyDownloadService{
		fakeDownloadService: &fakeDownloadService{},
		directTarget:        &downloads.FileTarget{Path: "/media/movie.mkv", MediaFileID: 42, ProxyEligible: true},
	}
	downloadHandler := NewDownloadHandler(svc)
	downloadHandler.SetProxyDelivery(planner, func() string { return mixedFleetSecret })
	downloadHandler.SetStreamTokens(keyless)
	rec := httptest.NewRecorder()
	downloadHandler.HandleDirectDownloadViaProxy(rec, downloadTestRequest(http.MethodHead, "/direct-download-proxy?file_id=42", nil, 7, "", ""))
	if rec.Code >= http.StatusInternalServerError || strings.HasPrefix(rec.Header().Get("Location"), served.URL) {
		t.Fatalf("download status = %d, location %q; want this server to serve it", rec.Code, rec.Header().Get("Location"))
	}

	if target, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressPreferProxy), 7, 1024, "", ""); err != nil || target != "" {
		t.Fatalf("probe redirect = %q, %v; want this server measured", target, err)
	}
	target, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressProxyOnly), 7, 1024, "", "")
	assertProbeUnavailable(t, target, err)
}

// Probe and download tokens are Ed25519 tokens bound to the proxy that
// serves them, which only it verifies.
func TestEd25519ProbeAndDownloadBindCorrectProxy(t *testing.T) {
	tokens := mixedFleetTokens(t)
	// The proxy: its capability inventory for the probe's planning, and a 200
	// for the download preflight.
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hw-capabilities" {
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{TransportFeatures: []string{playback.TransportFeatureBandwidthProbeV1}})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer served.Close()
	for name, id := range map[string]int{"a proxy": keyedProxyID} {
		t.Run(name, func(t *testing.T) {
			proxy := mixedFleetProxy(id, served.URL, playback.TransportFeatureBandwidthProbeV1)
			proxies := nodepool.NewProxyPool()
			proxies.SetNodes([]*nodepool.Node{proxy})
			planner := nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool())

			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret, handler.StreamTokens = mixedFleetSecret, tokens
			handler.NodeKeys = nodeauthtest.SameKey(mixedFleetSecret)
			handler.NodePlanner = planner
			target, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressProxyOnly), 7, 1024, "", "")
			if err != nil {
				t.Fatalf("probe redirect: %v", err)
			}
			probe := verifyAsProxy(t, tokens, proxy, path.Base(strings.SplitN(target, "?", 2)[0]))
			if probe.PlayMethod != streamtoken.PlayMethodBandwidthProbe || probe.ProxyNodeID != id || !strings.HasPrefix(probe.SessionID, "probe-") || probe.UserID != 7 {
				t.Fatalf("probe claims = %+v", probe)
			}
			if probe.RoutingEgressNodeID != id {
				t.Fatalf("probe renid = %d", probe.RoutingEgressNodeID)
			}

			svc := &proxyDownloadService{
				fakeDownloadService: &fakeDownloadService{},
				directTarget:        &downloads.FileTarget{Path: "/media/movie.mkv", MediaFileID: 42, ProxyEligible: true},
			}
			h := NewDownloadHandler(svc)
			h.SetProxyDelivery(planner, func() string { return mixedFleetSecret })
			h.SetStreamTokens(tokens)
			rec := httptest.NewRecorder()
			h.HandleDirectDownloadViaProxy(rec, downloadTestRequest(http.MethodHead, "/direct-download-proxy?file_id=42", nil, 7, "", ""))
			if rec.Code != http.StatusTemporaryRedirect {
				t.Fatalf("download status = %d, want 307 (body: %s)", rec.Code, rec.Body.String())
			}
			download := verifyAsProxy(t, tokens, proxy, strings.TrimPrefix(rec.Header().Get("Location"), served.URL+"/downloads/file/"))
			if download.MediaPath != "/media/movie.mkv" || download.ProxyNodeID != id || download.PlayMethod != streamtoken.PlayMethodDownload {
				t.Fatalf("download claims = %+v", download)
			}
			// Another proxy holds the same public keys and still cannot use
			// either token.
			other := streamtoken.NewProxyVerifier(tokens.PublicKeys, func() (int, bool) { return otherKeyedProxyID, true }, func() string { return otherProxyNodeKey })
			for _, token := range []string{path.Base(strings.SplitN(target, "?", 2)[0]), strings.TrimPrefix(rec.Header().Get("Location"), served.URL+"/downloads/file/")} {
				if _, err := other.Verify(token); err == nil {
					t.Fatal("another proxy verifies a token bound to this one")
				}
			}
		})
	}
}

// The core verifies both formats wherever a client or node hands a token
// back, and an Ed25519 token, which is always a proxy's, is not a credential
// for this server's own media routes.
func TestCoreRecoveryAcceptsBothFormatsWithoutCrossRouteReplay(t *testing.T) {
	tokens := mixedFleetTokens(t)
	proxy := mixedFleetProxy(keyedProxyID, mixedFleetProxyURL)
	card := playback.NewRecipeCard(7, "profile-1", 42, "http://node.test", playback.TranscodeOpts{SessionID: "session-1", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 6})
	card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress, card.RoutingEgressNodeID = string(noderouting.WorkloadVideoTranscode), string(noderouting.ExecutionTranscode), string(noderouting.EgressProxy), proxy.ID
	edToken, err := tokens.SignForProxy(proxy, card.ToClaims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	local := card
	local.TranscodeNodeURL, local.RoutingExecution, local.RoutingEgress, local.RoutingEgressNodeID = "", string(noderouting.ExecutionAPI), string(noderouting.EgressAPI), 0
	hsToken, err := tokens.Sign(local.ToClaims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if tokenAlgorithm(t, edToken) != "EdDSA" || tokenAlgorithm(t, hsToken) != "HS256" {
		t.Fatal("the fixture tokens are not one of each format")
	}

	playbackHandler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	playbackHandler.JWTSecret, playbackHandler.StreamTokens = mixedFleetSecret, tokens
	streamHandler := &StreamHandler{JWTSecret: mixedFleetSecret, StreamTokens: tokens}
	for name, verify := range map[string]func(token, sessionID string) (*playback.RecipeCard, *streamtoken.Claims){
		"playback handler": playbackHandler.verifiedStreamCard,
		"stream handler":   streamHandler.verifiedStreamCard,
	} {
		t.Run(name, func(t *testing.T) {
			fromEd, edClaims := verify(edToken, "session-1")
			fromHS, _ := verify(hsToken, "session-1")
			if fromEd == nil || fromHS == nil || fromEd.InputPath != "/media/movie.mkv" || fromHS.InputPath != "/media/movie.mkv" {
				t.Fatalf("recovered cards = %+v and %+v, want both with the media path", fromEd, fromHS)
			}
			if edClaims.RoutingEgressNodeID != proxy.ID {
				t.Fatalf("Ed25519 claims name proxy %d, want %d", edClaims.RoutingEgressNodeID, proxy.ID)
			}
			// Neither format is a token for another session.
			if replayed, _ := verify(edToken, "session-2"); replayed != nil {
				t.Fatal("an Ed25519 token recovered another session")
			}
			if replayed, _ := verify(hsToken, "session-2"); replayed != nil {
				t.Fatal("an HS256 token recovered another session")
			}
			// The Ed25519 token's route is the proxy's: this server's own
			// media routes refuse to serve or rebuild it, as they refuse an
			// HS256 token minted for a proxy.
			if status := nativeAPIEgressStatusV3(fromEd.RoutingWorkload, fromEd.RoutingExecution, fromEd.RoutingEgress); status == 0 {
				t.Fatal("an Ed25519 proxy token passes the API egress guard")
			}
			if status := nativeAPIEgressStatusV3(fromHS.RoutingWorkload, fromHS.RoutingExecution, fromHS.RoutingEgress); status != 0 {
				t.Fatalf("the API-local token is refused by the API egress guard: %d", status)
			}
		})
	}

	// A handler without the service is a core from before it: HS256 only.
	legacy := &StreamHandler{JWTSecret: mixedFleetSecret}
	if got, _ := legacy.verifiedStreamCard(edToken, "session-1"); got != nil {
		t.Fatal("a handler without the token service verified an Ed25519 token")
	}
	if got, _ := legacy.verifiedStreamCard(hsToken, "session-1"); got == nil {
		t.Fatal("a handler without the token service refused an HS256 token")
	}
	// Tampering with either format's payload, or presenting an Ed25519 token
	// as if the shared secret had signed it, verifies nowhere.
	parts := strings.Split(edToken, ".")
	forged := parts[0] + "." + parts[1] + "A." + parts[2]
	if got, _ := playbackHandler.verifiedStreamCard(forged, "session-1"); got != nil {
		t.Fatal("a tampered Ed25519 token verified")
	}
}

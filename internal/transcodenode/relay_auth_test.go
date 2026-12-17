package transcodenode

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

const (
	// relayNodeID is the node testNodeKey names, which a permit for the test
	// node must be minted for.
	relayNodeID = 1
	// relayOtherNodeKey is the key of another node with the same id, as after
	// a key replacement.
	relayOtherNodeKey = "snk1_1_b3RoZXItbm9kZS1rZXktb3RoZXItbm9kZS1rZXktb3Q"

	relayTransport      = "relay-transport"
	relayRemuxTransport = "relay-remux"
	relayArtifact       = "relay-artifact"
	relaySegment        = "seg_00007.ts"
	relaySegmentNumber  = 7
	relayStreamToken    = "relay-forwarded-token"
)

// relayNode is a transcode node with something behind each relay route: a
// live HLS session with one segment, a progressive remux the core resolves,
// and a prepared download artifact.
type relayNode struct {
	server  *Server
	session *playback.TranscodeSession
	// generation is the generation the node sent with relaySegment, which an
	// acknowledgement answers.
	generation   string
	artifactPath string
}

func newRelayNode(t *testing.T) *relayNode {
	t.Helper()
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("`true` not found in PATH: %v", err)
	}
	server := newTestServer(t)
	server.nodeRowID = func() (int, bool) { return relayNodeID, true }

	outputDir := t.TempDir()
	session, err := playback.StartTranscode(context.Background(), playback.TranscodeOpts{
		SessionID: relayTransport, OutputDir: outputDir, FFmpegPath: truePath,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 60,
		SegmentRetentionSeconds: 600,
	})
	if err != nil {
		t.Fatalf("StartTranscode: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	<-session.Done()
	server.sessions[relayTransport] = session
	server.lastAccess[relayTransport] = time.Now()
	for name, body := range map[string]string{
		"stream.m3u8": "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\n" + relaySegment + "\n",
		relaySegment:  "segment-bytes",
	} {
		if err := os.WriteFile(filepath.Join(outputDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mediaPath, _ := writeNodeSource(t, "source")
	useFakeFFmpeg(t, server, "#!/bin/sh\nprintf node-remux-bytes\n")
	claims := progressiveRemuxClaims("relay-playback", mediaPath, relayRemuxTransport)
	claims.RoutingExecutionNodeID = relayNodeID
	coreOf(server).resolve(relayRemuxTransport, resolutionOf(playback.RecipeCardFromClaims(&claims)))

	node := &relayNode{server: server, session: session}
	node.artifactPath = writeArtifact(t, server, relayArtifact+".mp4", "artifact-bytes")

	// The generation comes from the segment response of a marked proxy hop,
	// read here as the core would, with the node's own key.
	segment := httptest.NewRequest(http.MethodGet, "/transcode/"+relayTransport+"/segment/"+relaySegment, nil)
	segment.Header.Set(transcodeproxy.RequestHeader, "1")
	nodeauthtest.Sign(t, segment, testNodeKey)
	answer := node.do(segment)
	node.generation = answer.Header().Get(transcodeproxy.GenerationHeader)
	if answer.Code != http.StatusOK || node.generation == "" {
		t.Fatalf("segment for the fixture = %d, generation %q", answer.Code, node.generation)
	}
	return node
}

func (n *relayNode) do(r *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	n.server.Handler().ServeHTTP(recorder, r)
	return recorder
}

// hosts reports whether the node still runs the HLS session and still holds
// the artifact.
func (n *relayNode) hosts() bool {
	_, err := os.Stat(n.artifactPath)
	return n.server.hostsSession(relayTransport) && err == nil
}

// relayCall is one request to a relay route with the narrowest permit that
// covers it and the answer a relay expects.
type relayCall struct {
	name, method, path string
	header             http.Header
	permit             nodeauth.RelayPermit
	wantStatus         int
	wantBody           string
}

func (c relayCall) request() *http.Request {
	r := httptest.NewRequest(c.method, c.path, nil)
	for name, values := range c.header {
		r.Header[name] = slices.Clone(values)
	}
	return r
}

func transportPermit(transport string, ops ...string) nodeauth.RelayPermit {
	return nodeauth.RelayPermit{NodeID: relayNodeID, Transport: transport, Ops: ops}
}

func artifactPermit(artifact string) nodeauth.RelayPermit {
	return nodeauth.RelayPermit{NodeID: relayNodeID, Artifact: artifact, Ops: []string{nodeauth.RelayOpArtifact}}
}

// relayCalls is every relay route of the node, with every method a relay
// uses on it.
func (n *relayNode) relayCalls() []relayCall {
	token := http.Header{streamTokenHeader: {relayStreamToken}}
	return []relayCall{
		{name: "manifest", method: http.MethodGet, path: "/transcode/" + relayTransport + "/master.m3u8", header: token,
			permit: transportPermit(relayTransport, nodeauth.RelayOpManifest), wantStatus: http.StatusOK, wantBody: "#EXTM3U"},
		{name: "segment", method: http.MethodGet, path: "/transcode/" + relayTransport + "/segment/" + relaySegment,
			header: http.Header{streamTokenHeader: {relayStreamToken}, transcodeproxy.RequestHeader: {"1"}},
			permit: transportPermit(relayTransport, nodeauth.RelayOpSegment), wantStatus: http.StatusOK, wantBody: "segment-bytes"},
		{name: "segment acknowledgement", method: http.MethodPost, path: "/transcode/" + relayTransport + "/segment/" + relaySegment + "/downloaded",
			header: http.Header{transcodeproxy.GenerationHeader: {n.generation}},
			permit: transportPermit(relayTransport, nodeauth.RelayOpSegmentAck), wantStatus: http.StatusNoContent},
		{name: "remux preflight", method: http.MethodHead, path: "/remux/" + relayRemuxTransport, header: token,
			permit: transportPermit(relayRemuxTransport, nodeauth.RelayOpRemux), wantStatus: http.StatusOK},
		{name: "remux", method: http.MethodGet, path: "/remux/" + relayRemuxTransport, header: token,
			permit: transportPermit(relayRemuxTransport, nodeauth.RelayOpRemux), wantStatus: http.StatusOK, wantBody: "node-remux-bytes"},
		{name: "artifact preflight", method: http.MethodHead, path: "/downloads/artifacts/" + relayArtifact,
			permit: artifactPermit(relayArtifact), wantStatus: http.StatusOK},
		{name: "artifact", method: http.MethodGet, path: "/downloads/artifacts/" + relayArtifact,
			permit: artifactPermit(relayArtifact), wantStatus: http.StatusOK, wantBody: "artifact-bytes"},
	}
}

// serve sends each relay call signed by sign and requires the relay's answer.
func (n *relayNode) serve(t *testing.T, sign func(t *testing.T, r *http.Request, call relayCall)) {
	t.Helper()
	for _, call := range n.relayCalls() {
		r := call.request()
		sign(t, r, call)
		answer := n.do(r)
		if answer.Code != call.wantStatus || !strings.Contains(answer.Body.String(), call.wantBody) {
			t.Errorf("%s: %s %s = %d %q, want %d %q", call.name, call.method, call.path,
				answer.Code, answer.Body.String(), call.wantStatus, call.wantBody)
		}
	}
	if got := n.session.LastRequestedSegment(); got != relaySegmentNumber {
		t.Errorf("acknowledged segment = %d, want %d", got, relaySegmentNumber)
	}
}

// signOutsidePermit signs r with permit's signing key exactly as a relay
// does, but without nodeauth.SignRelay's refusal to sign a request the permit
// does not cover: what a proxy sends that ignores the scope of the permit it
// holds. The node is the only thing left to refuse it.
func signOutsidePermit(t *testing.T, r *http.Request, nodeKey string, permit nodeauth.RelayPermit) {
	t.Helper()
	encoded, key := nodeauthtest.MintRelay(t, nodeKey, permit)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	emptyBody := sha256.Sum256(nil)
	body := hex.EncodeToString(emptyBody[:])
	mac := hmac.New(sha256.New, key)
	for _, field := range []string{
		"silo-relay-request-v1", encoded, timestamp, r.Method, r.URL.EscapedPath(), r.URL.RawQuery, body,
		r.Header.Get(nodeauth.RelayStreamTokenHeader), r.Header.Get(nodeauth.RelayGenerationHeader),
	} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		mac.Write(length[:])
		mac.Write([]byte(field))
	}
	r.Header.Set("Authorization", nodeauth.RelayScheme+" p="+encoded+",t="+timestamp+",b="+body+",sig="+hex.EncodeToString(mac.Sum(nil)))
}

// A proxy that holds a permit and no node key is served every relay route the
// permit names, with the narrowest permit for each.
func TestPermitServesOnlyAllowedRelayRoutes(t *testing.T) {
	node := newRelayNode(t)
	node.serve(t, func(t *testing.T, r *http.Request, call relayCall) {
		nodeauthtest.SignRelay(t, r, testNodeKey, call.permit)
	})

	// The hand-made signature of signOutsidePermit is the one the node
	// accepts, so the refusals the tests below get with it are about the
	// permit's scope and not a malformed signature.
	node = newRelayNode(t)
	node.serve(t, func(t *testing.T, r *http.Request, call relayCall) {
		signOutsidePermit(t, r, testNodeKey, call.permit)
	})
}

// Every other route of the node refuses a correctly signed permit request,
// whatever the permit: a permit starts, stops, deletes, prepares, lists and
// administers nothing.
func TestPermitCannotStartStopDeletePrepareOrAdminister(t *testing.T) {
	node := newRelayNode(t)
	relay := map[string]bool{}
	for _, call := range node.relayCalls() {
		relay[call.method+" "+call.path] = true
	}
	permits := []nodeauth.RelayPermit{
		transportPermit(relayTransport, nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck, nodeauth.RelayOpRemux),
		transportPermit(relayRemuxTransport, nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck, nodeauth.RelayOpRemux),
		artifactPermit(relayArtifact),
	}
	fill := strings.NewReplacer("{session_id}", relayTransport, "{artifact_id}", relayArtifact, "{name}", relaySegment)
	var refused, public []string
	err := chi.Walk(node.server.router(), func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := fill.Replace(pattern)
		if strings.ContainsAny(path, "{}*") {
			t.Errorf("%s %s: the test cannot fill this route's parameters", method, pattern)
			return nil
		}
		remuxPath := strings.Replace(path, relayTransport, relayRemuxTransport, 1)
		if relay[method+" "+path] || relay[method+" "+remuxPath] {
			return nil
		}
		if node.do(httptest.NewRequest(method, path, nil)).Code != http.StatusUnauthorized {
			public = append(public, method+" "+pattern)
			return nil
		}
		for _, permit := range permits {
			r := httptest.NewRequest(method, path, nil)
			signOutsidePermit(t, r, testNodeKey, permit)
			if answer := node.do(r); answer.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with a permit for %s%s = %d, want 401", method, path, permit.Transport, permit.Artifact, answer.Code)
			}
		}
		refused = append(refused, method+" "+pattern)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The routes that take no credential at all are not what a permit opens.
	slices.Sort(public)
	if want := []string{"GET /api/v1/health", "GET /metrics"}; !slices.Equal(public, want) {
		t.Errorf("routes that answer an unsigned request = %v, want %v", public, want)
	}
	for _, route := range []string{
		"POST /transcode/start", "DELETE /transcode/{session_id}", "GET /transcode/{session_id}/output-bound",
		"POST /downloads/prepare", "GET /downloads/prepare/{artifact_id}/progress",
		"DELETE /downloads/artifacts/{artifact_id}", "GET /downloads/artifacts",
		"POST /chapter-thumbnails/extract", "POST /trickplay/extract", "POST /media-samples/run",
		"POST /admin/force-reload", "POST /admin/reload-config", "POST /admin/reprobe-capabilities",
		"GET /status", "GET /hw-capabilities", "GET /identify",
	} {
		if !slices.Contains(refused, route) {
			t.Errorf("%s was not checked: the node no longer registers it, or a permit now reaches it", route)
		}
	}
	if !node.hosts() {
		t.Error("a refused permit request stopped the session or deleted the artifact")
	}
}

// A permit reaches only its own transport or artifact, only the operations it
// lists, and only the node it was minted for. Every refusal is a 401, which
// is the one status a relay reads as the node refusing its credential.
func TestPermitCannotCrossTransportArtifactOrNode(t *testing.T) {
	node := newRelayNode(t)
	manifest := "/transcode/" + relayTransport + "/master.m3u8"
	segment := "/transcode/" + relayTransport + "/segment/" + relaySegment
	allOps := []string{nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck, nodeauth.RelayOpRemux}
	otherNode := transportPermit(relayTransport, allOps...)
	otherNode.NodeID = relayNodeID + 1

	for _, tc := range []struct {
		name, method, path string
		nodeKey            string
		permit             nodeauth.RelayPermit
	}{
		{name: "another transport's permit", method: http.MethodGet, path: manifest,
			nodeKey: testNodeKey, permit: transportPermit("other-transport", allOps...)},
		{name: "a segment under a manifest permit", method: http.MethodGet, path: segment,
			nodeKey: testNodeKey, permit: transportPermit(relayTransport, nodeauth.RelayOpManifest)},
		{name: "an acknowledgement under a segment permit", method: http.MethodPost, path: segment + "/downloaded",
			nodeKey: testNodeKey, permit: transportPermit(relayTransport, nodeauth.RelayOpManifest, nodeauth.RelayOpSegment)},
		{name: "a remux under an HLS permit", method: http.MethodGet, path: "/remux/" + relayRemuxTransport,
			nodeKey: testNodeKey, permit: transportPermit(relayRemuxTransport, nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck)},
		{name: "another artifact's permit", method: http.MethodGet, path: "/downloads/artifacts/" + relayArtifact,
			nodeKey: testNodeKey, permit: artifactPermit("other-artifact")},
		{name: "an artifact permit named like the transport", method: http.MethodGet, path: manifest,
			nodeKey: testNodeKey, permit: artifactPermit(relayTransport)},
		{name: "a transport permit named like the artifact", method: http.MethodGet, path: "/downloads/artifacts/" + relayArtifact,
			nodeKey: testNodeKey, permit: transportPermit(relayArtifact, allOps...)},
		{name: "a permit for another node", method: http.MethodGet, path: manifest,
			nodeKey: testNodeKey, permit: otherNode},
		{name: "a permit minted with another node's key", method: http.MethodGet, path: manifest,
			nodeKey: relayOtherNodeKey, permit: transportPermit(relayTransport, allOps...)},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set(transcodeproxy.GenerationHeader, node.generation)
		signOutsidePermit(t, r, tc.nodeKey, tc.permit)
		if answer := node.do(r); answer.Code != http.StatusUnauthorized {
			t.Errorf("%s: %s %s = %d %q, want 401", tc.name, tc.method, tc.path, answer.Code, answer.Body.String())
		}
	}

	// A permit signature covers its route: moved to another route of the same
	// transport, which the permit also allows, it is refused.
	signed := httptest.NewRequest(http.MethodGet, manifest, nil)
	nodeauthtest.SignRelay(t, signed, testNodeKey, transportPermit(relayTransport, allOps...))
	moved := httptest.NewRequest(http.MethodGet, segment, nil)
	moved.Header.Set("Authorization", signed.Header.Get("Authorization"))
	if answer := node.do(moved); answer.Code != http.StatusUnauthorized {
		t.Errorf("signature moved to another route = %d, want 401", answer.Code)
	}

	// The stream token a node rebuilds a lost session from is signed too.
	swapped := httptest.NewRequest(http.MethodGet, manifest, nil)
	swapped.Header.Set(streamTokenHeader, relayStreamToken)
	nodeauthtest.SignRelay(t, swapped, testNodeKey, transportPermit(relayTransport, allOps...))
	swapped.Header.Set(streamTokenHeader, "another-viewers-token")
	if answer := node.do(swapped); answer.Code != http.StatusUnauthorized {
		t.Errorf("stream token changed after signing = %d, want 401", answer.Code)
	}

	// A node without a usable key of its own accepts no permit.
	for _, key := range []string{"", "not-a-node-key"} {
		keyless := newRelayNode(t)
		keyless.server.nodeKey = key
		r := httptest.NewRequest(http.MethodGet, manifest, nil)
		nodeauthtest.SignRelay(t, r, testNodeKey, transportPermit(relayTransport, allOps...))
		if answer := keyless.do(r); answer.Code != http.StatusUnauthorized {
			t.Errorf("node with key %q = %d, want 401", key, answer.Code)
		}
	}
	if got := node.session.LastRequestedSegment(); got == relaySegmentNumber {
		t.Error("a refused acknowledgement was recorded")
	}
}

// A proxy that reads the database signs with the node's own key, as it did
// before relay permits, and is served every relay route unchanged. It still
// sets the generation after it signs.
func TestOrdinaryNodeSignatureStillWorksOnEveryRelayRoute(t *testing.T) {
	node := newRelayNode(t)
	node.serve(t, func(t *testing.T, r *http.Request, _ relayCall) {
		generation := r.Header.Get(transcodeproxy.GenerationHeader)
		r.Header.Del(transcodeproxy.GenerationHeader)
		nodeauthtest.Sign(t, r, testNodeKey)
		if generation != "" {
			r.Header.Set(transcodeproxy.GenerationHeader, generation)
		}
	})

	// The node's key under the permit scheme's name is not a permit.
	r := httptest.NewRequest(http.MethodGet, "/transcode/"+relayTransport+"/master.m3u8", nil)
	nodeauthtest.Sign(t, r, testNodeKey)
	_, params, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	r.Header.Set("Authorization", nodeauth.RelayScheme+" "+params)
	if answer := node.do(r); answer.Code != http.StatusUnauthorized {
		t.Errorf("node signature under the relay scheme = %d, want 401", answer.Code)
	}
}

// The acknowledgement a key-only proxy sends is signed over its generation:
// the relay's own client is accepted, and a generation changed on the way is
// not.
func TestAcknowledgementGenerationIsAuthenticated(t *testing.T) {
	node := newRelayNode(t)
	listener := httptest.NewServer(node.server.Handler())
	t.Cleanup(listener.Close)
	segmentPath := "/transcode/" + relayTransport + "/segment/" + relaySegment
	ackPermit := transportPermit(relayTransport, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck)

	changed := httptest.NewRequest(http.MethodPost, segmentPath+"/downloaded", nil)
	changed.Header.Set(transcodeproxy.GenerationHeader, "another-generation")
	nodeauthtest.SignRelay(t, changed, testNodeKey, ackPermit)
	changed.Header.Set(transcodeproxy.GenerationHeader, node.generation)
	if answer := node.do(changed); answer.Code != http.StatusUnauthorized {
		t.Fatalf("acknowledgement with a generation changed after signing = %d, want 401", answer.Code)
	}
	unsigned := httptest.NewRequest(http.MethodPost, segmentPath+"/downloaded", nil)
	nodeauthtest.SignRelay(t, unsigned, testNodeKey, ackPermit)
	unsigned.Header.Set(transcodeproxy.GenerationHeader, node.generation)
	if answer := node.do(unsigned); answer.Code != http.StatusUnauthorized {
		t.Fatalf("acknowledgement with a generation added after signing = %d, want 401", answer.Code)
	}
	if got := node.session.LastRequestedSegment(); got == relaySegmentNumber {
		t.Fatal("a refused acknowledgement was recorded")
	}

	keys := nodeauthtest.RelayKeyring(t, testNodeKey, listener.URL, ackPermit)
	if err := transcodeproxy.Acknowledge(t.Context(), listener.Client(), listener.URL, segmentPath, keys, node.generation); err != nil {
		t.Fatalf("Acknowledge under a relay permit: %v", err)
	}
	if got := node.session.LastRequestedSegment(); got != relaySegmentNumber {
		t.Fatalf("acknowledged segment = %d, want %d", got, relaySegmentNumber)
	}
}

// A node that can check a permit says so in its capability report, and the
// feature is part of the hash the core watches: a node upgraded to accept
// permits is read again, and the core issues permits only for a node whose
// current report carries the feature.
func TestRelayCapabilityParticipatesInCapabilityHash(t *testing.T) {
	capabilities := func(server *Server, key string) playback.HWAccelInfo {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/hw-capabilities", nil)
		nodeauthtest.Sign(t, request, key)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code == http.StatusServiceUnavailable {
			t.Skip("this host's ffmpeg cannot answer a capability probe")
		}
		var info playback.HWAccelInfo
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &info) != nil {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		return info
	}

	server := newProbingTestServer(t)
	info := capabilities(server, testNodeKey)
	if !slices.Contains(info.TransportFeatures, playback.TransportFeatureRelayPermitV1) {
		t.Fatalf("transport features = %v, want %s", info.TransportFeatures, playback.TransportFeatureRelayPermitV1)
	}
	if got := playback.ComputeCapabilityHash(info); got != info.CapabilityHash {
		t.Fatalf("capability hash = %q, want the hash of the report %q", info.CapabilityHash, got)
	}
	before := info
	before.TransportFeatures = slices.DeleteFunc(slices.Clone(info.TransportFeatures), func(feature string) bool {
		return feature == playback.TransportFeatureRelayPermitV1
	})
	if playback.ComputeCapabilityHash(before) == info.CapabilityHash {
		t.Fatal("the capability hash does not change with the relay permit feature")
	}
	if got := decodeHealth(t, server).CapabilitiesHash; got != info.CapabilityHash {
		t.Fatalf("health advertises hash %q, want %q", got, info.CapabilityHash)
	}

	// A key that names no node cannot check which node a permit is for.
	const unnamed = "a-key-that-names-no-node"
	server = newProbingTestServer(t)
	server.nodeKey = unnamed
	if info := capabilities(server, unnamed); slices.Contains(info.TransportFeatures, playback.TransportFeatureRelayPermitV1) {
		t.Fatalf("transport features = %v, want no relay permits from a node that cannot check them", info.TransportFeatures)
	}
}

// The node decides a permit's scope a second time from the route the router
// matched and the id the handler reads, so a permit that passed verification
// still reaches nothing else: not another transport or artifact, not an
// operation it does not list, and no route outside relayRoutes.
func TestAuthorizeRelayOperationChecksTheRoutedRequest(t *testing.T) {
	routed := func(method, pattern string, params map[string]string) *http.Request {
		routeContext := chi.NewRouteContext()
		routeContext.RoutePatterns = []string{pattern}
		for name, value := range params {
			routeContext.URLParams.Add(name, value)
		}
		r := httptest.NewRequest(method, "/", nil)
		return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeContext))
	}
	hls := transportPermit(relayTransport, nodeauth.RelayOpManifest, nodeauth.RelayOpSegment)
	artifact := artifactPermit(relayArtifact)
	const (
		manifestRoute = "/transcode/{session_id}/master.m3u8"
		artifactRoute = "/downloads/artifacts/{artifact_id}"
	)
	for _, tc := range []struct {
		name, method, pattern string
		params                map[string]string
		permit                *nodeauth.RelayPermit
		allowed               bool
	}{
		{name: "the permit's transport and operation", method: http.MethodGet, pattern: manifestRoute,
			params: map[string]string{"session_id": relayTransport}, permit: &hls, allowed: true},
		{name: "the permit's artifact", method: http.MethodHead, pattern: artifactRoute,
			params: map[string]string{"artifact_id": relayArtifact}, permit: &artifact, allowed: true},
		{name: "another transport routed", method: http.MethodGet, pattern: manifestRoute,
			params: map[string]string{"session_id": "other-transport"}, permit: &hls},
		{name: "an operation the permit does not list", method: http.MethodGet, pattern: "/remux/{session_id}",
			params: map[string]string{"session_id": relayTransport}, permit: &hls},
		{name: "another artifact routed", method: http.MethodGet, pattern: artifactRoute,
			params: map[string]string{"artifact_id": "other-artifact"}, permit: &artifact},
		{name: "an artifact permit on a transport route", method: http.MethodGet, pattern: manifestRoute,
			params: map[string]string{"session_id": relayArtifact}, permit: &artifact},
		{name: "a method the route does not take a permit for", method: http.MethodDelete, pattern: artifactRoute,
			params: map[string]string{"artifact_id": relayArtifact}, permit: &artifact},
		{name: "a route outside the relay routes", method: http.MethodDelete, pattern: "/transcode/{session_id}",
			params: map[string]string{"session_id": relayTransport}, permit: &hls},
		{name: "no route parameter", method: http.MethodGet, pattern: manifestRoute, permit: &hls},
		{name: "no permit", method: http.MethodGet, pattern: manifestRoute,
			params: map[string]string{"session_id": relayTransport}},
	} {
		err := authorizeRelayOperation(routed(tc.method, tc.pattern, tc.params), tc.permit)
		if tc.allowed {
			if err != nil {
				t.Errorf("%s: refused: %v", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, nodeauth.ErrUnauthorized) || !errors.Is(err, nodeauth.ErrRelayScope) {
			t.Errorf("%s: error = %v, want a refusal that matches ErrUnauthorized and ErrRelayScope", tc.name, err)
		}
	}
	if err := authorizeRelayOperation(httptest.NewRequest(http.MethodGet, "/transcode/"+relayTransport+"/master.m3u8", nil), &hls); !errors.Is(err, nodeauth.ErrUnauthorized) {
		t.Errorf("unrouted request: error = %v, want a refusal", err)
	}

	// The node's table names the same routes, operations and resource kinds
	// as the one nodeauth signs and verifies by.
	fill := strings.NewReplacer("{session_id}", "an-id", "{artifact_id}", "an-id", "{name}", relaySegment)
	for key, scope := range relayRoutes {
		route, ok := nodeauth.RelayRouteOf(key.method, fill.Replace(key.pattern))
		want := nodeauth.RelayRoute{Op: scope.op, Transport: "an-id"}
		if scope.artifact {
			want = nodeauth.RelayRoute{Op: scope.op, Artifact: "an-id"}
		}
		if !ok || route != want {
			t.Errorf("%s %s: nodeauth reads it as %+v (%v), the node as %+v", key.method, key.pattern, route, ok, want)
		}
	}
}

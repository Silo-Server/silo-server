package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

const rehomeTestTransport = "rehome-transport"

// fakeRehomeNode is a transcode node that accepts a start and then serves the
// started transport's segments.
type fakeRehomeNode struct {
	server      *httptest.Server
	starts      atomic.Int32
	stops       atomic.Int32
	legacyAudio bool
	// keyframeEcho echoes keyframe_playlist without planning, like a node
	// that can't plan the copy (keyframe_planned omitted).
	keyframeEcho bool
	planGone     bool
	release      chan struct{} // when non-nil, a start waits for it to close

	mu       sync.Mutex
	lastSeen transcodenode.TranscodeStartRequest
}

func newFakeRehomeNode(t *testing.T, gated bool) *fakeRehomeNode {
	t.Helper()
	node := &fakeRehomeNode{}
	if gated {
		node.release = make(chan struct{})
	}
	node.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			var req transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			node.mu.Lock()
			node.lastSeen = req
			node.mu.Unlock()
			node.starts.Add(1)
			if node.planGone {
				http.Error(w, "playback session ended", http.StatusGone)
				return
			}
			if node.release != nil {
				<-node.release
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			// Like a node from before MPEG-TS copy attestation: it echoes the
			// copy-fMP4 recipe version but not copy_video_mpegts.
			_ = json.NewEncoder(w).Encode(transcodenode.TranscodeStartResponse{SessionID: req.SessionID, Status: "started", CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion, RequireAudioTrack: req.RequireAudioTrack && !node.legacyAudio,
				KeyframePlaylist: req.KeyframePlaylist && node.keyframeEcho})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/transcode/"+rehomeTestTransport+"/segment/"):
			_, _ = io.WriteString(w, "moved:"+strings.TrimPrefix(r.URL.Path, "/transcode/"+rehomeTestTransport+"/segment/"))
		case r.Method == http.MethodDelete:
			node.stops.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(node.server.Close)
	return node
}

func (n *fakeRehomeNode) lastStart() transcodenode.TranscodeStartRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastSeen
}

// unreachableNodeURL returns a URL nothing listens on, so a dial is refused.
func unreachableNodeURL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	return url
}

type rehomeFixture struct {
	handler  *PlaybackHandler
	sessions *playback.SessionManager
	planner  *nodepool.Planner
	session  *playback.Session
	token    string
	deadURL  string
}

// newRehomeFixture starts a native API-relayed transcode on nodes[0] and pools
// every node in nodes.
func newRehomeFixture(t *testing.T, nodes []*nodepool.Node, ffmpegPath string) *rehomeFixture {
	t.Helper()
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes(nodes)
	planner := nodepool.NewPlanner(nodepool.NewProxyPool(), pool)

	sessions := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessions)
	handler.JWTSecret = "rehome-secret"
	handler.NodeKeys = nodeauthtest.SameKey("rehome-secret")
	handler.NodePlanner = planner
	handler.PlaybackConfig = playbackTestConfig(ffmpegPath, t.TempDir())

	session, err := sessions.StartSession(1, "profile-1", 42, playback.PlayTranscode, false)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	t.Cleanup(func() {
		if ts := handler.tm.GetTranscodeSession(session.ID); ts != nil {
			_ = ts.Close()
		}
	})
	deadURL := nodes[0].URL
	if err := sessions.SetTranscodeRoute(session.ID, playback.TranscodeRoute{NodeURL: deadURL, TransportID: rehomeTestTransport}); err != nil {
		t.Fatal(err)
	}
	if err := sessions.SetNodeRoutingAssignment(session.ID, playback.NodeRoutingAssignment{
		Workload: string(noderouting.WorkloadVideoTranscode), Execution: string(noderouting.ExecutionTranscode),
		ExecutionNodeID: nodes[0].ID, ExecutionNodeURL: deadURL, Egress: string(noderouting.EgressAPI),
	}); err != nil {
		t.Fatal(err)
	}
	card := playback.NewRecipeCard(1, "profile-1", 42, deadURL, playback.TranscodeOpts{
		SessionID: session.ID, TranscodeTransportID: rehomeTestTransport, InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		AudioTrackIndex: -1, SubtitleTrackIndex: -1, TotalDuration: 600,
	})
	card.RoutingWorkload = string(noderouting.WorkloadVideoTranscode)
	card.RoutingExecution = string(noderouting.ExecutionTranscode)
	card.RoutingExecutionNodeID = nodes[0].ID
	card.RoutingEgress = string(noderouting.EgressAPI)
	token := handler.signSessionToken(card, false)
	if token == "" {
		t.Fatal("sign stream token returned empty")
	}
	return &rehomeFixture{handler: handler, sessions: sessions, planner: planner, session: session, token: token, deadURL: deadURL}
}

func (f *rehomeFixture) segment(name string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	f.handler.HandleGetTranscodeSegment(rr, playbackTestRequest(http.MethodGet,
		"/api/v2/playback/transcode/"+f.session.ID+"/segment/"+name+"?st="+f.token, nil,
		map[string]string{"session_id": f.session.ID, "name": name}))
	return rr
}

func pooledNode(id int, url string) *nodepool.Node {
	return &nodepool.Node{ID: id, Name: "node", Type: "transcode", URL: url, Enabled: true, Healthy: true}
}

// TestRelayMovesTranscodeOffUnreachableNodeToAnotherNode covers the reported
// failure: the node died, so the relay's connection is refused. The transcode
// must restart on the healthy node at the requested segment, the request must
// be served from it, and the dead node must stop being selected.
func TestRelayMovesTranscodeOffUnreachableNodeToAnotherNode(t *testing.T) {
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, healthy.server.URL),
	}, "ffmpeg")
	f.handler.SourceGrants = nodesourcetest.Granter{}

	rr := f.segment("seg_00003.ts")
	if rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00003.ts" {
		t.Fatalf("status = %d, body = %q; want the segment served by the healthy node", rr.Code, rr.Body.String())
	}

	start := healthy.lastStart()
	if start.SessionID != rehomeTestTransport {
		t.Fatalf("started transport %q, want the session's transport %q", start.SessionID, rehomeTestTransport)
	}
	if start.StartSegmentNumber != 3 || start.SeekSeconds != 6 {
		t.Fatalf("started at segment %d (%.1fs), want segment 3 (6.0s) so numbering continues",
			start.StartSegmentNumber, start.SeekSeconds)
	}
	if start.InputPath != "/media/movie.mkv" || start.TargetCodecVideo != "h264" || !start.RequireReady {
		t.Fatalf("start request lost the recipe: %+v", start)
	}
	// The replacement start is granted to the replacement node.
	if want := nodesourcetest.Grant(2, 42, "/media/movie.mkv"); start.SourceGrant != want {
		t.Fatalf("moved start source grant = %q, want %q", start.SourceGrant, want)
	}

	session, err := f.sessions.GetSession(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if session.TranscodeNodeURL != healthy.server.URL || session.TranscodeTransportID != rehomeTestTransport {
		t.Fatalf("session route = %q/%q, want the healthy node with the same transport", session.TranscodeNodeURL, session.TranscodeTransportID)
	}
	if session.RoutingExecutionNodeID != 2 || session.RoutingEgress != string(noderouting.EgressAPI) {
		t.Fatalf("routing = node %d egress %q, want node 2 behind the API", session.RoutingExecutionNodeID, session.RoutingEgress)
	}
	if f.planner.TranscodeNodeHealthy(f.deadURL) {
		t.Fatal("the unreachable node is still selectable")
	}

	// The next segment goes straight to the new node, with no second start.
	if rr := f.segment("seg_00004.ts"); rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00004.ts" {
		t.Fatalf("next segment status = %d, body = %q", rr.Code, rr.Body.String())
	}
	if got := healthy.starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
}

// TestRelayMoveSkipsTheDeadNodesRow covers a stream_nodes row repointed at a
// replacement process while the old one hangs. The replacement shares the
// dead node's row id, so a move there under the same transport id would leave
// its card deletable by the old process; the move picks another node.
func TestRelayMoveSkipsTheDeadNodesRow(t *testing.T) {
	replacement := newFakeRehomeNode(t, false)
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(1, replacement.server.URL),
		pooledNode(2, healthy.server.URL),
	}, "ffmpeg")

	rr := f.segment("seg_00003.ts")
	if rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00003.ts" {
		t.Fatalf("status = %d, body = %q", rr.Code, rr.Body.String())
	}
	if got := replacement.starts.Load(); got != 0 {
		t.Fatalf("starts on the dead node's row = %d, want 0", got)
	}
	if got := healthy.starts.Load(); got != 1 {
		t.Fatalf("starts on the other node = %d, want 1", got)
	}
}

// TestRelayMovesTokenlessTranscodeFromStoredRecipe covers a session whose URLs
// carry no stream token: the recipe comes from the node recipe store, and the
// stored card follows the transport to its new node so that node can rebuild
// it after its own restart.
func TestRelayMovesTokenlessTranscodeFromStoredRecipe(t *testing.T) {
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, healthy.server.URL),
	}, "ffmpeg")
	stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	store := newSharedRecipeStore(*stored)
	f.handler.NodeRecipeStore = store

	rr := httptest.NewRecorder()
	f.handler.HandleGetTranscodeSegment(rr, playbackTestRequest(http.MethodGet,
		"/api/v2/playback/transcode/"+f.session.ID+"/segment/seg_00005.ts", nil,
		map[string]string{"session_id": f.session.ID, "name": "seg_00005.ts"}))
	if rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00005.ts" {
		t.Fatalf("status = %d, body = %q", rr.Code, rr.Body.String())
	}
	if got := healthy.lastStart().StartSegmentNumber; got != 5 {
		t.Fatalf("started at segment %d, want 5", got)
	}
	// The new card is written once the retire to the old node has finished.
	waitForStoredRecipeNode(t, store, healthy.server.URL, 2)
}

// TestRelayMovesTranscodeOffUnreachableNodeToThisServer covers the
// single-node deployment: with no other node, a policy that lets the API
// execute rebuilds the transcode here and serves it locally.
func TestRelayMovesTranscodeOffUnreachableNodeToThisServer(t *testing.T) {
	f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, unreachableNodeURL(t))}, writePlaybackTestFFmpegSleep(t, "30"))

	rr := httptest.NewRecorder()
	f.handler.HandleGetTranscodeManifest(rr, playbackTestRequest(http.MethodGet,
		"/api/v2/playback/transcode/"+f.session.ID+"/master.m3u8?st="+f.token, nil,
		map[string]string{"session_id": f.session.ID}))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "#EXTM3U") {
		t.Fatalf("status = %d, body = %q; want a manifest served by this server", rr.Code, rr.Body.String())
	}
	if f.handler.tm.GetTranscodeSession(f.session.ID) == nil {
		t.Fatal("no local transcode runs the moved session")
	}
	session, err := f.sessions.GetSession(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if session.TranscodeNodeURL != "" || session.RoutingExecution != string(noderouting.ExecutionAPI) || session.RoutingExecutionNodeID != 0 {
		t.Fatalf("session still names node %q (execution %q, node %d)", session.TranscodeNodeURL, session.RoutingExecution, session.RoutingExecutionNodeID)
	}
}

// TestRelayDoesNotMoveTranscodeWhenWorkerOnlyHasNoOtherNode pins that the
// move never crosses a hard execution boundary: worker_only with no healthy
// node left answers the relay failure instead of transcoding on the API.
func TestRelayDoesNotMoveTranscodeWhenWorkerOnlyHasNoOtherNode(t *testing.T) {
	f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, unreachableNodeURL(t))}, writePlaybackTestFFmpegSleep(t, "30"))
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}

	if rr := f.segment("seg_00003.ts"); rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %q; want 502", rr.Code, rr.Body.String())
	}
	if f.handler.tm.GetTranscodeSession(f.session.ID) != nil {
		t.Fatal("worker_only transcode was moved onto the API")
	}
}

// TestRelayKeepsLiveNodeHTTPErrors pins the other side of the boundary: a node
// that answers is alive, so its HTTP error is relayed and nothing moves.
func TestRelayKeepsLiveNodeHTTPErrors(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "encoder exploded", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	spare := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, failing.URL), pooledNode(2, spare.server.URL)}, "ffmpeg")

	rr := f.segment("seg_00003.ts")
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "encoder exploded") {
		t.Fatalf("status = %d, body = %q; want the node's own error relayed", rr.Code, rr.Body.String())
	}
	if got := spare.starts.Load(); got != 0 {
		t.Fatalf("starts on the spare node = %d, want 0", got)
	}
	session, err := f.sessions.GetSession(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if session.TranscodeNodeURL != failing.URL {
		t.Fatalf("session moved to %q after an HTTP error", session.TranscodeNodeURL)
	}
	if !f.planner.TranscodeNodeHealthy(failing.URL) {
		t.Fatal("a node that answered was marked unhealthy")
	}
}

// TestRelayMovesEachSessionOnceUnderConcurrentRequests pins the pacing: every
// request that finds the node dead waits on one move, so the replacement node
// sees exactly one start however many segment requests arrive together.
func TestRelayMovesEachSessionOnceUnderConcurrentRequests(t *testing.T) {
	healthy := newFakeRehomeNode(t, true)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, healthy.server.URL),
	}, "ffmpeg")

	const requests = 8
	results := make(chan *httptest.ResponseRecorder, requests)
	for i := range requests {
		go func() { results <- f.segment("seg_0000" + string(rune('0'+i)) + ".ts") }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for healthy.starts.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no start reached the healthy node")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(healthy.release)
	for range requests {
		rr := <-results
		if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Body.String(), "moved:") {
			t.Fatalf("status = %d, body = %q", rr.Code, rr.Body.String())
		}
	}
	if got := healthy.starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want exactly one move", got)
	}
}

// sharedRecipeStore is the node recipe store the API replicas share
// (Redis in production). It is safe for the move's background retire.
type sharedRecipeStore struct {
	mu    sync.Mutex
	cards map[string]playback.RecipeCard
}

func newSharedRecipeStore(card playback.RecipeCard) *sharedRecipeStore {
	return &sharedRecipeStore{cards: map[string]playback.RecipeCard{rehomeTestTransport: card}}
}

func (s *sharedRecipeStore) Enabled() bool { return true }

func (s *sharedRecipeStore) Get(_ context.Context, transportID string) (*playback.RecipeCard, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	card, ok := s.cards[transportID]
	if !ok {
		return nil, false
	}
	return &card, true
}

func (s *sharedRecipeStore) Put(_ context.Context, transportID string, card playback.RecipeCard) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cards[transportID] = card
	return nil
}

func (s *sharedRecipeStore) Delete(_ context.Context, transportID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cards, transportID)
	return nil
}

func waitForStoredRecipeNode(t *testing.T, store *sharedRecipeStore, nodeURL string, nodeID int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		card, ok := store.Get(context.Background(), rehomeTestTransport)
		if ok && card.TranscodeNodeURL == nodeURL && card.RoutingExecutionNodeID == nodeID {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored recipe = %+v (present %v), want one naming node %q (id %d)", card, ok, nodeURL, nodeID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// newKeyedPlaybackHandler is NewPlaybackHandler with a keyring that signs
// every call to a node, as the router wires it. A test about signing sets its
// own NodeKeys.
func newKeyedPlaybackHandler(sessions SessionManagerInterface, opts ...FilePathResolver) *PlaybackHandler {
	handler := NewPlaybackHandler(sessions, opts...)
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	return handler
}

// transcodeCapabilityKey is the capability cache key of the transcode node at
// nodeURL.
func transcodeCapabilityKey(nodeURL string) v3NodeCapabilityKey {
	return v3NodeCapabilityKey{target: nodeauth.TargetTranscode, url: nodepool.NormalizeNodeURL(nodeURL)}
}

// seedNodeTransformations records the transformation inventory a node
// advertises, as a capability probe would.
func seedNodeTransformations(h *PlaybackHandler, nodeURL, videoRecipeVersion string) {
	h.v3NodeCapabilitiesMu.Lock()
	defer h.v3NodeCapabilitiesMu.Unlock()
	if h.v3NodeCapabilities == nil {
		h.v3NodeCapabilities = map[v3NodeCapabilityKey]v3NodeCapabilityCache{}
	}
	h.v3NodeCapabilities[transcodeCapabilityKey(nodeURL)] = v3NodeCapabilityCache{
		transformations: []playback.TransformationV3{{Name: playback.TransformationVideoToH264V3, Executor: playback.ExecutorServerV3, RecipeVersion: videoRecipeVersion}},
		expiresAt:       time.Now().Add(time.Hour),
	}
}

// TestRelayMoveKeepsTheSessionsRecipeVersions pins that a move applies the
// capability filter of a fresh start: during a rolling upgrade, a node that
// advertises an older video recipe must not continue a transport encoded with
// the newer one.
func TestRelayMoveKeepsTheSessionsRecipeVersions(t *testing.T) {
	older := newFakeRehomeNode(t, false)
	current := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, older.server.URL),
		pooledNode(3, current.server.URL),
	}, "ffmpeg")
	store := playback.NewMemoryPlanStoreV3()
	if err := store.SaveAttempt(context.Background(), playback.AttemptRecordV3{
		PlaybackAttemptID: "attempt-1", SessionID: f.session.ID, UserID: 1, CurrentPlanID: "plan-1",
		CurrentPlan: playback.PlanV3{PlanID: "plan-1", Transformations: []playback.TransformationV3{
			{Name: playback.TransformationVideoToH264V3, Executor: playback.ExecutorServerV3, RecipeVersion: "2"},
		}},
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	f.handler.PlanStoreV3 = store
	seedNodeTransformations(f.handler, older.server.URL, "1")
	seedNodeTransformations(f.handler, current.server.URL, "2")

	if rr := f.segment("seg_00003.ts"); rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00003.ts" {
		t.Fatalf("status = %d, body = %q; want the segment served by the current node", rr.Code, rr.Body.String())
	}
	if got := older.starts.Load(); got != 0 {
		t.Fatalf("starts on the node with the older recipe = %d, want 0", got)
	}
	if got := current.starts.Load(); got != 1 {
		t.Fatalf("starts on the node with the session's recipe = %d, want 1", got)
	}
}

// TestRelayMoveRefusesANodeThatDoesNotAttestMPEGTS pins that a move checks the
// MPEG-TS echo as a start does: a node that omits it would publish fMP4 under
// a plan that promises MPEG-TS.
func TestRelayMoveRefusesANodeThatDoesNotAttestMPEGTS(t *testing.T) {
	legacy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, legacy.server.URL),
	}, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}
	card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	card.PlayMethod, card.CopyFMP4RecipeVersion = streamtoken.PlayMethodCopyFMP4Transcode, playback.CopyFMP4RecipeVersion
	card.SourceVideoCodec, card.TargetCodecVideo, card.TargetCodecAudio, card.CopyVideoMPEGTS = "h264", "copy", "copy", true
	f.token = f.handler.signSessionToken(*card, false)

	if rr := f.segment("seg_00003.ts"); rr.Code == http.StatusOK {
		t.Fatalf("status = %d, body = %q; want the unattested node refused", rr.Code, rr.Body.String())
	}
	if legacy.starts.Load() != 1 || !legacy.lastStart().CopyVideoMPEGTS {
		t.Fatalf("starts = %d, request = %+v; want one MPEG-TS start", legacy.starts.Load(), legacy.lastStart())
	}
}

// TestRelayMoveKeepsTheKeyframePlaylist pins that a move asks the new node for
// the recipe's keyframe playlist and checks its echo as a start does: the
// player may hold the planned playlist, which FFmpeg's own does not match.
func TestRelayMoveKeepsTheKeyframePlaylist(t *testing.T) {
	legacy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, legacy.server.URL),
	}, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}
	card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	card.PlayMethod, card.CopyFMP4RecipeVersion = streamtoken.PlayMethodCopyFMP4Transcode, playback.CopyFMP4RecipeVersion
	card.SourceVideoCodec, card.TargetCodecVideo, card.TargetCodecAudio, card.KeyframePlaylist = "h264", "copy", "copy", true
	f.token = f.handler.signSessionToken(*card, false)

	if rr := f.segment("seg_00003.ts"); rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %q; want a retryable refusal for an unplanned copy", rr.Code, rr.Body.String())
	}
	if start := legacy.lastStart(); legacy.starts.Load() != 1 || !start.KeyframePlaylist {
		t.Fatalf("starts = %d, request = %+v; want one keyframe-playlist start", legacy.starts.Load(), start)
	}
}

// A client holding a planned playlist must start a new session if no
// remaining node can serve that playlist on its original timeline.
func TestRelayMoveRequiresTheKeyframePlan(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		echo, gone, temporary bool
	}{
		{name: "understood the request but did not plan", echo: true},
		{name: "ignored the playlist request"},
		{name: "could not rebuild the resume", gone: true},
		{name: "one executor temporarily unavailable", temporary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unplanned := newFakeRehomeNode(t, false)
			unplanned.keyframeEcho, unplanned.planGone = tc.echo, tc.gone
			nodes := []*nodepool.Node{pooledNode(1, unreachableNodeURL(t))}
			if tc.temporary {
				nodes = append(nodes, pooledNode(2, unreachableNodeURL(t)))
			}
			nodes = append(nodes, pooledNode(3, unplanned.server.URL))
			f := newPlannedMoveFixture(t, nodes, tc.gone)

			rr := f.segment("seg_00003.ts")
			if tc.temporary {
				if rr.Code != http.StatusBadGateway {
					t.Fatalf("temporary failure and plan refusal: got %d, want 502", rr.Code)
				}
			} else if rr.Code != http.StatusGone || !strings.Contains(rr.Body.String(), playbackSessionEndedErrorCode) {
				t.Fatalf("status = %d, body = %q; want the node that didn't plan refused and the session ended", rr.Code, rr.Body.String())
			}
			start := unplanned.lastStart()
			if unplanned.starts.Load() != 1 || start.KeyframePlanTimeline == nil || *start.KeyframePlanTimeline != plannedMoveTimeline {
				t.Fatalf("starts = %d, request timeline = %v; want one start carrying %v", unplanned.starts.Load(), start.KeyframePlanTimeline, plannedMoveTimeline)
			}
		})
	}
}

// TestRelayMoveKeepsATimelineLearnedAfterTheToken pins that a move of a
// transport whose stream token predates its timeline takes the one its stored
// recipe learned on an earlier move.
func TestRelayMoveKeepsATimelineLearnedAfterTheToken(t *testing.T) {
	node := newFakeRehomeNode(t, false)
	node.keyframeEcho = true
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, node.server.URL),
	}, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}
	card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	card.PlayMethod, card.CopyFMP4RecipeVersion = streamtoken.PlayMethodCopyFMP4Transcode, playback.CopyFMP4RecipeVersion
	card.SourceVideoCodec, card.TargetCodecVideo, card.TargetCodecAudio = "h264", "copy", "copy"
	card.KeyframePlaylist, card.KeyframePlanned = true, true
	f.token = f.handler.signSessionToken(*card, false)
	stored := *card
	timeline := 0.083
	stored.KeyframePlanTimeline = &timeline
	f.handler.NodeRecipeStore = newSharedRecipeStore(stored)

	_ = f.segment("seg_00003.ts")
	if start := node.lastStart(); node.starts.Load() != 1 || start.KeyframePlanTimeline == nil || *start.KeyframePlanTimeline != timeline {
		t.Fatalf("starts = %d, request timeline = %v; want one start carrying the stored %v", node.starts.Load(), start.KeyframePlanTimeline, timeline)
	}
}

// TestRelayMoveKeepsStoredRecipeAfterRefusedStart pins that a move that finds
// no executor leaves a tokenless session the only recipe it has: neither the
// candidate's rollback release nor anything else in the move removes it.
func TestRelayMoveKeepsStoredRecipeAfterRefusedStart(t *testing.T) {
	var store *sharedRecipeStore
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "no capacity", http.StatusServiceUnavailable)
	}))
	t.Cleanup(refusing.Close)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, refusing.URL),
	}, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}
	stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	store = newSharedRecipeStore(*stored)
	f.handler.NodeRecipeStore = store

	rr := httptest.NewRecorder()
	f.handler.HandleGetTranscodeSegment(rr, playbackTestRequest(http.MethodGet,
		"/api/v2/playback/transcode/"+f.session.ID+"/segment/seg_00005.ts", nil,
		map[string]string{"session_id": f.session.ID, "name": "seg_00005.ts"}))
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %q; want 502 with no executor left", rr.Code, rr.Body.String())
	}
	if card, ok := store.Get(context.Background(), rehomeTestTransport); !ok || card.TranscodeNodeURL != f.deadURL {
		t.Fatalf("stored recipe = %+v (present %v), want the original card kept", card, ok)
	}
}

// TestRelayMoveWritesStoredRecipeBeforeTheRetireCompletes covers a node that
// hangs rather than refusing connections: the retire release to it does not
// finish. The card naming the new node must be stored when the move answers,
// not when the retire gives up, so a session whose URLs carry a token can
// rebuild on the new node if that node restarts meanwhile.
func TestRelayMoveWritesStoredRecipeBeforeTheRetireCompletes(t *testing.T) {
	retireStarted := make(chan struct{}, 1)
	releaseRetire := make(chan struct{})
	var retired atomic.Int32
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			retireStarted <- struct{}{}
			<-releaseRetire
			retired.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The relay's request dies without a response.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(releaseRetire) })
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, hung.URL),
		pooledNode(2, healthy.server.URL),
	}, "ffmpeg")
	// The pool already lists the node as unhealthy, so a transport error
	// counts as unreachable.
	f.planner.MarkTranscodeNodeUnreachable(hung.URL)
	stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	store := newSharedRecipeStore(*stored)
	f.handler.NodeRecipeStore = store

	rr := httptest.NewRecorder()
	f.handler.HandleGetTranscodeSegment(rr, playbackTestRequest(http.MethodGet,
		"/api/v2/playback/transcode/"+f.session.ID+"/segment/seg_00005.ts", nil,
		map[string]string{"session_id": f.session.ID, "name": "seg_00005.ts"}))
	if rr.Code != http.StatusOK || rr.Body.String() != "moved:seg_00005.ts" {
		t.Fatalf("status = %d, body = %q", rr.Code, rr.Body.String())
	}
	<-retireStarted
	card, ok := store.Get(context.Background(), rehomeTestTransport)
	if !ok || card.TranscodeNodeURL != healthy.server.URL || card.RoutingExecutionNodeID != 2 {
		t.Fatalf("stored recipe while the retire hangs = %+v (present %v), want one naming node 2", card, ok)
	}
	if got := retired.Load(); got != 0 {
		t.Fatalf("retire finished %d times before the check, want it still hanging", got)
	}
}

// TestConnectFailureIgnoresLocalSocketExhaustion pins that a dial this host
// could not attempt does not condemn the node.
func TestConnectFailureIgnoresLocalSocketExhaustion(t *testing.T) {
	local := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", syscall.EMFILE)}
	if isConnectFailure(local) {
		t.Fatal("a dial that ran out of file descriptors counted as a dead node")
	}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	if !isConnectFailure(refused) {
		t.Fatal("a refused connection did not count as a dead node")
	}
}

// TestRelayMoveEndsOnSourceToneMapRefusal pins that a tone-map refusal about
// the source file itself ends the move with the documented terminal 422,
// instead of trying every executor and answering a retryable 502.
func TestRelayMoveEndsOnSourceToneMapRefusal(t *testing.T) {
	var starts atomic.Int32
	refusing := func() *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			starts.Add(1)
			w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, transcodenode.ToneMapSourceRevisionChangedCode)
			http.Error(w, "source changed", http.StatusUnprocessableEntity)
		}))
		t.Cleanup(server.Close)
		return server
	}
	first, second := refusing(), refusing()
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, first.URL),
		pooledNode(3, second.URL),
	}, "ffmpeg")
	card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	card.ToneMapMode = tonemap.ModeSoftware
	card.ToneMapSourceKind = tonemap.SourcePQ
	f.token = f.handler.signSessionToken(*card, false)
	for _, url := range []string{first.URL, second.URL} {
		f.handler.v3NodeCapabilitiesMu.Lock()
		if f.handler.v3NodeCapabilities == nil {
			f.handler.v3NodeCapabilities = map[v3NodeCapabilityKey]v3NodeCapabilityCache{}
		}
		f.handler.v3NodeCapabilities[transcodeCapabilityKey(url)] = v3NodeCapabilityCache{
			toneMapCapabilities: tonemap.ProbeResult{Capabilities: tonemap.Capabilities{{
				Mode: tonemap.ModeSoftware, Backend: "none", Filter: "tonemap", SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
			}}},
			expiresAt: time.Now().Add(time.Hour),
		}
		f.handler.v3NodeCapabilitiesMu.Unlock()
	}

	rr := f.segment("seg_00003.ts")
	if rr.Code != http.StatusUnprocessableEntity || rr.Header().Get(transcodenode.ToneMapExecutionErrorHeader) != transcodenode.ToneMapSourceRevisionChangedCode {
		t.Fatalf("status = %d, tone-map error %q; want 422 %s", rr.Code, rr.Header().Get(transcodenode.ToneMapExecutionErrorHeader), transcodenode.ToneMapSourceRevisionChangedCode)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want the move to stop after the first refusal", got)
	}
}

// TestMovedRecipeWriteRequiresTheLiveRoute pins the guard on the stored
// recipe write a move makes after it commits: once the session has stopped or
// left the route, the stop or replan deleted the recipe, and writing it back
// would let a buffered request rebuild an ended transport after a node
// restart.
func TestMovedRecipeWriteRequiresTheLiveRoute(t *testing.T) {
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, healthy.server.URL)}, "ffmpeg")
	stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	store := &sharedRecipeStore{cards: map[string]playback.RecipeCard{}}
	f.handler.NodeRecipeStore = store
	live := playback.TranscodeRoute{NodeURL: f.deadURL, TransportID: rehomeTestTransport}

	f.handler.putNodeRecipeIfRouteV3(context.Background(), f.session.ID, playback.TranscodeRoute{NodeURL: "http://elsewhere:8080", TransportID: rehomeTestTransport}, *stored)
	if _, ok := store.Get(context.Background(), rehomeTestTransport); ok {
		t.Fatal("wrote the recipe for a route the session no longer runs")
	}
	f.handler.putNodeRecipeIfRouteV3(context.Background(), f.session.ID, live, *stored)
	if _, ok := store.Get(context.Background(), rehomeTestTransport); !ok {
		t.Fatal("did not write the recipe for the live route")
	}

	if _, err := f.handler.stopPlaybackSessionWithResult(context.Background(), f.session, PlaybackEndStopped, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, ok := store.Get(context.Background(), rehomeTestTransport); ok {
		t.Fatal("the stop left the stored recipe in place")
	}
	f.handler.putNodeRecipeIfRouteV3(context.Background(), f.session.ID, live, *stored)
	if _, ok := store.Get(context.Background(), rehomeTestTransport); ok {
		t.Fatal("wrote the recipe back after the session stopped")
	}
}

// sharedStopMarkers stands in for the deny markers every replica shares
// (Redis in production). afterRead, when set, runs once each read has been
// answered, with the read's number. failRead, when set, fails the read with
// that number.
type sharedStopMarkers struct {
	mu        sync.Mutex
	stopped   map[string]bool
	afterRead func(read int)
	failRead  int
	reads     int
}

func useSharedStopMarkers(t *testing.T) *sharedStopMarkers {
	t.Helper()
	markers := &sharedStopMarkers{stopped: map[string]bool{}}
	previous := readStopMarkerV3.Load()
	reader := stopMarkerReaderV3(func(_ context.Context, _ *playback.StreamDeny, sessionID string) (bool, error) {
		markers.mu.Lock()
		markers.reads++
		read, hook, stopped := markers.reads, markers.afterRead, markers.stopped[sessionID]
		failed := markers.failRead != 0 && read == markers.failRead
		markers.mu.Unlock()
		if hook != nil {
			hook(read)
		}
		if failed {
			return false, errors.New("redis: i/o timeout")
		}
		return stopped, nil
	})
	readStopMarkerV3.Store(&reader)
	t.Cleanup(func() { readStopMarkerV3.Store(previous) })
	return markers
}

func (m *sharedStopMarkers) stop(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped[sessionID] = true
}

// TestMovedRecipeWriteUndoesItselfWhenAStopLandsMidWrite covers the stop on
// another replica landing after this replica read the marker and before it
// wrote: that stop's delete has already run, so the write re-reads the marker
// and removes the card itself.
func TestMovedRecipeWriteUndoesItselfWhenAStopLandsMidWrite(t *testing.T) {
	healthy := newFakeRehomeNode(t, false)
	f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, healthy.server.URL)}, "ffmpeg")
	stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	store := &sharedRecipeStore{cards: map[string]playback.RecipeCard{}}
	f.handler.NodeRecipeStore = store
	markers := useSharedStopMarkers(t)
	markers.afterRead = func(read int) {
		if read == 1 {
			// The other replica's stop runs right after the first read.
			markers.stop(f.session.ID)
			_ = store.Delete(context.Background(), rehomeTestTransport)
		}
	}
	live := playback.TranscodeRoute{NodeURL: f.deadURL, TransportID: rehomeTestTransport}
	f.handler.putNodeRecipeIfRouteV3(context.Background(), f.session.ID, live, *stored)
	if card, ok := store.Get(context.Background(), rehomeTestTransport); ok {
		t.Fatalf("a write racing a stop elsewhere left the card: %+v", card)
	}
}

// TestMovedRecipeWriteSurvivesAnUnreadableMarker pins the two reads around a
// moved-card write. A marker that cannot be read before the write skips it; one
// that cannot be read after it keeps the card, because deleting it would cost a
// live session its restart recovery without any stop having happened.
func TestMovedRecipeWriteSurvivesAnUnreadableMarker(t *testing.T) {
	for _, tc := range []struct {
		failRead int
		wantCard bool
	}{
		{failRead: 1, wantCard: false},
		{failRead: 2, wantCard: true},
	} {
		healthy := newFakeRehomeNode(t, false)
		f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, healthy.server.URL)}, "ffmpeg")
		stored, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
		store := &sharedRecipeStore{cards: map[string]playback.RecipeCard{}}
		f.handler.NodeRecipeStore = store
		markers := useSharedStopMarkers(t)
		markers.failRead = tc.failRead
		live := playback.TranscodeRoute{NodeURL: f.deadURL, TransportID: rehomeTestTransport}
		f.handler.putNodeRecipeIfRouteV3(context.Background(), f.session.ID, live, *stored)
		if _, ok := store.Get(context.Background(), rehomeTestTransport); ok != tc.wantCard {
			t.Fatalf("read %d unreadable: card stored = %v, want %v", tc.failRead, ok, tc.wantCard)
		}
	}
}

// A moved transport keeps its subtitle rendition: node selection must admit
// only nodes that emit one, and the start request asks the new node for it.
func TestRelayMoveKeepsTheSubtitleRendition(t *testing.T) {
	card := &playback.RecipeCard{SubtitleRendition: true, SubtitleTrackIndex: 2, SubtitleCodec: "subrip"}
	if plan := (&PlaybackHandler{}).rehomePlanV3(t.Context(), &playback.Session{ID: "session"}, card); !plan.SubtitleRendition {
		t.Fatal("rehome plan dropped the subtitle rendition, so node selection would admit nodes without it")
	}
	if req := rehomeStartRequestV3(*card, "transport", "", -1); !req.SubtitleRendition {
		t.Fatal("rehome start request dropped the subtitle rendition")
	}
}

// A moved transport keeps the client's hls_variable_substitution_v1 opt-in:
// without it the new node would write the query on every segment URI again.
func TestRelayMoveKeepsTheVariableSubstitutionOptIn(t *testing.T) {
	card := playback.RecipeCard{HLSVariableSubstitution: true}
	if req := rehomeStartRequestV3(card, "transport", "", -1); !req.HLSVariableSubstitution {
		t.Fatal("rehome start request dropped hls_variable_substitution_v1")
	}
}

// predicateEnumeratingNodePlannerV3 lists its nodes and accepts an eligibility
// predicate, the seam transcodeEligibilityV3 builds its filter for.
type predicateEnumeratingNodePlannerV3 struct{ enumeratingNodePlannerV3 }

func (predicateEnumeratingNodePlannerV3) PlanSessionWith(string, string, bool, int, func(*nodepool.Node) bool) nodepool.Plan {
	return nodepool.Plan{}
}

// A moved rendition whose attempt plan is no longer recorded still finds a
// node that emits renditions: with no plan there are no transformations to
// require, as at that session's own start.
func TestRelayMoveWithoutARecordedPlanAdmitsRenditionNodes(t *testing.T) {
	node := func(features ...string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{TransportFeatures: features})
		}))
		t.Cleanup(server.Close)
		return server
	}
	capable := node(playback.TransportFeatureHLSSubtitleRenditionV1)
	older := node()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.NodePlanner = predicateEnumeratingNodePlannerV3{enumeratingNodePlannerV3{urls: []string{capable.URL, older.URL}}}

	card := &playback.RecipeCard{SubtitleRendition: true, SubtitleTrackIndex: 2, SubtitleCodec: "subrip"}
	plan := handler.rehomePlanV3(t.Context(), &playback.Session{ID: "session"}, card)
	if plan.Plan != nil || !plan.SubtitleRendition {
		t.Fatalf("rehome plan = %+v, want no recorded plan with the rendition kept", plan)
	}
	eligible := handler.transcodeEligibilityV3(t.Context(), plan, nil)
	if eligible == nil || !eligible(&nodepool.Node{URL: capable.URL}) {
		t.Fatal("the rendition-capable node was rejected")
	}
	if eligible(&nodepool.Node{URL: older.URL}) {
		t.Fatal("a node without the rendition feature was admitted")
	}
}

// A move with a recorded plan skips the initial inventory pass. A worker
// with no verified conversion yet still needs its due Vulkan check.
func TestRelayMoveRefreshesPendingToneMapWorker(t *testing.T) {
	result := remoteHLSResultV3()
	result.ToneMapMode, result.ToneMapSourceKind = tonemap.ModeHardware, tonemap.SourcePQ
	pending := v3NodeCapabilityCache{
		transformations: result.Plan.Transformations, expiresAt: time.Now().Add(time.Minute), toneMapRetryAt: time.Now(),
	}
	pending.toneMapCapabilities.MarkVulkanTimeout(tonemap.SourcePQ)
	result.Plan.Transformations = append(result.Plan.Transformations, playback.TransformationV3{
		Name: playback.TransformationHDRToSDRToneMapV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
	})
	verified := tonemap.Capabilities{{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendVAAPI, Filter: tonemap.HardwareFilterLibplacebo, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}}
	release := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: result.Plan.Transformations, ToneMapCapabilities: verified})
	}))
	defer worker.Close()
	ready := pooledNode(1, "http://ready.test")
	retrying := pooledNode(2, worker.URL)
	h := newKeyedPlaybackHandler(nil)
	h.NodePlanner = predicateEnumeratingNodePlannerV3{enumeratingNodePlannerV3{urls: []string{ready.URL, worker.URL}}}
	h.v3NodeCapabilities = map[v3NodeCapabilityKey]v3NodeCapabilityCache{
		transcodeCapabilityKey(worker.URL): pending,
		transcodeCapabilityKey(ready.URL): {
			transformations: result.Plan.Transformations, toneMapCapabilities: tonemap.ProbeResult{Capabilities: verified}, expiresAt: pending.expiresAt,
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	eligible := h.transcodeEligibilityV3(ctx, result, nil)
	close(release)
	if ctx.Err() != nil || !eligible(ready) || eligible(retrying) {
		t.Fatal("the move must immediately admit only the verified worker")
	}
	waitForCondition(t, func() bool {
		return h.transcodeEligibilityV3(t.Context(), result, nil)(retrying)
	}, "the recovered worker stayed ineligible after its Vulkan retry was due")
}

func TestRelayMovePreservesMandatoryAudio(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			node := newFakeRehomeNode(t, false)
			node.legacyAudio = legacy
			f := newRehomeFixture(t, []*nodepool.Node{pooledNode(1, unreachableNodeURL(t)), pooledNode(2, node.server.URL)}, "missing-test-ffmpeg")
			card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
			if card == nil {
				t.Fatal("fixture stream token did not contain a recipe")
			}
			card.RequireAudioTrack, card.AudioTrackIndex = true, 1
			f.token = f.handler.signSessionToken(*card, false)
			response := f.segment("seg_00003.ts")
			if !node.lastStart().RequireAudioTrack {
				t.Fatal("rehome discarded mandatory audio selection")
			}
			if legacy {
				if response.Code == http.StatusOK {
					t.Fatalf("unconfirmed rehome status=%d", response.Code)
				}
				// A tokenless session's rollback sends the stop without waiting for it.
				waitForCondition(t, func() bool { return node.stops.Load() > 0 }, "unconfirmed rehome never stopped the new transcode")
				return
			}
			if response.Code != http.StatusOK {
				t.Fatalf("confirmed rehome status=%d: %s", response.Code, response.Body.String())
			}
		})
	}
}

// TestRelayMoveRollbackReleasesOnlyItsOwnStart pins that a move's rollback
// names the start it sent. The release runs in the background, and by the time
// it reaches the node another API server's move may have started the same
// transport there; the node ends only the start the release names.
func TestRelayMoveRollbackReleasesOnlyItsOwnStart(t *testing.T) {
	startIDs := make(chan string, 1)
	released := make(chan string, 1)
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			released <- r.URL.Query().Get("start_id")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		startID, _ := body["start_id"].(string)
		startIDs <- startID
		http.Error(w, "no capacity", http.StatusServiceUnavailable)
	}))
	t.Cleanup(refusing.Close)
	f := newRehomeFixture(t, []*nodepool.Node{
		pooledNode(1, unreachableNodeURL(t)),
		pooledNode(2, refusing.URL),
	}, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}

	if rr := f.segment("seg_00005.ts"); rr.Code == http.StatusOK {
		t.Fatalf("status = %d; want the refusing candidate to fail the move", rr.Code)
	}
	startID := <-startIDs
	if startID == "" {
		t.Fatal("the move's start named no start id")
	}
	select {
	case got := <-released:
		if got != startID {
			t.Fatalf("rollback release start_id = %q, want the start's %q", got, startID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refused start was never released")
	}
}

// A move waits for a stop marker that Redis is slow to return, longer than a
// segment request does: a move committed past a stop starts a job on the new
// node that only its idle limit ends.
func TestMoveWaitsForASlowStopMarker(t *testing.T) {
	mr := miniredis.RunT(t)
	if err := mr.Set(playback.StreamDenyKey("session"), "deny"); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	mr.Server().SetPreHook(func(*server.Peer, string, ...string) bool {
		once.Do(func() { <-time.After(1500 * time.Millisecond) })
		return false
	})
	h := &PlaybackHandler{StreamDeny: playback.NewStreamDeny(client)}
	if !h.moveDeniedV3(t.Context(), "session", "transport") {
		t.Fatal("a move went ahead past a stop marker Redis was slow to return")
	}
	mr.SetError("redis down")
	if !h.moveDeniedV3(t.Context(), "session", "transport") {
		t.Fatal("a failed read of the transport's marker hid the session's known stop")
	}
}

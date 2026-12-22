package abs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

var _ moveGenRecipeStore = (*noderecipe.Store)(nil)

// With transcode nodes, a transcoded session's stream runs on a node that
// runs audiobook streams, never on one that predates them: the /play starts
// it there with every part of the book, stores the card the node rebuilds it
// from, and every segment is relayed from the node. Closing the session stops
// the stream there for good.
func TestABSHLSStreamRunsOnATranscodeNode(t *testing.T) {
	old := newFakeNode(t, 1, false, true)
	current := newFakeNode(t, 2, true, true)
	fx, _, recipes := newHLSNodeFixture(t, old, current)
	sessions := playback.NewSessionManager(0, 0)
	fx.h.deps.NativeSessions = sessions

	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	if len(fx.startedOpts()) != 0 || len(old.startRequests()) != 0 {
		t.Fatal("the stream ran on this server or on the node that predates audiobook streams")
	}
	starts := current.startRequests()
	if len(starts) != 1 {
		t.Fatalf("%d starts on the node, want 1", len(starts))
	}
	want := []transcodenode.AudiobookStartFile{{MediaFileID: 1, DurationSeconds: 9}, {MediaFileID: 2, DurationSeconds: 6}}
	if got := starts[0]; got.SessionID != hlsTransportID(sid) || got.PlaybackSessionID != sid || !slices.Equal(got.AudiobookFiles, want) ||
		got.HWAccel != playback.HWAccelNone || got.TargetCodecAudio != "aac" || got.SegmentDuration != 6 {
		t.Fatalf("start = %+v", got)
	}
	if got := fx.store.executors[sid]; !got.SameNode(current.executor()) {
		t.Fatalf("the row names %+v, want node 2", got)
	}
	card, ok, err := recipes.Lookup(t.Context(), hlsTransportID(sid))
	if err != nil || !ok || !card.IsAudiobookHLSRecipe() || card.RoutingExecutionNodeID != 2 ||
		len(card.AudiobookFiles) != 2 || card.AudiobookFiles[1].Path != "/books/opus/part2.opus" {
		t.Fatalf("stored card = %+v %v %v", card, ok, err)
	}

	before, err := sessions.GetSession(sid)
	if err != nil {
		t.Fatal(err)
	}
	status, header, body := fx.get(t, "/hls/"+sid+"/output-1.ts")
	after, err := sessions.GetSession(sid)
	if err != nil || !after.LastPlaybackAt.After(before.LastPlaybackAt) {
		t.Fatalf("relayed segment did not advance playback: %v", err)
	}
	if status != http.StatusOK || body != "node 2 seg_00001.ts" || header.Get("Content-Type") != hlsSegmentMimeType ||
		header.Get("Cache-Control") != "private, no-store" ||
		header.Get("CDN-Cache-Control") != "no-store" ||
		header.Get("Surrogate-Control") != "no-store" ||
		header.Get(transcodeproxy.GenerationHeader) != "" {
		t.Fatalf("segment = %d %v %q", status, header, body)
	}
	waitFor(t, "the node to be told the segment reached the client", func() bool { return current.acked() == 1 })

	if rec := dispatchABSWithParams(http.MethodPost, "/api/session/"+sid+"/close", map[string]string{"sid": sid},
		nil, "7", "p-1", fx.h.handleSessionClose); rec.Code != http.StatusOK {
		t.Fatalf("close = %d", rec.Code)
	}
	if stops := current.stopQueries(); len(stops) != 1 || stops[0] != "" {
		t.Fatalf("stops = %q, want one fenced stop", stops)
	}
	if _, ok, _ := recipes.Lookup(t.Context(), hlsTransportID(sid)); ok {
		t.Fatal("the closed session's card can still rebuild its stream")
	}
}

// A node that cannot be reached loses the session's stream to another node
// at the next segment, and a node that drains loses it as well, here to this
// server once no node is left. Each move rewrites the row and the card, and
// the request is served from the new executor.
func TestABSHLSStreamMovesOffANodeThatCannotServeIt(t *testing.T) {
	first := newFakeNode(t, 1, true, true)
	second := newFakeNode(t, 2, true, true)
	fx, planner, recipes := newHLSNodeFixture(t, first, second)

	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	if got := fx.store.executors[sid]; !got.SameNode(first.executor()) {
		t.Fatalf("placed on %+v, want node 1", got)
	}
	first.server.Close()
	if status, _, body := fx.get(t, "/hls/"+sid+"/output-1.ts"); status != http.StatusOK || body != "node 2 seg_00001.ts" {
		t.Fatalf("segment after node 1 died = %d %q", status, body)
	}
	if got := fx.store.executors[sid]; !got.SameNode(second.executor()) {
		t.Fatalf("the row names %+v after the move, want node 2", got)
	}
	if card, ok, _ := recipes.Lookup(t.Context(), hlsTransportID(sid)); !ok || card.RoutingExecutionNodeID != 2 || card.TranscodeNodeURL != second.server.URL {
		t.Fatalf("card after the move = %+v %v", card, ok)
	}

	planner.update(2, func(n *nodepool.Node) { n.DrainRequested = true })
	// This server's stand-in transcode writes nothing; the segment is there.
	if err := os.MkdirAll(filepath.Join(fx.transcodeDir, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.transcodeDir, sid, "seg_00002.ts"), []byte("local two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, _, body := fx.get(t, "/hls/"+sid+"/output-2.ts"); status != http.StatusOK || body != "local two" {
		t.Fatalf("segment while node 2 drains = %d %q", status, body)
	}
	if got := fx.store.executors[sid]; got.Remote() {
		t.Fatalf("the row names %+v, want this server once node 2 drains", got)
	}
	if started := fx.startedOpts(); len(started) != 1 || started[0].StartSegmentNumber != 2 {
		t.Fatalf("local transcodes = %+v, want one from segment 2", started)
	}
	if _, ok, _ := recipes.Lookup(t.Context(), hlsTransportID(sid)); ok {
		t.Fatal("a card still names the node the stream left")
	}
	waitFor(t, "node 2 to release the stream", func() bool { return slices.Contains(second.stopQueries(), "fence=0") })
}

// A node that advertises audiobook streams but does not confirm the book's
// parts in its answer did not run them: the job is stopped there, and the
// stream runs elsewhere, here on this server.
func TestABSHLSNodeThatIgnoresTheBookIsStopped(t *testing.T) {
	node := newFakeNode(t, 1, true, false)
	fx, _, _ := newHLSNodeFixture(t, node)

	session := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)
	sid, _ := session["id"].(string)
	if session["playMethod"] != float64(PlayMethodTranscode) || fx.store.executors[sid].Remote() || len(fx.startedOpts()) != 1 {
		t.Fatalf("playMethod %v on %+v with %d local transcodes", session["playMethod"], fx.store.executors[sid], len(fx.startedOpts()))
	}
	if stops := node.stopQueries(); len(stops) != 1 || stops[0] != "" {
		t.Fatalf("stops = %q, want the unconfirmed job stopped", stops)
	}
}

func newHLSNodeFixture(t *testing.T, nodes ...*fakeNode) (*hlsFixture, *fakeNodePlanner, *noderecipe.Store) {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(1)
	if err != nil {
		t.Fatal(err)
	}
	planner := &fakeNodePlanner{}
	for _, node := range nodes {
		planner.nodes = append(planner.nodes, node.node())
	}
	recipes := noderecipe.NewStore(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}), 0)
	fx := newHLSFixtureWith(t, nil, 9, 6, &HLSNodes{Planner: planner, Keys: nodeauthtest.NodeKey(key), Recipes: recipes})
	return fx, planner, recipes
}

// fakeNode is a transcode node that records what the core asks of it and
// answers a segment with its own name and the segment's.
type fakeNode struct {
	id       int
	features bool // advertises audiobook streams
	confirm  bool // confirms a start's audiobook files
	server   *httptest.Server

	mu     sync.Mutex
	starts []transcodenode.TranscodeStartRequest
	stops  []string
	acks   int
}

func newFakeNode(t *testing.T, id int, features, confirm bool) *fakeNode {
	t.Helper()
	n := &fakeNode{id: id, features: features, confirm: confirm}
	r := chi.NewRouter()
	r.Post("/transcode/start", func(w http.ResponseWriter, r *http.Request) {
		var req transcodenode.TranscodeStartRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n.mu.Lock()
		n.starts = append(n.starts, req)
		n.mu.Unlock()
		resp := transcodenode.TranscodeStartResponse{SessionID: req.SessionID, Status: "started"}
		if n.confirm {
			resp.AudiobookFiles = len(req.AudiobookFiles)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(resp)
	})
	r.Delete("/transcode/{sid}", func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.stops = append(n.stops, r.URL.RawQuery)
		n.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	r.Get("/transcode/{sid}/segment/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(transcodeproxy.RequestHeader) == "1" {
			w.Header().Set(transcodeproxy.GenerationHeader, "generation-1")
		}
		w.Header().Set("Cache-Control", "no-store, max-age=0")
		_, _ = w.Write([]byte("node " + string(rune('0'+n.id)) + " " + chi.URLParam(r, "name")))
	})
	r.Post("/transcode/{sid}/segment/{name}/downloaded", func(w http.ResponseWriter, _ *http.Request) {
		n.mu.Lock()
		n.acks++
		n.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	n.server = httptest.NewServer(r)
	t.Cleanup(n.server.Close)
	return n
}

func (n *fakeNode) node() *nodepool.Node {
	report := `{"transport_features":[]}`
	if n.features {
		report = `{"transport_features":["` + playback.TransportFeatureAudiobookHLSV1 + `"]}`
	}
	return &nodepool.Node{ID: n.id, Type: nodepool.NodeTypeTranscode, URL: n.server.URL, Enabled: true, Healthy: true,
		Capabilities: json.RawMessage(report)}
}

func (n *fakeNode) executor() HLSExecutor { return HLSExecutor{NodeID: n.id, NodeURL: n.server.URL} }

func (n *fakeNode) startRequests() []transcodenode.TranscodeStartRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.starts)
}

func (n *fakeNode) stopQueries() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.stops)
}

func (n *fakeNode) acked() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.acks
}

// fakeNodePlanner places a session on the first node in its list that takes
// new work and is eligible, and marks a node it is told is unreachable
// unhealthy.
type fakeNodePlanner struct {
	mu    sync.Mutex
	nodes []*nodepool.Node
}

func (p *fakeNodePlanner) PlanSession(string, string, bool, int) nodepool.Plan {
	return nodepool.Plan{}
}

func (p *fakeNodePlanner) PlanRoute(req nodepool.RouteRequest) nodepool.Plan {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !req.NeedsTranscode || req.NeedsProxy {
		return nodepool.Plan{}
	}
	for _, n := range p.nodes {
		if n.TakesNewWork() && (req.TranscodeEligible == nil || req.TranscodeEligible(n)) {
			copied := *n
			return nodepool.Plan{TranscodeNode: &copied}
		}
	}
	return nodepool.Plan{}
}

func (p *fakeNodePlanner) TranscodeNodeByURL(nodeURL string) (*nodepool.Node, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.nodes {
		if nodepool.NormalizeNodeURL(n.URL) == nodepool.NormalizeNodeURL(nodeURL) {
			copied := *n
			return &copied, true
		}
	}
	return nil, false
}

func (p *fakeNodePlanner) MarkTranscodeNodeUnreachable(nodeURL string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.nodes {
		if nodepool.NormalizeNodeURL(n.URL) == nodepool.NormalizeNodeURL(nodeURL) {
			n.Healthy = false
			return true
		}
	}
	return false
}

func (p *fakeNodePlanner) update(id int, change func(*nodepool.Node)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.nodes {
		if n.ID == id {
			change(n)
		}
	}
}

// waitFor waits for cond, which observes state another goroutine changes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls what a background relay or release changes
	}
}

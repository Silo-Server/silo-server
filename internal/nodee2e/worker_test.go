package nodee2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// worker is the transcode node's listener and the process behind it. The
// listener outlives a restart, so the node keeps its address, as a node
// restarted on its host does.
type worker struct {
	// id is the node's stream_nodes row and key its node key.
	id      int
	key     string
	http    *httptest.Server
	handler atomic.Pointer[http.Handler]

	mu      sync.Mutex
	process *workerProcess
	// answered is every request the node answered: its method, path and
	// status.
	answered []workerAnswer
}

// workerAnswer is one request the transcode node answered.
type workerAnswer struct {
	method, path string
	status       int
}

// statusWriter keeps the status a handler answers with.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p) //nolint:wrapcheck // a pass-through writer
}

func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// answers lists the statuses the node answered method on paths ending in
// suffix with.
func (w *worker) answers(method, suffix string) []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	var statuses []int
	for _, answer := range w.answered {
		if answer.method == method && strings.HasSuffix(answer.path, suffix) {
			statuses = append(statuses, answer.status)
		}
	}
	return statuses
}

// workerProcess is one run of the node, wired as runTranscodeNode wires it.
type workerProcess struct {
	client *nodecontrol.Client
	remote *nodeconfig.Remote
	opener *nodesource.Opener
	server *transcodenode.Server
}

func newWorkerListener(t *testing.T) *worker {
	t.Helper()
	w := &worker{}
	w.http = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h := w.handler.Load()
		if h == nil {
			http.Error(rw, "node starting", http.StatusServiceUnavailable)
			return
		}
		recorded := &statusWriter{ResponseWriter: rw}
		(*h).ServeHTTP(recorded, r)
		w.mu.Lock()
		w.answered = append(w.answered, workerAnswer{method: r.Method, path: r.URL.Path, status: recorded.status})
		w.mu.Unlock()
	}))
	t.Cleanup(func() {
		w.http.Close()
		w.stop()
	})
	return w
}

func (w *worker) url() string { return w.http.URL }

func (w *worker) stop() {
	w.mu.Lock()
	process := w.process
	w.process = nil
	w.mu.Unlock()
	w.handler.Store(nil)
	if process == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = process.server.Shutdown(ctx)
	_ = process.opener.Close()
}

// addWorker adds a transcode node to the cluster: its listener, its row and
// key, and a first process.
func (c *cluster) addWorker(t *testing.T, id int) *worker {
	t.Helper()
	w := newWorkerListener(t)
	w.id = id
	// The node's address is known before its row is written, so its
	// listener starts first and serves whichever process runs now.
	w.key = c.nodes.add(t, nodepool.Node{ID: id, Name: "gpu-" + strconv.Itoa(id), Type: nodepool.NodeTypeTranscode, URL: w.url(), Enabled: true, SourceAccess: nodepool.SourceAccessLocal})
	c.workers[id] = w
	c.runWorker(t, w)
	return w
}

// restartWorker restarts the cluster's first transcode node.
func (c *cluster) restartWorker(t *testing.T) {
	t.Helper()
	c.runWorker(t, c.worker)
}

// runWorker stops transcode node w, if it runs, and starts a new process at
// the same address: it reads its configuration from the core again and
// holds none of the previous process's sessions.
func (c *cluster) runWorker(t *testing.T, w *worker) {
	t.Helper()
	w.stop()
	client, err := nodecontrol.NewClient(c.replicas[0].http.URL, w.key)
	if err != nil {
		t.Fatal(err)
	}
	remote := nodeconfig.NewRemote(client, ":0")
	client.SetOnUnauthorized(remote.ReportUnauthorized)
	if err := remote.Load(t.Context()); err != nil {
		t.Fatalf("worker configuration: %v", err)
	}
	opener := nodesource.NewOpener(client.OpenSource, slog.New(slog.DiscardHandler))
	opener.EnableCoreAccess(nodesource.CoreAccess{Fetch: client.ReadSource})
	opener.SetAccess(remote.Access)
	server := transcodenode.NewServer(remote, nodesessions.NewLocalTracker())
	server.SetNodeKey(w.key)
	server.SetCore(client)
	server.SetSourceOpener(opener)
	server.SetKeyRejected(remote.KeyRejected)
	handler := server.Handler()
	w.mu.Lock()
	w.process = &workerProcess{client: client, remote: remote, opener: opener, server: server}
	w.mu.Unlock()
	w.handler.Store(&handler)
	// The core's health sweep stores the node's capability report, which is
	// where it reads that the node accepts relay permits.
	c.sweepCapabilities(t, w.id, w.url(), w.key)
}

// running reports whether a process serves the node's address.
func (w *worker) running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.process != nil
}

// startTranscode has the core start an HLS transcode of the library file
// on the worker under transport id transportID, as the core's playback
// API does: a signed start carrying a source grant naming the worker.
func (c *cluster) startTranscode(t *testing.T, transportID, playbackSessionID string) {
	t.Helper()
	if err := c.startTranscodeOn(t.Context(), c.worker, transportID, playbackSessionID); err != nil {
		t.Fatal(err)
	}
}

// startTranscodeOn is startTranscode on transcode node w. It reports a
// failure instead of ending the test, for the mover, which runs on a
// request's goroutine.
func (c *cluster) startTranscodeOn(ctx context.Context, w *worker, transportID, playbackSessionID string) error {
	grant, err := c.sourceGrants.ForFile(ctx, w.id, mediaFile(c.media))
	if err != nil {
		return err
	}
	body, err := json.Marshal(transcodenode.TranscodeStartRequest{
		SessionID: transportID, PlaybackSessionID: playbackSessionID, UserID: userID, ProfileID: profileID,
		MediaFileID: mediaFileID, InputPath: c.media, SourceGrant: grant,
		SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url()+"/transcode/start", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := nodeauth.SignWith(req, nodeauth.TargetTranscode, w.url(), nodeauthtest.NodeKey(w.key)); err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("start %s on node %d = %d", transportID, w.id, resp.StatusCode)
	}
	return nil
}

// mover is the core side that answers a transcode move request, which on a
// real core is the playback API (jellycompat's HandleTranscodeMoveRequest):
// it starts the transport on a transcode node the request does not name as
// failed and rewrites the transport's stored recipe for that node, which is
// the record relay-permits follows. It is the event bus the core's move
// follower publishes on.
type mover struct {
	c     *cluster
	mu    sync.Mutex
	moved []noderecipe.MoveRequest
}

func (m *mover) requests() []noderecipe.MoveRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]noderecipe.MoveRequest(nil), m.moved...)
}

func (m *mover) Publish(ctx context.Context, channel string, event cache.Event) error {
	request, ok := noderecipe.DecodeMoveRequest(event.Payload)
	if channel != cache.ChannelTranscodeMove || event.Type != cache.EventTranscodeMoveRequested || !ok {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	card, found, err := m.c.recipes.Lookup(ctx, request.TransportID)
	if err != nil || !found || card == nil || !noderecipe.SameNode(card.TranscodeNodeURL, request.NodeURL) {
		// Already moved, or nothing to move.
		return err
	}
	failed := append([]string{request.NodeURL}, request.FailedNodes...)
	for _, id := range slices.Sorted(maps.Keys(m.c.workers)) {
		w := m.c.workers[id]
		if !w.running() || slices.ContainsFunc(failed, func(node string) bool { return noderecipe.SameNode(node, w.url()) }) {
			continue
		}
		if err := m.c.startTranscodeOn(ctx, w, request.TransportID, card.SessionID); err != nil {
			return err
		}
		card.TranscodeNodeURL, card.RoutingExecutionNodeID = w.url(), w.id
		m.moved = append(m.moved, request)
		return m.c.recipes.Put(ctx, request.TransportID, *card)
	}
	return nil
}

package nodee2e

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// worker is the transcode node's listener and the process behind it. The
// listener outlives a restart, so the node keeps its address, as a node
// restarted on its host does.
type worker struct {
	http    *httptest.Server
	handler atomic.Pointer[http.Handler]

	mu      sync.Mutex
	process *workerProcess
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
		(*h).ServeHTTP(rw, r)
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

// restartWorker stops the transcode node, if it runs, and starts a new
// process at the same address: it reads its configuration from the core
// again and holds none of the previous process's sessions.
func (c *cluster) restartWorker(t *testing.T) {
	t.Helper()
	c.worker.stop()
	client, err := nodecontrol.NewClient(c.replicas[0].http.URL, c.workerKey)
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
	server.SetNodeKey(c.workerKey)
	server.SetCore(client)
	server.SetSourceOpener(opener)
	server.SetKeyRejected(remote.KeyRejected)
	handler := server.Handler()
	c.worker.mu.Lock()
	c.worker.process = &workerProcess{client: client, remote: remote, opener: opener, server: server}
	c.worker.mu.Unlock()
	c.worker.handler.Store(&handler)
}

// startTranscode has the core start an HLS transcode of the library file
// on the worker under transport id transportID, as the core's playback
// API does: a signed start carrying a source grant naming the worker.
func (c *cluster) startTranscode(t *testing.T, transportID, playbackSessionID string) {
	t.Helper()
	grant, err := c.sourceGrants.ForFile(t.Context(), workerID, mediaFile(c.media))
	if err != nil {
		t.Fatal(err)
	}
	start := transcodenode.TranscodeStartRequest{
		SessionID: transportID, PlaybackSessionID: playbackSessionID, UserID: userID, ProfileID: profileID,
		MediaFileID: mediaFileID, InputPath: c.media, SourceGrant: grant,
		SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
	}
	req := newRequest(t, http.MethodPost, c.worker.url()+"/transcode/start", mustJSON(t, start))
	req.Header.Set("Content-Type", "application/json")
	nodeauthtest.Sign(t, req, c.workerKey)
	if status, _, body := do(t, req); status != http.StatusAccepted && status != http.StatusOK {
		t.Fatalf("start %s on the worker = %d %s", transportID, status, body)
	}
}

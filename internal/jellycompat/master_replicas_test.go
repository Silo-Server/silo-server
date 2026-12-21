package jellycompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// Two API processes have independent managers, reservations and routing
// caches. Only the durable negotiation and the worker are shared.
func TestMasterManifestAcrossAPIs(t *testing.T) {
	for _, action := range []string{"pending start", "stale cache", "switch audio twice", "stop during start", "late failure", "late teardown"} {
		t.Run(action, func(t *testing.T) {
			pool := newCompatTestPool(t)
			cards := &stubRecipeNodeStore{}
			worker := newHeldReplicaWorker(t, action)
			defer worker.release()
			replica := func() *PlaybackHandler {
				h, _, _ := newRemoteTranscodeHandler(t, "", cards)
				mgr := playback.NewSessionManager(0, 0)
				h.sessionMgr = mgr
				h.tm.Sessions = mgr
				h.playbackStore = NewDurableCompatPlaybackStore(pool, time.Hour, nil)
				workers := nodepooltest.NewTranscodePool()
				workers.SetNodes([]*nodepool.Node{{ID: 1, URL: worker.url, Enabled: true, Healthy: true, MaxJobs: new(1)}})
				h.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), workers)
				requireCompatWorkerRouting(h)
				return h
			}
			a, b := replica(), replica()
			play := negotiateReplicaPlay(t, action, a, b)
			id, source := play.ID, play.MediaSources[0]
			get := func(ctx context.Context, h *PlaybackHandler) int {
				viewer := &Session{Token: id, StreamAppUserID: 7, ProfileID: "profile-1"}
				req := httptest.NewRequestWithContext(context.WithValue(ctx, compatSessionKey, viewer), http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId="+id+"&MediaSourceId="+source.ID, nil)
				rr := httptest.NewRecorder()
				h.HandleMasterManifest(rr, req)
				return rr.Code
			}
			if action == "late teardown" {
				worker.release()
				a.playbackStore = switchAfterStopRead{a.playbackStore, func() {
					if code := get(t.Context(), b); code != http.StatusOK {
						t.Fatalf("switch status=%d", code)
					}
				}}
				a.teardownPlaySession(t.Context(), &play)
				if code := get(t.Context(), replica()); code != http.StatusOK || worker.starts.Load() != 1 || worker.stops.Load() != 0 {
					t.Fatalf("replacement status=%d, starts=%d, stops=%d", code, worker.starts.Load(), worker.stops.Load())
				}
				return
			}
			if action == "late failure" && get(t.Context(), a) != http.StatusOK {
				t.Fatal("could not publish route")
			}
			done := make(chan int, 1)
			go func() { done <- get(t.Context(), a) }()
			select {
			case <-worker.held:
			case status := <-done:
				t.Fatalf("first API returned %d before worker", status)
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not receive first request")
			}
			if action == "stop during start" {
				worker.checkStopDuringStart(t, a, b, id, done, cards)
				return
			}
			if action == "pending start" {
				// B's deadline expires before the worker accepts A's request.
				// It must leave A running and must never request a replacement.
				ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
				defer cancel()
				if status := get(ctx, b); status != http.StatusServiceUnavailable || ctx.Err() == nil || worker.starts.Load() != 1 {
					t.Errorf("pending reader status=%d, starts=%d", status, worker.starts.Load())
				}
			} else if status := get(t.Context(), b); status != http.StatusOK || action != "late failure" && worker.starts.Load() != 1 {
				t.Errorf("second API status=%d, starts=%d", status, worker.starts.Load())
			}
			want := http.StatusOK
			if action == "late failure" {
				want = http.StatusServiceUnavailable
			}
			if action == "switch audio twice" {
				for i, track := range []int{1, 2} {
					_, _, restarted, err := b.applyCompatAudioSelection(t.Context(), &play, source.ID, track, float64(12+i*6))
					if err != nil || !restarted {
						t.Fatalf("track %d restarted=%t err=%v", track, restarted, err)
					}
				}
				want = http.StatusServiceUnavailable
			}
			worker.release()
			if status := <-done; status != want || worker.stops.Load() != 0 {
				t.Fatalf("first API status=%d, want %d, stops=%d", status, want, worker.stops.Load())
			}
			if status := get(t.Context(), replica()); status != http.StatusOK {
				t.Fatalf("cold API status=%d", status)
			}
			worker.checkReplicaStop(t, action, a, b, &play, cards)
		})
	}
}

func negotiateReplicaPlay(t *testing.T, action string, a, b *PlaybackHandler) PlaybackSession {
	t.Helper()
	id := uuidNewString()
	source := testRemoteTranscodeSource()
	play := PlaybackSession{ID: id, CompatToken: id, RouteItemID: "item", MediaSources: []PlaybackMediaSource{source},
		UpstreamSessionID: "upstream-1", UpstreamPlayMethod: string(playback.PlayTranscode), UpstreamMediaFileID: source.FileID, ProgressPersistenceKnown: true}
	if action == "late teardown" {
		play.UpstreamPlayMethod = string(playback.PlayDirect)
	}
	negotiator := a
	if action == "stop during start" {
		// The stop reaches the server that negotiated the play before it
		// learns which upstream the other server started.
		negotiator = b
		play.UpstreamSessionID, play.UpstreamPlayMethod, play.UpstreamMediaFileID = "", "", 0
	}
	if err := negotiator.playbackStore.PutNegotiated(play); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.playbackStore.Delete(id) })
	if action == "stale cache" {
		if _, ok := b.playbackStore.Get(id); !ok {
			t.Fatal("cannot load initial play")
		}
	}
	return play
}

func (w *heldReplicaWorker) checkStopDuringStart(t *testing.T, a, b *PlaybackHandler, id string, done <-chan int, cards *stubRecipeNodeStore) {
	t.Helper()
	current, ok := a.playbackStore.Get(id)
	if !ok || current.UpstreamSessionID == "" {
		t.Fatal("missing upstream")
	}
	req := withCompatSession(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(`{"PlaySessionId":"`+id+`"}`)), id)
	rr := httptest.NewRecorder()
	b.HandleSessionPlayingStopped(rr, req)
	w.release()
	status := <-done
	_, hasCard := cards.Get(current.UpstreamSessionID)
	if rr.Code != http.StatusNoContent || status == http.StatusOK || hasCard || w.stops.Load() == 0 {
		t.Fatalf("stop=%d, late start=%d, card=%t, stops=%d", rr.Code, status, hasCard, w.stops.Load())
	}
}

// Finish switching to a transcode after the failed direct request
// reads its binding but before it can remove the play.
type switchAfterStopRead struct {
	CompatPlaybackStore
	start func()
}

func (s switchAfterStopRead) GetFinalizable(id, token string) (*PlaybackSession, bool) {
	play, ok := s.CompatPlaybackStore.GetFinalizable(id, token)
	s.start()
	return play, ok
}

type heldReplicaWorker struct {
	url           string
	held          chan struct{}
	release       func()
	starts, stops atomic.Int32
}

func newHeldReplicaWorker(t *testing.T, action string) *heldReplicaWorker {
	holdStart := action == "stop during start" || action == "pending start"
	t.Helper()
	resume := make(chan struct{})
	worker := &heldReplicaWorker{held: make(chan struct{}), release: sync.OnceFunc(func() { close(resume) })}
	var reads atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/transcode/start":
			if worker.starts.Add(1) == 1 && holdStart {
				close(worker.held)
				<-resume
			}
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{RequireAudioTrack: true})
		case strings.HasSuffix(r.URL.Path, "/master.m3u8"):
			read := reads.Add(1)
			if !holdStart && (action == "late failure" && read == 2 || action != "late failure" && read == 1) {
				close(worker.held)
				<-resume
				if action == "late failure" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n"))
		case r.Method == http.MethodDelete:
			worker.stops.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	worker.url = node.URL
	t.Cleanup(node.Close)
	return worker
}

// A stop may reach a replica that never served a playlist or one whose
// native session still names the previous worker.
func (w *heldReplicaWorker) checkReplicaStop(t *testing.T, action string, a, b *PlaybackHandler, play *PlaybackSession, cards *stubRecipeNodeStore) {
	t.Helper()
	if action != "pending start" && action != "stale cache" {
		return
	}
	target := w
	if action == "stale cache" {
		target = newHeldReplicaWorker(t, "pending start")
		defer target.release()
		workers := nodepooltest.NewTranscodePool()
		workers.SetNodes([]*nodepool.Node{{ID: 2, URL: target.url, Enabled: true, Healthy: true, MaxJobs: new(1)}})
		a.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), workers)
		if _, err := a.moveCompatTranscodeOffNode(t.Context(), play.UpstreamSessionID, w.url); err != nil {
			t.Fatal(err)
		}
	}
	req := withCompatSession(httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/Videos/ActiveEncodings?PlaySessionId="+play.ID, nil), play.CompatToken)
	rr := httptest.NewRecorder()
	b.HandleDeleteActiveEncodings(rr, req)
	if _, found := cards.Get(play.UpstreamSessionID); rr.Code != http.StatusNoContent || found || target.stops.Load() != 1 {
		t.Fatalf("stop status=%d, card=%t, stops=%d", rr.Code, found, target.stops.Load())
	}

	if action == "stale cache" {
		// A still sees its last route. It must not move a stopped play back.
		workers := nodepooltest.NewTranscodePool()
		workers.SetNodes([]*nodepool.Node{{ID: 1, URL: w.url, Enabled: true, Healthy: true}})
		a.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), workers)
		_, err := a.moveCompatTranscodeOffNode(t.Context(), play.UpstreamSessionID, target.url)
		if _, found := cards.Get(play.UpstreamSessionID); err == nil || found {
			t.Fatalf("move after stop err=%v, card=%t", err, found)
		}
	}
}

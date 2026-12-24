package transcodenode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// assertAtCapacity checks a refusal the core can tell from a draining one.
func assertAtCapacity(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get(nodepool.NodeRefusalHeader) != nodepool.RefusalAtCapacity ||
		rr.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d, refusal %q, Retry-After %q: want 503 at_capacity with Retry-After",
			rr.Code, rr.Header().Get(nodepool.NodeRefusalHeader), rr.Header().Get("Retry-After"))
	}
}

// A node at its own job cap refuses a new start, but not one that continues a
// job it holds: a same-id replacement (an audio switch) or a new transport for
// a playback session it serves (a quality switch).
func TestJobCapRefusesNewStartsButContinuesHeldWork(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	start := func(sessionID, playbackSessionID string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID: sessionID, PlaybackSessionID: playbackSessionID, InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		})
	}
	if rr := start("first", "playback-1"); rr.Code != http.StatusAccepted {
		t.Fatalf("first start: %d %s", rr.Code, rr.Body.String())
	}
	rr := start("second", "playback-2")
	assertAtCapacity(t, rr)
	if s.hostsSession("second") {
		t.Fatal("a refused start registered a session")
	}
	if rr := start("first", "playback-1"); rr.Code != http.StatusAccepted {
		t.Fatalf("replacing a hosted session at the cap: %d %s", rr.Code, rr.Body.String())
	}
	if rr := start("first-replan", "playback-1"); rr.Code != http.StatusAccepted {
		t.Fatalf("a new transport for a served playback session at the cap: %d %s", rr.Code, rr.Body.String())
	}
	// One transport may overlap the one it replaces; a third for the same
	// playback session is new work.
	assertAtCapacity(t, start("first-replan-again", "playback-1"))
}

// Starts arriving together at the cap less one admit exactly one: a slot
// admitted but not yet counted in activeJobs counts against the cap.
func TestJobCapAdmissionIsRaceFree(t *testing.T) {
	s := newTestServer(t)
	s.SetJobCap(3)
	s.activeJobs.Store(2)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		admitted []*jobSlot
	)
	for range 64 {
		wg.Go(func() {
			if slot, ok := s.admitJob(nodepool.JobKindVideoTranscode); ok {
				mu.Lock()
				admitted = append(admitted, slot)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(admitted) != 1 {
		t.Fatalf("%d starts admitted at the cap less one, want 1", len(admitted))
	}
	s.countJob(admitted[0], nodepool.JobKindRemux)
	admitted[0].release()
	if s.activeJobs.Load() != 3 || s.admitted != 0 {
		t.Fatalf("after counting the slot: active %d, admitted %d", s.activeJobs.Load(), s.admitted)
	}
	if _, ok := s.admitJob(nodepool.JobKindVideoTranscode); ok {
		t.Fatal("a job was admitted at the cap")
	}
}

// The other routes that take a job slot refuse at the cap with the shape
// their core-side clients already read as "node unavailable" or busy, plus
// the capacity refusal header.
func TestJobCapRefusesOtherNewJobs(t *testing.T) {
	s := newTestServer(t)
	s.SetJobCap(1)
	s.activeJobs.Store(1)
	handler := s.Handler()
	prepare, err := json.Marshal(downloadprepare.Request{ArtifactID: strings.Repeat("b", 32), InputPath: "/media/movie.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, path, body, reason string }{
		{name: "download prepare", path: "/downloads/prepare", body: string(prepare), reason: "job limit"},
		{name: "trickplay", path: "/trickplay/extract", body: sheetsRequestJSON(t, "/media/movie.mkv"), reason: "node_busy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, signed(t, httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))))
			assertAtCapacity(t, rr)
			if !strings.Contains(rr.Body.String(), test.reason) {
				t.Fatalf("body %q, want %q", rr.Body.String(), test.reason)
			}
		})
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 {
		t.Fatalf("active jobs %d, admitted %d after refusals", got, s.admitted)
	}
}

// A start the node has admitted but not yet counted, such as a RequireReady
// start still waiting on FFmpeg's first segment, is in the health report's
// job counts. The core stops counting its reservation once a health report is
// newer than it, so a report that left the start out would show the node a job
// lighter than it is, and a burst of starts could all pick it.
func TestHealthCountsAnAdmittedStartBeforeItRuns(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	admitted := func() int {
		s.admission.Lock()
		defer s.admission.Unlock()
		return s.admitted
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := jsonRequest(t, "/transcode/start", TranscodeStartRequest{
		SessionID: "waiting", PlaybackSessionID: "playback-1", InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, RequireReady: true,
	}).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleStart(httptest.NewRecorder(), request)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for admitted() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the start was never admitted")
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls the admission count, the observable state an admitted start changes
	}

	health := healthStatusOf(t, s)
	if health.ActiveJobs != 1 || health.ActiveJobsByKind[nodepool.JobKindVideoTranscode] != 1 {
		t.Fatalf("health while the start waits on FFmpeg: active_jobs %d, by kind %v; want 1 video transcode",
			health.ActiveJobs, health.ActiveJobsByKind)
	}

	// An abandoned start leaves the report.
	cancel()
	<-done
	health = healthStatusOf(t, s)
	if health.ActiveJobs != 0 || health.ActiveJobsByKind[nodepool.JobKindVideoTranscode] != 0 {
		t.Fatalf("health after the start was abandoned: active_jobs %d, by kind %v; want none",
			health.ActiveJobs, health.ActiveJobsByKind)
	}
}

// gatedSources holds the open of a grant it has a gate for until the test
// lets it through.
type gatedSources struct {
	pathSources
	gates map[string]*sourceGate
}

type sourceGate struct{ entered, release chan struct{} }

func (g *gatedSources) Open(ctx context.Context, grant string) (nodesource.Source, error) {
	if gate := g.gates[grant]; gate != nil {
		close(gate.entered)
		<-gate.release
	}
	return g.pathSources.Open(ctx, grant)
}

// newGatedStartServer is a node at a job cap of one whose starts and remuxes
// wait in their source open for each grant in gated.
func newGatedStartServer(t *testing.T, gated ...string) (*Server, map[string]*sourceGate) {
	t.Helper()
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	gates := make(map[string]*sourceGate, len(gated))
	for _, grant := range gated {
		gates[grant] = &sourceGate{entered: make(chan struct{}), release: make(chan struct{})}
	}
	s.opener = &gatedSources{gates: gates}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s, gates
}

func startTransport(t *testing.T, s *Server, sessionID, playbackSessionID, path string) *httptest.ResponseRecorder {
	t.Helper()
	return postStartRequest(t, s, TranscodeStartRequest{
		SessionID: sessionID, PlaybackSessionID: playbackSessionID, InputPath: path,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
	})
}

func stopTransport(t *testing.T, s *Server, sessionID string) {
	t.Helper()
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/"+sessionID, nil)))
	if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
		t.Fatalf("stop %s: %d %s", sessionID, rr.Code, rr.Body.String())
	}
}

func assertJobs(t *testing.T, s *Server, want int32) {
	t.Helper()
	if got := s.activeJobs.Load(); got != want || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want %d, 0, empty", got, s.admitted, s.continuing, want)
	}
}

// A start exempt from the cap because of the job it continues loses the
// exemption when that job ends while its source opens: it takes a free slot,
// or is refused when another viewer took it.
func TestStartNeedsASlotWhenTheJobItContinuesEnds(t *testing.T) {
	for _, test := range []struct {
		name, sessionID string
		slotTaken       bool
	}{
		{"same id, slot taken", "session-x", true},
		{"new transport, slot taken", "session-x-replan", true},
		{"new transport, slot free", "session-x-replan", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, gates := newGatedStartServer(t, "/media/again.mkv")
			gate := gates["/media/again.mkv"]
			if rr := startTransport(t, s, "session-x", "playback-x", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
				t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- startTransport(t, s, test.sessionID, "playback-x", "/media/again.mkv") }()
			<-gate.entered
			stopTransport(t, s, "session-x")
			if test.slotTaken {
				if rr := startTransport(t, s, "session-y", "playback-y", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
					t.Fatalf("other viewer's start: %d %s", rr.Code, rr.Body.String())
				}
			}
			close(gate.release)
			rr := <-done
			if test.slotTaken {
				assertAtCapacity(t, rr)
			} else if rr.Code != http.StatusAccepted {
				t.Fatalf("start with a free slot: %d %s", rr.Code, rr.Body.String())
			}
			if hosted := s.hostsSession(test.sessionID); hosted == test.slotTaken {
				t.Fatalf("hosted = %v with slot taken = %v", hosted, test.slotTaken)
			}
			assertJobs(t, s, 1)
		})
	}
}

// An overlap allowance backs no other start. Once the transport it was granted
// against ends, a second start for the playback session is new work, so three
// transports cannot run on a node with a cap of one.
func TestContinuationAllowanceDoesNotBackAnotherStart(t *testing.T) {
	s, gates := newGatedStartServer(t, "/media/a.mkv", "/media/b.mkv")
	if rr := startTransport(t, s, "session-x", "playback-x", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}
	var wg sync.WaitGroup
	begin := func(id string) {
		gate, returned := gates["/media/"+id+".mkv"], make(chan struct{})
		wg.Go(func() {
			defer close(returned)
			startTransport(t, s, id, "playback-x", "/media/"+id+".mkv")
		})
		select {
		case <-gate.entered:
		case <-returned:
		}
	}
	begin("a")
	stopTransport(t, s, "session-x")
	begin("b")
	startTransport(t, s, "c", "playback-x", "/media/movie.mkv")
	close(gates["/media/a.mkv"].release)
	close(gates["/media/b.mkv"].release)
	wg.Wait()
	if got := s.activeJobs.Load(); got > 2 {
		t.Fatalf("%d transports run for one playback session at a cap of one; one may overlap", got)
	}
}

// A progressive remux that continues an HLS session is checked again when it
// registers, like a start: refused, and nothing left held, when the session
// ended while its source opened and another viewer took the slot.
func TestRemuxRefusedWhenTheSessionItContinuesEnds(t *testing.T) {
	s, gates := newGatedStartServer(t, "/media/remux.mkv")
	gate := gates["/media/remux.mkv"]
	if rr := startTransport(t, s, "session-x", "playback-x", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}
	request := remuxRequest(t, s, http.MethodGet, progressiveRemuxClaims("playback-x", "/media/remux.mkv", "remux-x"))
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleRemux(rr, request.WithContext(ctx))
	}()
	<-gate.entered
	stopTransport(t, s, "session-x")
	if rr := startTransport(t, s, "session-y", "playback-y", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("other viewer's start: %d %s", rr.Code, rr.Body.String())
	}
	close(gate.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the remux runs past the cap instead of being refused")
	}
	assertAtCapacity(t, rr)
	assertJobs(t, s, 1)
	if len(s.progressiveRemuxes) != 0 {
		t.Fatalf("refused remux left registered: %v", s.progressiveRemuxes)
	}
}

// The continued job can also end while FFmpeg starts, after the check before the
// spawn. Registration then refuses the start and closes the spawned process.
func TestStartRefusedWhenTheJobItContinuesEndsDuringSpawn(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	started, release := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		_ = s.Shutdown(context.Background())
	})
	if rr := startTransport(t, s, "session-x", "playback-x", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}
	looping := s.watcher.Config().Playback.FFmpegPath
	useFakeFFmpeg(t, s, `#!/bin/sh
for last; do :; done
dir=$(dirname "$last")
: > "`+started+`"
while [ ! -f "`+release+`" ]; do sleep 0.01; done
for i in 0 1 2; do printf x > "$dir/seg_0000$i.ts"; done
printf '#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nseg_00000.ts\n#EXTINF:2.0,\nseg_00001.ts\n#EXTINF:2.0,\nseg_00002.ts\n' > "$dir/stream.m3u8"
while :; do sleep 0.1; done
`)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postStartRequest(t, s, TranscodeStartRequest{
			SessionID: "session-x-replan", PlaybackSessionID: "playback-x", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, RequireReady: true,
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the replacement FFmpeg never started")
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // waits for the fake FFmpeg child to write its marker file
	}
	stopTransport(t, s, "session-x")
	s.watcher.Config().Playback.FFmpegPath = looping
	if rr := startTransport(t, s, "session-y", "playback-y", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("other viewer's start: %d %s", rr.Code, rr.Body.String())
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertAtCapacity(t, <-done)
	if s.hostsSession("session-x-replan") {
		t.Fatal("the refused start registered a session")
	}
	assertJobs(t, s, 1)
}

// blockingExitSink holds the teardown of the first FFmpeg that exits.
type blockingExitSink struct {
	once             sync.Once
	entered, release chan struct{}
}

func (s *blockingExitSink) WriteLine(context.Context, string, playback.FFmpegLogAttrs, string) {}

func (s *blockingExitSink) WriteEvent(_ context.Context, _ string, _ playback.FFmpegLogAttrs, message string) {
	if strings.HasPrefix(message, "ffmpeg process exit") {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
}

// While a same-id replacement waits for the old FFmpeg to exit, it keeps its
// slot and its session: another viewer is refused at the cap, and another start
// for the id is admitted and replaces it in turn, even one that names no
// playback session.
func TestReplacementHoldsItsJobWhileTheOldSessionCloses(t *testing.T) {
	s, gates := newGatedStartServer(t, "/media/again.mkv")
	gate := gates["/media/again.mkv"]
	sink := &blockingExitSink{entered: make(chan struct{}), release: make(chan struct{})}
	releaseTeardown := sync.OnceFunc(func() { close(sink.release) })
	t.Cleanup(releaseTeardown)
	s.ffmpegSink = sink
	if rr := startTransport(t, s, "session-x", "", "/media/movie.mkv"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}
	first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- startTransport(t, s, "session-x", "", "/media/movie.mkv") }()
	<-sink.entered
	assertAtCapacity(t, startTransport(t, s, "session-y", "playback-y", "/media/movie.mkv"))
	go func() { second <- startTransport(t, s, "session-x", "", "/media/again.mkv") }()
	// A start opens its source only once it is admitted.
	select {
	case <-gate.entered:
	case rr := <-second:
		t.Fatalf("start during the teardown: %d %s, want it admitted", rr.Code, rr.Body.String())
	}
	releaseTeardown()
	close(gate.release)
	for _, done := range []chan *httptest.ResponseRecorder{first, second} {
		if rr := <-done; rr.Code != http.StatusAccepted {
			t.Fatalf("replacement: %d %s", rr.Code, rr.Body.String())
		}
	}
	assertJobs(t, s, 1)
}

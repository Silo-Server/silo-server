package transcodenode

import (
	"context"
	"encoding/json"
	"log/slog"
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
	"github.com/Silo-Server/silo-server/internal/nodesessions"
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

// Starts arriving together for one playback session the node serves share one
// overlap allowance: the one already running plus the allowances granted and
// not yet registered are counted together.
func TestContinuationAllowanceIsRaceFree(t *testing.T) {
	s := newTestServer(t)
	s.mu.Lock()
	s.identities = map[string]sessionIdentity{"running": {playbackSessionID: "playback-1"}}
	s.mu.Unlock()
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		granted []*continuation
	)
	for range 64 {
		wg.Go(func() {
			if overlap, ok := s.claimContinuation("playback-1", time.Now()); ok {
				mu.Lock()
				granted = append(granted, overlap)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(granted) != 1 {
		t.Fatalf("%d transports allowed to overlap one running session, want 1", len(granted))
	}
	granted[0].release()
	if overlap, ok := s.claimContinuation("playback-1", time.Now()); !ok {
		t.Fatal("a released allowance was not granted again")
	} else {
		overlap.release()
	}
	if len(s.continuing) != 0 {
		t.Fatalf("allowances left held: %v", s.continuing)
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

// A declared acceleration holds against the backend the core names from the
// node's row; the core may still ask for none, and only a node that declares
// auto lets a hardware tone map name its backend.
func TestDeclaredHWAccelHoldsAgainstTheRequest(t *testing.T) {
	for _, tc := range []struct {
		declared, requested string
		toneMap             bool
		want                string
	}{
		{"", "nvenc", false, "nvenc"},
		{"vaapi", "nvenc", false, "vaapi"},
		{"vaapi", playback.HWAccelNone, false, playback.HWAccelNone},
		{"vaapi", "vaapi", true, "vaapi"},
		{"vaapi", "qsv", true, "vaapi"},
		{playback.HWAccelAuto, "vaapi", true, "vaapi"},
		{playback.HWAccelNone, "nvenc", true, playback.HWAccelNone},
		{playback.HWAccelAuto, "qsv", false, playback.HWAccelAuto},
	} {
		s := newTestServer(t)
		s.SetDeclaredHWAccel(tc.declared)
		if got := s.jobHWAccel(tc.requested, tc.toneMap); got != tc.want {
			t.Errorf("declared %q, requested %q, tone map %v: %q, want %q", tc.declared, tc.requested, tc.toneMap, got, tc.want)
		}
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

// Once a start runs it moves from admitted to counted, and the health report
// counts it once.
func TestHealthCountsARunningStartOnce(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if rr := postStart(t, s, "running"); rr.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rr.Code, rr.Body.String())
	}
	health := healthStatusOf(t, s)
	if health.ActiveJobs != 1 || health.ActiveJobsByKind[nodepool.JobKindVideoTranscode] != 1 {
		t.Fatalf("health with one running start: active_jobs %d, by kind %v; want 1 video transcode",
			health.ActiveJobs, health.ActiveJobsByKind)
	}
}

// A drained node leaves admitted work out of its report. Work admitted after
// the drain completes, such as a start a draining node is about to refuse,
// would otherwise show a drained node with a job.
func TestDrainedHealthReportsNoJobs(t *testing.T) {
	s := newTestServer(t)
	s.shutdownDrain.Store(true)
	slot, ok := s.admitJob(nodepool.JobKindVideoTranscode)
	if !ok {
		t.Fatal("admission refused")
	}
	defer slot.release()
	health := healthStatusOf(t, s)
	if health.Status != HealthStatusDrained || health.ActiveJobs != 0 || health.ActiveJobsByKind[nodepool.JobKindVideoTranscode] != 0 {
		t.Fatalf("health: status %q, active_jobs %d, by kind %v; want drained with no jobs",
			health.Status, health.ActiveJobs, health.ActiveJobsByKind)
	}
}

// A second continuation racing the first's hand-off from allowance to
// registered transport must not observe the stale pre-registration running
// count after the first releases its allowance.
func TestContinuationHandOffDoesNotAllowThirdTransport(t *testing.T) {
	s := newTestServer(t)
	now := time.Now()
	for i := range 200 {
		s.mu.Lock()
		s.identities = map[string]sessionIdentity{
			"running-1": {playbackSessionID: "playback-1"},
		}
		s.mu.Unlock()

		start := make(chan struct{})
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			okA      bool
			grantedB []*continuation
		)
		wg.Go(func() {
			<-start
			overlapA, ok := s.claimContinuation("playback-1", now)
			if !ok {
				return
			}
			mu.Lock()
			okA = true
			mu.Unlock()
			s.mu.Lock()
			s.identities["running-2"] = sessionIdentity{playbackSessionID: "playback-1"}
			s.mu.Unlock()
			overlapA.release()
		})
		for range 4 {
			wg.Go(func() {
				<-start
				if overlapB, ok := s.claimContinuation("playback-1", now); ok {
					mu.Lock()
					grantedB = append(grantedB, overlapB)
					mu.Unlock()
				}
			})
		}
		close(start)
		wg.Wait()

		for _, overlapB := range grantedB {
			overlapB.release()
		}
		if okA && len(grantedB) > 0 {
			t.Fatalf("iteration %d: %d concurrent continuation(s) granted while running-1 and running-2 were active", i, len(grantedB))
		}
		if !okA && len(grantedB) > 1 {
			t.Fatalf("iteration %d: %d concurrent continuations granted while running-1 was active, want 1", i, len(grantedB))
		}
	}
}

// A recently served progressive remux with no currently running transport
// preserves the documented overlap allowance (up to two concurrent reconnect
// allowances, refusing a third).
func TestContinuationRemuxSeenAllowsPausedReconnectOverlap(t *testing.T) {
	s := newTestServer(t)
	now := time.Now()
	s.noteRemux("playback-remux", now)

	first, ok := s.claimContinuation("playback-remux", now)
	if !ok {
		t.Fatal("first paused remux reconnect was refused")
	}
	second, ok := s.claimContinuation("playback-remux", now)
	if !ok {
		t.Fatal("second concurrent paused remux reconnect was refused")
	}
	if third, ok := s.claimContinuation("playback-remux", now); ok {
		third.release()
		t.Fatal("third concurrent paused remux reconnect was granted, want refusal")
	}
	first.release()
	second.release()
	if len(s.continuing) != 0 {
		t.Fatalf("allowances left held: %v", s.continuing)
	}
}

// A same-id replacement exempted before opening its source must re-admit
// under the session lifecycle lock if the hosted session stopped in the
// window before the lock: when another viewer already took the freed slot,
// the replacement is refused with 503 at_capacity instead of running past the
// cap.
func TestSameIDReplacementRefusedWhenOldSessionStopsBeforeLifecycleLock(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	mediaFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaFile)
	if err != nil {
		t.Fatal(err)
	}

	enteredOpen := make(chan struct{})
	releaseOpen := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
	t.Cleanup(release)
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if grant == "grant-replace" {
			close(enteredOpen)
			<-releaseOpen
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            mediaFile,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-movie",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })
	s.SetSourceOpener(opener)

	start := func(sessionID, playbackSessionID, grant string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         mediaFile,
			SourceGrant:       grant,
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x", "grant-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replaceDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replaceDone <- start("session-x", "playback-x", "grant-replace")
	}()
	<-enteredOpen

	stopRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(stopRR, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/session-x", nil)))
	if stopRR.Code != http.StatusOK && stopRR.Code != http.StatusNoContent {
		t.Fatalf("stop session-x: %d %s", stopRR.Code, stopRR.Body.String())
	}

	if rr := start("session-y", "playback-y", "grant-y"); rr.Code != http.StatusAccepted {
		t.Fatalf("viewer Y start after session-x stopped: %d %s", rr.Code, rr.Body.String())
	}

	release()
	replaceRR := <-replaceDone
	assertAtCapacity(t, replaceRR)
	if s.hostsSession("session-x") {
		t.Fatal("stale same-id replacement registered session-x after another viewer took the slot")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
}

// When the hosted session stops before the lifecycle lock and the node still
// has capacity, the same-id start takes a normal slot and succeeds without
// leaving admitted slots leaked.
func TestSameIDReplacementTakesSlotWhenOldSessionStopsAndCapHasRoom(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	mediaFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaFile)
	if err != nil {
		t.Fatal(err)
	}

	enteredOpen := make(chan struct{})
	releaseOpen := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
	t.Cleanup(release)
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if grant == "grant-replace" {
			close(enteredOpen)
			<-releaseOpen
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            mediaFile,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-movie",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })
	s.SetSourceOpener(opener)

	start := func(sessionID, playbackSessionID, grant string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         mediaFile,
			SourceGrant:       grant,
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x", "grant-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replaceDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replaceDone <- start("session-x", "playback-x", "grant-replace")
	}()
	<-enteredOpen

	stopRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(stopRR, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/session-x", nil)))
	if stopRR.Code != http.StatusOK && stopRR.Code != http.StatusNoContent {
		t.Fatalf("stop session-x: %d %s", stopRR.Code, stopRR.Body.String())
	}

	release()
	replaceRR := <-replaceDone
	if replaceRR.Code != http.StatusAccepted {
		t.Fatalf("replacement start with free capacity: %d %s", replaceRR.Code, replaceRR.Body.String())
	}
	if !s.hostsSession("session-x") {
		t.Fatal("replacement start did not register session-x")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
	assertAtCapacity(t, start("session-y", "playback-y", "grant-y"))
}

// A different-ID continuation (quality switch / replan) must not exceed the
// job cap when the transport it continued stops during source open and
// another viewer takes the freed slot before registration.
func TestDifferentIDContinuationRefusedWhenOldSessionStopsDuringSourceOpen(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	mediaFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaFile)
	if err != nil {
		t.Fatal(err)
	}

	enteredOpen := make(chan struct{})
	releaseOpen := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
	t.Cleanup(release)
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if grant == "grant-replan" {
			close(enteredOpen)
			<-releaseOpen
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            mediaFile,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-movie",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })
	s.SetSourceOpener(opener)

	start := func(sessionID, playbackSessionID, grant string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         mediaFile,
			SourceGrant:       grant,
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x", "grant-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replanDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replanDone <- start("session-x-replan", "playback-x", "grant-replan")
	}()
	<-enteredOpen

	stopRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(stopRR, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/session-x", nil)))
	if stopRR.Code != http.StatusOK && stopRR.Code != http.StatusNoContent {
		t.Fatalf("stop session-x: %d %s", stopRR.Code, stopRR.Body.String())
	}

	if rr := start("session-y", "playback-y", "grant-y"); rr.Code != http.StatusAccepted {
		t.Fatalf("viewer Y start after session-x stopped: %d %s", rr.Code, rr.Body.String())
	}

	release()
	replanRR := <-replanDone
	assertAtCapacity(t, replanRR)
	if s.hostsSession("session-x-replan") {
		t.Fatal("stale different-id continuation registered session-x-replan after another viewer took the slot")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
}

// Even when the continued session is still alive when FFmpeg spawns, if it
// stops before the replacement finishes startup and another viewer takes the
// freed slot, atomic verification at registration refuses the stale
// continuation and closes the spawned process and counters cleanly.
func TestDifferentIDContinuationRefusedWhenOldSessionStopsDuringSpawn(t *testing.T) {
	s := newTestServer(t)
	s.tracker = nodesessions.NewLocalTracker()
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	gateDir := t.TempDir()
	startedFlag := filepath.Join(gateDir, "replan-started")
	releaseFlag := filepath.Join(gateDir, "replan-release")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do last=\"$arg\"; done\n" +
		"dir=$(dirname \"$last\")\n" +
		"case \"$dir\" in\n" +
		"  *session-x-replan*)\n" +
		"    : > \"" + startedFlag + "\"\n" +
		"    while [ ! -f \"" + releaseFlag + "\" ]; do sleep 0.01; done\n" +
		"    printf 'x' > \"$dir/seg_00000.ts\"\n" +
		"    printf 'x' > \"$dir/seg_00001.ts\"\n" +
		"    printf 'x' > \"$dir/seg_00002.ts\"\n" +
		"    printf '#EXTM3U\\n#EXT-X-VERSION:3\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:0\\n#EXTINF:2.0,\\nseg_00000.ts\\n#EXTINF:2.0,\\nseg_00001.ts\\n#EXTINF:2.0,\\nseg_00002.ts\\n' > \"$dir/stream.m3u8\"\n" +
		"    ;;\n" +
		"esac\n" +
		"while :; do sleep 0.1; done\n"
	useFakeFFmpeg(t, s, script)
	t.Cleanup(func() { _ = os.WriteFile(releaseFlag, []byte("go"), 0o644) })

	start := func(sessionID, playbackSessionID string, requireReady bool) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         "/media/movie.mkv",
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
			RequireReady:      requireReady,
		})
	}

	if rr := start("session-x", "playback-x", false); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replanDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replanDone <- start("session-x-replan", "playback-x", true)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(startedFlag); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replan FFmpeg never started")
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // waits for the fake ffmpeg child to write its startup sentinel
	}

	stopRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(stopRR, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/session-x", nil)))
	if stopRR.Code != http.StatusOK && stopRR.Code != http.StatusNoContent {
		t.Fatalf("stop session-x: %d %s", stopRR.Code, stopRR.Body.String())
	}

	if rr := start("session-y", "playback-y", false); rr.Code != http.StatusAccepted {
		t.Fatalf("viewer Y start after session-x stopped: %d %s", rr.Code, rr.Body.String())
	}

	if err := os.WriteFile(releaseFlag, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	replanRR := <-replanDone
	assertAtCapacity(t, replanRR)
	if s.hostsSession("session-x-replan") {
		t.Fatal("stale different-id continuation registered session-x-replan after startup")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
}

// When the continued session stops during source open and capacity is still
// available, a different-ID continuation converts to a normal slot and
// succeeds without leaking allowances or admitted slots.
func TestDifferentIDContinuationTakesSlotWhenOldSessionStopsAndCapHasRoom(t *testing.T) {
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	mediaFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaFile)
	if err != nil {
		t.Fatal(err)
	}

	enteredOpen := make(chan struct{})
	releaseOpen := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
	t.Cleanup(release)
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if grant == "grant-replan" {
			close(enteredOpen)
			<-releaseOpen
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            mediaFile,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-movie",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })
	s.SetSourceOpener(opener)

	start := func(sessionID, playbackSessionID, grant string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         mediaFile,
			SourceGrant:       grant,
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x", "grant-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replanDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replanDone <- start("session-x-replan", "playback-x", "grant-replan")
	}()
	<-enteredOpen

	stopRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(stopRR, signed(t, httptest.NewRequest(http.MethodDelete, "/transcode/session-x", nil)))
	if stopRR.Code != http.StatusOK && stopRR.Code != http.StatusNoContent {
		t.Fatalf("stop session-x: %d %s", stopRR.Code, stopRR.Body.String())
	}

	release()
	replanRR := <-replanDone
	if replanRR.Code != http.StatusAccepted {
		t.Fatalf("different-id continuation with free capacity: %d %s", replanRR.Code, replanRR.Body.String())
	}
	if !s.hostsSession("session-x-replan") {
		t.Fatal("different-id continuation did not register session-x-replan")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
	assertAtCapacity(t, start("session-y", "playback-y", "grant-y"))
}

type blockingExitSink struct {
	matchDir string
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
}

func (s *blockingExitSink) WriteLine(context.Context, string, playback.FFmpegLogAttrs, string) {}

func (s *blockingExitSink) WriteEvent(_ context.Context, _ string, attrs playback.FFmpegLogAttrs, message string) {
	if filepath.Base(attrs.OutputDir) == s.matchDir && strings.HasPrefix(message, "ffmpeg process exit") {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
}

func newTeardownBlockingServer(t *testing.T) (*Server, *blockingExitSink, func()) {
	t.Helper()
	s := newLoopingFFmpegServer(t)
	s.SetJobCap(1)
	sink := &blockingExitSink{
		matchDir: "session-x",
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseTeardown := func() { releaseOnce.Do(func() { close(sink.release) }) }
	s.ffmpegSink = sink
	t.Cleanup(func() {
		releaseTeardown()
		_ = s.Shutdown(context.Background())
	})
	return s, sink, releaseTeardown
}

// While a same-ID replacement is shutting down the old FFmpeg process at the
// job cap, its playback identity stays visible so an already-granted
// different-ID continuation is not falsely refused with 503 at_capacity.
func TestReplacementTeardownPreservesIdentityForDifferentIDContinuation(t *testing.T) {
	s, sink, releaseTeardown := newTeardownBlockingServer(t)

	mediaFile := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaFile)
	if err != nil {
		t.Fatal(err)
	}

	enteredOpen := make(chan struct{})
	releaseOpen := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
	t.Cleanup(release)
	opener := nodesource.NewOpener(func(_ context.Context, grant string) (*nodesource.OpenResponse, error) {
		if grant == "grant-replan" {
			close(enteredOpen)
			<-releaseOpen
		}
		return &nodesource.OpenResponse{
			Grant:           grant,
			Path:            mediaFile,
			Size:            info.Size(),
			ModTimeUnixNano: info.ModTime().UnixNano(),
			ETag:            "etag-movie",
		}, nil
	}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = opener.Close() })
	s.SetSourceOpener(opener)

	start := func(sessionID, playbackSessionID, grant string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         mediaFile,
			SourceGrant:       grant,
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x", "grant-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	replanDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replanDone <- start("session-x-replan", "playback-x", "grant-replan")
	}()
	<-enteredOpen

	replaceDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replaceDone <- start("session-x", "playback-x", "grant-replace")
	}()
	<-sink.entered

	// Release the already-granted continuation while old session-x is blocked
	// in closeSessionOffGPU after forgetSessionLocked.
	release()
	replanRR := <-replanDone
	releaseTeardown()
	replaceRR := <-replaceDone

	if replanRR.Code != http.StatusAccepted {
		t.Fatalf("different-id continuation during old teardown: %d %s (want 202)", replanRR.Code, replanRR.Body.String())
	}
	if replaceRR.Code != http.StatusAccepted {
		t.Fatalf("same-id replacement: %d %s (want 202)", replaceRR.Code, replaceRR.Body.String())
	}
	if !s.hostsSession("session-x") || !s.hostsSession("session-x-replan") {
		t.Fatalf("sessions missing after teardown: session-x=%v session-x-replan=%v",
			s.hostsSession("session-x"), s.hostsSession("session-x-replan"))
	}
	if got := s.activeJobs.Load(); got != 2 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 2, 0, empty", got, s.admitted, s.continuing)
	}
}

// While a same-ID replacement is shutting down the old FFmpeg process at the
// job cap, its playback identity stays visible so a second same-ID start is
// admitted and completes sequentially instead of returning 503 at_capacity.
func TestReplacementTeardownPreservesIdentityForSecondSameIDStart(t *testing.T) {
	s, sink, releaseTeardown := newTeardownBlockingServer(t)

	start := func(sessionID, playbackSessionID string) *httptest.ResponseRecorder {
		return postStartRequest(t, s, TranscodeStartRequest{
			SessionID:         sessionID,
			PlaybackSessionID: playbackSessionID,
			InputPath:         "/media/movie.mkv",
			TargetCodecVideo:  "h264",
			TargetCodecAudio:  "aac",
			SegmentDuration:   2,
		})
	}

	if rr := start("session-x", "playback-x"); rr.Code != http.StatusAccepted {
		t.Fatalf("initial start: %d %s", rr.Code, rr.Body.String())
	}

	firstReplaceDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstReplaceDone <- start("session-x", "playback-x")
	}()
	<-sink.entered

	secondReplaceDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondReplaceDone <- start("session-x", "playback-x")
	}()

	// Wait until the second same-ID start has either been admitted (holding
	// the continuation allowance while waiting on the lifecycle lock) or
	// failed early with 503.
	admitted := false
	deadline := time.Now().Add(5 * time.Second)
	for !admitted {
		select {
		case rr := <-secondReplaceDone:
			releaseTeardown()
			<-firstReplaceDone
			t.Fatalf("second same-id start during old teardown returned early: %d %s (want 202)", rr.Code, rr.Body.String())
		default:
		}
		s.admission.Lock()
		admitted = s.continuing["playback-x"] > 0
		s.admission.Unlock()
		if admitted {
			break
		}
		if time.Now().After(deadline) {
			releaseTeardown()
			<-firstReplaceDone
			t.Fatal("timed out waiting for second same-id start to enter admission")
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // waits for second same-id start to pass admitStart during teardown
	}

	releaseTeardown()
	firstRR := <-firstReplaceDone
	secondRR := <-secondReplaceDone
	if firstRR.Code != http.StatusAccepted {
		t.Fatalf("first same-id replacement: %d %s (want 202)", firstRR.Code, firstRR.Body.String())
	}
	if secondRR.Code != http.StatusAccepted {
		t.Fatalf("second same-id replacement during old teardown: %d %s (want 202)", secondRR.Code, secondRR.Body.String())
	}
	if !s.hostsSession("session-x") {
		t.Fatal("session-x not hosted after sequential replacements")
	}
	if got := s.activeJobs.Load(); got != 1 || s.admitted != 0 || len(s.continuing) != 0 {
		t.Fatalf("active jobs = %d, admitted = %d, continuing = %v; want 1, 0, empty", got, s.admitted, s.continuing)
	}
}

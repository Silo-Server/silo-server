package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// modeRecorder records tone-map modes appended by HTTP handler goroutines and
// read by the test goroutine. The mutex keeps the recordings safe even if a
// late request ever mutates a slice concurrently with assertions or resets.
type modeRecorder struct {
	mu    sync.Mutex
	modes []tonemap.Mode
}

func (r *modeRecorder) record(mode tonemap.Mode) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.modes = append(r.modes, mode)
}

func (r *modeRecorder) snapshot() []tonemap.Mode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tonemap.Mode(nil), r.modes...)
}

func (r *modeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.modes = nil
}

func TestHandleMasterManifestReplansAfterRemoteSoftwareToneMapFailure(t *testing.T) {
	hardware, software := testPQHardwareToneMap, testPQSoftwareToneMap

	var failedModes = &modeRecorder{}
	var failedNodeCleaned atomic.Bool
	failedNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware, software}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode failed-node request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			failedModes.record(request.ToneMapMode)
			if request.ToneMapMode == tonemap.ModeHardware {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			// The node accepted the software job but did not confirm its promised
			// output. The manifest path must stop that job before trying a sibling.
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{ThrottleSeconds: request.ThrottleSeconds, RequireAudioTrack: request.RequireAudioTrack})
		case r.Method == http.MethodDelete && r.URL.Path == "/transcode/upstream-1":
			failedNodeCleaned.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(failedNode.Close)

	var fallbackModes = &modeRecorder{}
	fallbackNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware, software}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			if !failedNodeCleaned.Load() {
				t.Error("fallback node started before failed node cleanup completed")
				w.WriteHeader(http.StatusConflict)
				return
			}
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode fallback-node request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fallbackModes.record(request.ToneMapMode)
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{RequireAudioTrack: request.RequireAudioTrack, HWAccel: request.HWAccel, ToneMapMode: request.ToneMapMode, ThrottleSeconds: request.ThrottleSeconds})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fallbackNode.Close)

	var staleCapabilityFetches atomic.Int32
	var staleStartRequests atomic.Int32
	staleNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			if staleCapabilityFetches.Add(1) <= 2 {
				// Capability inventory admits this sibling, but its fresh start-time
				// validation observes that software support has disappeared.
				writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware, software}})
				return
			}
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			staleStartRequests.Add(1)
			w.WriteHeader(http.StatusConflict)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(staleNode.Close)

	handler, planner, sessionMgr, store, source := newManifestToneMapFailoverHandler(t, failedNode.URL, false, staleNode.URL, fallbackNode.URL)
	request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil)
	request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}))
	recorder := httptest.NewRecorder()

	handler.HandleMasterManifest(recorder, request)

	if recorder.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307; body = %s", recorder.Code, recorder.Body.String())
	}
	if got := failedModes.snapshot(); len(got) != 2 || got[0] != tonemap.ModeHardware || got[1] != tonemap.ModeSoftware {
		t.Fatalf("failed-node modes = %v, want [hardware software]", got)
	}
	if got := fallbackModes.snapshot(); len(got) != 1 || got[0] != tonemap.ModeSoftware {
		t.Fatalf("fallback-node modes = %v, want [software]", got)
	}
	if got := staleStartRequests.Load(); got != 0 {
		t.Fatalf("stale-capability node received %d start requests, want 0", got)
	}
	if location := recorder.Header().Get("Location"); !strings.HasPrefix(location, "https://proxy.example/stream/transcode/") {
		t.Fatalf("redirect location = %q, want proxy transcode URL", location)
	}
	if got := sessionMgr.sessions["upstream-1"].TranscodeNodeURL; got != fallbackNode.URL {
		t.Fatalf("session transcode node = %q, want %q", got, fallbackNode.URL)
	}
	stored, ok := store.Get("play-1")
	if !ok || stored.Recipe == nil || stored.Recipe.TranscodeNodeURL != fallbackNode.URL || stored.Recipe.ToneMapMode != tonemap.ModeSoftware {
		t.Fatalf("stored fallback recipe = %+v, found=%v", stored.Recipe, ok)
	}

	// Replanning the same session must have replaced its provisional reservation:
	// with a one-job cap, the failed node is available to another session while
	// the successful fallback node remains reserved by upstream-1.
	probe := planner.PlanSessionWith("reservation-probe", "", true, source.Version.Bitrate, func(node *nodepool.Node) bool {
		return node != nil && node.URL == failedNode.URL
	})
	if probe.TranscodeNode == nil || probe.TranscodeNode.URL != failedNode.URL {
		t.Fatalf("failed-node reservation was not released: %+v", probe)
	}
}

func TestHandleMasterManifestFallsBackToValidatedLocalSoftwareAfterRemoteFailures(t *testing.T) {
	previousTimeout := compatManifestStartupTimeout
	compatManifestStartupTimeout = time.Second
	t.Cleanup(func() { compatManifestStartupTimeout = previousTimeout })

	hardware, software := testPQHardwareToneMap, testPQSoftwareToneMap

	var firstModes = &modeRecorder{}
	var firstHardwareCleaned atomic.Bool
	firstNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware, software}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode first-node request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			firstModes.record(request.ToneMapMode)
			if request.ToneMapMode == tonemap.ModeHardware {
				// HTTP acceptance without the promised execution fact leaves the
				// hardware attempt indeterminate. It must be stopped before this same
				// node is retried in software.
				writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{})
				return
			}
			if !firstHardwareCleaned.Load() {
				t.Error("remote software retry started before unconfirmed hardware cleanup")
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method == http.MethodDelete && r.URL.Path == "/transcode/upstream-1":
			firstHardwareCleaned.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(firstNode.Close)

	var secondModes = &modeRecorder{}
	secondNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{software}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode second-node request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			secondModes.record(request.ToneMapMode)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(secondNode.Close)

	disabledHandler, disabledPlanner, _, _, disabledSource := newManifestToneMapFailoverHandler(t, firstNode.URL, false, secondNode.URL)
	disabledRequest := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+disabledSource.ID, nil)
	disabledRequest = disabledRequest.WithContext(context.WithValue(disabledRequest.Context(), compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}))
	disabledRecorder := httptest.NewRecorder()
	disabledHandler.HandleMasterManifest(disabledRecorder, disabledRequest)
	if disabledRecorder.Code != http.StatusBadGateway || !strings.Contains(disabledRecorder.Body.String(), `"Error":"TranscodeStartFailed"`) {
		t.Fatalf("disabled local fallback response = %d %s, want preserved 502 TranscodeStartFailed", disabledRecorder.Code, disabledRecorder.Body.String())
	}
	if probe := disabledPlanner.PlanSession("disabled-reservation-probe", "", true, disabledSource.Version.Bitrate); probe.TranscodeNode == nil {
		t.Fatal("remote reservations were not released after disabled local fallback")
	}
	firstModes.reset()
	secondModes.reset()
	firstHardwareCleaned.Store(false)

	handler, planner, sessionMgr, store, source := newManifestToneMapFailoverHandler(t, firstNode.URL, true, secondNode.URL)
	handler.HWAccel = playback.HWAccelNone
	localHardwareMarker := filepath.Join(t.TempDir(), "local-hardware-attempted")
	useLocalToneMapFFmpeg(t, handler, source, "case \"$*\" in *tonemap_opencl*) touch "+localHardwareMarker+"; exit 41;; esac\n", hardware, software)

	request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil)
	request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}))
	recorder := httptest.NewRecorder()

	handler.HandleMasterManifest(recorder, request)
	t.Cleanup(func() { handler.tm.CloseTranscodeSession("upstream-1", "") })

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", recorder.Code, recorder.Body.String())
	}
	if got := firstModes.snapshot(); len(got) != 2 || got[0] != tonemap.ModeHardware || got[1] != tonemap.ModeSoftware {
		t.Fatalf("first-node modes = %v, want [hardware software]", got)
	}
	if got := secondModes.snapshot(); len(got) != 1 || got[0] != tonemap.ModeSoftware {
		t.Fatalf("second-node modes = %v, want [software]", got)
	}
	if _, err := os.Stat(localHardwareMarker); !os.IsNotExist(err) {
		t.Fatalf("local hardware was attempted before software fallback: %v", err)
	}
	session := sessionMgr.sessions["upstream-1"]
	if session.TranscodeNodeURL != "" || session.TranscodeHWAccel != playback.HWAccelNone || session.ToneMapMode != tonemap.ModeSoftware {
		t.Fatalf("local fallback execution facts = %+v, want integrated software", session)
	}
	stored, ok := store.Get("play-1")
	if !ok || stored.Recipe == nil || stored.Recipe.TranscodeNodeURL != "" || stored.Recipe.ToneMapMode != tonemap.ModeSoftware {
		t.Fatalf("stored local fallback recipe = %+v, found=%v", stored.Recipe, ok)
	}

	probe := planner.PlanSession("reservation-probe", "", true, source.Version.Bitrate)
	if probe.TranscodeNode == nil {
		t.Fatal("remote reservations were not released before local fallback")
	}
}

func TestHandleMasterManifestClassifiesExhaustedRemoteLiveValidation(t *testing.T) {
	hardware, software := testPQHardwareToneMap, testPQSoftwareToneMap
	tests := []struct {
		name       string
		status     int
		validation string
		wantStatus int
		wantCode   string
	}{
		{name: "stale metadata", status: http.StatusUnprocessableEntity, validation: transcodenode.ToneMapSourceRevisionChangedCode, wantStatus: http.StatusUnsupportedMediaType, wantCode: "TranscodeUnsupported"},
		{name: "probe unavailable", status: http.StatusServiceUnavailable, validation: transcodenode.ToneMapSourceValidationUnavailableCode, wantStatus: http.StatusServiceUnavailable, wantCode: "TranscodeUnavailable"},
		{name: "executor unavailable", status: http.StatusServiceUnavailable, validation: transcodenode.ToneMapExecutorUnavailableCode, wantStatus: http.StatusServiceUnavailable, wantCode: "TranscodeUnavailable"},
		{name: "preflight rejected", status: http.StatusUnprocessableEntity, validation: "source_preflight_rejected", wantStatus: http.StatusUnsupportedMediaType, wantCode: "TranscodeUnsupported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
					writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{hardware, software}})
				case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
					w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, tt.validation)
					w.WriteHeader(tt.status)
				case r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer node.Close()

			handler, _, _, _, source := newManifestToneMapFailoverHandler(t, node.URL, false)
			request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil)
			request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}))
			recorder := httptest.NewRecorder()

			handler.HandleMasterManifest(recorder, request)

			if recorder.Code != tt.wantStatus || !strings.Contains(recorder.Body.String(), `"Error":"`+tt.wantCode+`"`) {
				t.Fatalf("response = %d %s, want %d/%s", recorder.Code, recorder.Body.String(), tt.wantStatus, tt.wantCode)
			}
		})
	}
}

func TestEnsureTranscodeSessionRequiredSoftwareReplacesExistingHardware(t *testing.T) {
	previousTimeout := compatManifestStartupTimeout
	compatManifestStartupTimeout = time.Second
	t.Cleanup(func() { compatManifestStartupTimeout = previousTimeout })

	hardware, software := testPQHardwareToneMap, testPQSoftwareToneMap
	handler, _, _, _, source := newManifestToneMapFailoverHandler(t, "http://unused.invalid", true)
	handler.HWAccel = tonemap.BackendQSV
	hardwareMarker := filepath.Join(t.TempDir(), "hardware")
	softwareMarker := filepath.Join(t.TempDir(), "software")
	useLocalToneMapFFmpeg(t, handler, source, "case \"$*\" in *tonemap_opencl*) touch "+hardwareMarker+";; *tonemapx*) touch "+softwareMarker+";; esac\n", hardware, software)

	first, err := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatalf("start hardware transcode: %v", err)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession("upstream-1", "") })
	if got := first.Opts().ToneMapMode; got != tonemap.ModeHardware {
		t.Fatalf("initial tone-map mode = %q, want hardware", got)
	}

	second, err := handler.ensureTranscodeSessionWithToneMapMode(
		context.Background(), "play-1", "upstream-1", source, tonemap.ModeSoftware,
	)
	if err != nil {
		t.Fatalf("force software transcode: %v", err)
	}
	if second == first {
		t.Fatal("required software fallback reused the existing hardware runtime")
	}
	if got := second.Opts().ToneMapMode; got != tonemap.ModeSoftware {
		t.Fatalf("replacement tone-map mode = %q, want software", got)
	}
	if first.IsRunning() {
		t.Fatal("replaced hardware runtime is still running")
	}
	if _, err := os.Stat(hardwareMarker); err != nil {
		t.Fatalf("hardware marker: %v", err)
	}
	if _, err := os.Stat(softwareMarker); err != nil {
		t.Fatalf("software marker: %v", err)
	}
}

type localReadyFenceStore struct {
	CompatPlaybackStore
	failHardware     bool
	hardwareAttempts atomic.Int32
}

func (s *localReadyFenceStore) Update(id string, fn func(*PlaybackSession) error) error {
	return s.CompatPlaybackStore.Update(id, func(session *PlaybackSession) error {
		if err := fn(session); err != nil {
			return err
		}
		if session.Recipe != nil && session.Recipe.ToneMapMode == tonemap.ModeHardware {
			s.hardwareAttempts.Add(1)
			if s.failHardware {
				return context.DeadlineExceeded
			}
		}
		return nil
	})
}

func TestEnsureTranscodeSessionReadyHardwareYieldsPublicationToSoftwareWinner(t *testing.T) {
	for _, test := range []struct {
		name         string
		failHardware bool
	}{
		{name: "stale hardware facts would overwrite winner"},
		{name: "stale hardware rollback cannot close winner", failHardware: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			previousTimeout := compatManifestStartupTimeout
			compatManifestStartupTimeout = time.Second
			t.Cleanup(func() { compatManifestStartupTimeout = previousTimeout })

			hardware, software := testPQHardwareToneMap, testPQSoftwareToneMap
			handler, _, _, baseStore, source := newManifestToneMapFailoverHandler(t, "http://unused.invalid", true)
			source.Version.Duration = 0 // Use the encoder's playlist.
			handler.HWAccel = tonemap.BackendQSV
			useLocalToneMapFFmpeg(t, handler, source, "", hardware, software)

			sessionMgr := &lockedCompatSessionManager{session: playback.Session{
				ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
				PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode,
			}}
			store := &localReadyFenceStore{CompatPlaybackStore: baseStore, failHardware: test.failHardware}
			handler.sessionMgr = sessionMgr
			handler.playbackStore = store

			hardwareReady := make(chan struct{})
			releaseHardware := make(chan struct{})
			var readyOnce atomic.Bool
			var releaseOnce atomic.Bool
			t.Cleanup(func() {
				if releaseOnce.CompareAndSwap(false, true) {
					close(releaseHardware)
				}
			})
			handler.compatLocalTranscodeReady = func(session *playback.TranscodeSession) {
				if session.Opts().ToneMapMode != tonemap.ModeHardware {
					return
				}
				if readyOnce.CompareAndSwap(false, true) {
					close(hardwareReady)
				}
				<-releaseHardware
			}

			type result struct {
				session *playback.TranscodeSession
				err     error
			}
			hardwareResult := make(chan result, 1)
			go func() {
				session, err := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
				hardwareResult <- result{session: session, err: err}
			}()
			select {
			case <-hardwareReady:
			case <-time.After(6 * time.Second):
				t.Fatal("hardware caller did not pass manifest readiness")
			}

			// A second request must not advertise the last hardware cut while
			// the software replacement can still change the same segment URL.
			playlist := filepath.Join(handler.TranscodeDir, "upstream-1", "stream.m3u8")
			if err := os.WriteFile(playlist, []byte("#EXTM3U\n#EXTINF:1,\nseg_00000.m4s\n#EXT-X-ENDLIST\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			manifest := func(ctx context.Context) ([]byte, error) {
				return handler.ensureTranscodeManifest(ctx, &Session{StreamAppUserID: 7, ProfileID: "profile-1"}, "play-1", source)
			}
			impatient, leave := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer leave()
			if got, err := manifest(impatient); len(got) != 0 || !errors.Is(err, playback.ErrManifestNotReady) {
				t.Errorf("overlapping manifest = %q, %v, want a retry", got, err)
			}
			// A reader that stays gets the winner's playlist, not a refusal.
			type playlistResult struct {
				manifest []byte
				err      error
			}
			patient := make(chan playlistResult, 1)
			go func() {
				got, err := manifest(t.Context())
				patient <- playlistResult{got, err}
			}()

			softwareResult := make(chan result, 1)
			go func() {
				session, err := handler.ensureTranscodeSessionWithToneMapMode(
					context.Background(), "play-1", "upstream-1", source, tonemap.ModeSoftware,
				)
				softwareResult <- result{session: session, err: err}
			}()
			var softwareWinner result
			select {
			case softwareWinner = <-softwareResult:
			case <-time.After(6 * time.Second):
				t.Fatal("software caller did not replace and publish while hardware was paused")
			}
			if softwareWinner.err != nil {
				t.Fatalf("software caller: %v", softwareWinner.err)
			}
			if softwareWinner.session == nil || softwareWinner.session.Opts().ToneMapMode != tonemap.ModeSoftware {
				t.Fatalf("software result = %#v, want software runtime", softwareWinner.session)
			}
			t.Cleanup(func() { handler.tm.CloseTranscodeSessionIf("upstream-1", softwareWinner.session, "") })

			if releaseOnce.CompareAndSwap(false, true) {
				close(releaseHardware)
			}
			var staleHardware result
			select {
			case staleHardware = <-hardwareResult:
			case <-time.After(3 * time.Second):
				t.Fatal("stale hardware caller did not resume")
			}
			if staleHardware.err != nil {
				t.Fatalf("stale hardware caller: %v", staleHardware.err)
			}
			if staleHardware.session != softwareWinner.session {
				t.Fatalf("stale hardware returned %#v, want software winner %#v", staleHardware.session, softwareWinner.session)
			}
			if got := store.hardwareAttempts.Load(); got != 0 {
				t.Fatalf("stale hardware persistence attempts = %d, want 0", got)
			}
			if live := handler.tm.GetTranscodeSession("upstream-1"); live != softwareWinner.session || !softwareWinner.session.IsRunning() {
				t.Fatalf("live runtime = %#v running=%v, want software winner %#v", live, softwareWinner.session.IsRunning(), softwareWinner.session)
			}
			stored, ok := store.Get("play-1")
			if !ok || stored.Recipe == nil || stored.Recipe.ToneMapMode != tonemap.ModeSoftware {
				t.Fatalf("stored recipe = %+v, found=%v, want software winner", stored.Recipe, ok)
			}
			if got, err := manifest(t.Context()); err != nil || !strings.Contains(string(got), "#EXTINF:2,\nseg_00000.m4s") {
				t.Fatalf("retry after fallback = %q, %v", got, err)
			}
			select {
			case got := <-patient:
				if got.err != nil || !strings.Contains(string(got.manifest), "#EXTINF:2,\nseg_00000.m4s") {
					t.Fatalf("waiting reader = %q, %v, want the winner's playlist", got.manifest, got.err)
				}
			case <-time.After(6 * time.Second):
				t.Fatal("waiting reader outlived the start it waited for")
			}
			confirmed, err := sessionMgr.GetSession("upstream-1")
			if err != nil || confirmed.ToneMapMode != tonemap.ModeSoftware {
				t.Fatalf("reported tone-map mode = %q, err=%v, want software", confirmed.ToneMapMode, err)
			}
		})
	}
}

func newManifestToneMapFailoverHandler(
	t *testing.T,
	failedNodeURL string,
	localFallback bool,
	fallbackNodeURLs ...string,
) (*PlaybackHandler, *nodepool.Planner, *testCompatSessionManager, *PlaybackSessionStore, PlaybackMediaSource) {
	t.Helper()

	mediaPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(mediaPath, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaPath)
	if err != nil {
		t.Fatal(err)
	}
	modifiedAt := info.ModTime()
	probeUpdatedAt := time.Now().UTC()
	file := &models.MediaFile{
		ID: 42, FilePath: mediaPath, FileSize: info.Size(), FileModifiedAt: &modifiedAt, FileHash: "hash", ProbeUpdatedAt: &probeUpdatedAt,
		Bitrate: 8_000, HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Profile: "Main 10", Width: 1920, Height: 1080, BitDepth: 10,
			VideoRange: "HDR10", VideoRangeType: "HDR10", ColorRange: "tv", PixelFormat: "yuv420p10le",
			ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		}},
	}
	version := testCompatVersion()
	version.FileID = file.ID
	version.Resolution = "1080p"
	version.Bitrate = file.Bitrate
	version.HDR = true
	version.VideoTracks = file.VideoTracks
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SupportsDirectPlay = false
	source.SupportsDirectStream = false

	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: "compat-token", RouteItemID: "item", MediaSources: []PlaybackMediaSource{source},
		UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
	})
	sessionMgr := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {
			ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: file.ID,
			PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode,
		},
	}}

	maxJobs := 1
	transcodes := nodepooltest.NewTranscodePool()
	nodes := []*nodepool.Node{{ID: 1, URL: failedNodeURL, Enabled: true, Healthy: true, MaxJobs: &maxJobs}}
	for index, nodeURL := range fallbackNodeURLs {
		nodes = append(nodes, &nodepool.Node{ID: index + 2, URL: nodeURL, Enabled: true, Healthy: true, MaxJobs: &maxJobs})
	}
	transcodes.SetNodes(nodes)
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{{ID: 3, URL: "https://proxy.example", Enabled: true, Healthy: true}})
	planner := nodepool.NewPlanner(proxies, transcodes)

	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    sessionMgr,
		fileResolver:  testCompatFileResolver{file: file},
		NodePlanner:   planner,
		SettingsRepo: stubSettingsReader{values: map[string]string{
			config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
			config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
		}},
		JWTSecret: "test-secret",
		NodeKeys:  nodeauthtest.SameKey("test-secret"),
		tm:        keyedTranscodeManager(),
	}
	if !localFallback {
		requireCompatWorkerRouting(handler)
	}
	return handler, planner, sessionMgr, store, source
}

// testPQHardwareToneMap and testPQSoftwareToneMap are the QSV OpenCL and
// BT.2390 software tone-map capabilities a host or node reports for PQ sources.
var (
	testPQHardwareToneMap = tonemap.Capability{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendQSV, Filter: tonemap.HardwareFilterOpenCL,
		SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}
	testPQSoftwareToneMap = tonemap.Capability{
		Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
		SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}
)

// useLocalToneMapFFmpeg makes handler transcode locally. Its tone-map probe
// reports probed, and its fake ffmpeg runs prelude, writes a three-segment HLS
// playlist, and keeps running. The fake ffprobe reports source's video track.
func useLocalToneMapFFmpeg(t *testing.T, handler *PlaybackHandler, source PlaybackMediaSource, prelude string, probed ...tonemap.Capability) {
	t.Helper()
	handler.compatToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		return tonemap.ProbeResult{Capabilities: append(tonemap.Capabilities(nil), probed...)}, nil
	}
	handler.TranscodeDir = t.TempDir()
	handler.FFmpegPath = filepath.Join(t.TempDir(), "ffmpeg")
	ffmpegScript := "#!/bin/sh\n" + prelude +
		"case \" $* \" in *\" -filters \"*|*\" -h \"*|*\" -f lavfi \"*) exit 0;; esac\n" +
		"out=\"\"\n" +
		"for arg in \"$@\"; do case \"$arg\" in *.m3u8) out=\"$(dirname \"$arg\")\";; esac; done\n" +
		"mkdir -p \"$out\"\n" +
		"for name in seg_00000.m4s seg_00001.m4s seg_00002.m4s; do printf segment > \"$out/$name\"; done\n" +
		"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:0\\n#EXTINF:2,\\nseg_00000.m4s\\n#EXTINF:2,\\nseg_00001.m4s\\n#EXTINF:2,\\nseg_00002.m4s\\n' > \"$out/stream.m3u8\"\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(handler.FFmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMatchingToneMapFFprobe(t, handler.FFmpegPath, source.Version.VideoTracks[0])
}

func newQSVSubtitleRetryHandler(t *testing.T) (*PlaybackHandler, PlaybackMediaSource) {
	t.Helper()
	h, _, _, _, source := newManifestToneMapFailoverHandler(t, "https://node.example", true)
	h.HWAccel = tonemap.BackendQSV
	h.cfg = &config.Config{}
	h.cfg.Playback.TranscodeEnabled = true
	h.cfg.Playback.HWDevice = filepath.Join(t.TempDir(), "gpu")
	settings := h.SettingsRepo.(stubSettingsReader).values
	settings[config.PlaybackTranscodeSoftwareToneMapSettingKey] = "false"
	settings[config.Allow4KTranscodeSettingKey] = "true"
	source.Version.VideoTracks[0].Width, source.Version.VideoTracks[0].Height = 3840, 2160
	source.TargetVideoCodec, source.TargetResolution, source.TargetBitrateKbps = "hevc", "2160p", 20_000
	source.SubtitleBurnIn, source.SubtitleCodec, source.SubtitleTrackIndex = true, "ass", 0
	hardware := testPQHardwareToneMap
	hardware.Filter = tonemap.HardwareFilterSiloOpenCL
	useLocalToneMapFFmpeg(t, h, source, `case " $* " in
  *" -filters "*) echo ' ... silo_subtitles_opencl V->V'; exit 0;;
  *" -f lavfi "*) printf 'lavfi.signalstats.YAVG=18\nlavfi.signalstats.YMAX=235\n'; exit 0;;
  *"silo_subtitles_opencl="*)
    touch "$(dirname "$0")/rejected"
    echo '[Parsed_silo_subtitles_opencl_4 @ 0x1] Cannot composite OpenCL subtitles' >&2
    exit 1;;
  *" -f hls "*) case "$*" in *silo_tonemap_opencl=*"hwdownload,format=nv12,subtitles="*) ;; *) exit 1;; esac;;
  *) exit 0;;
esac
`, hardware)
	return h, source
}

// Hardware-only playback can still draw subtitles on the CPU.
func TestEnsureTranscodeSessionRetriesSubtitlesBeforeDroppingQSV(t *testing.T) {
	h, source := newQSVSubtitleRetryHandler(t)
	live, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	defer h.tm.CloseTranscodeSessionIf("upstream-1", live, "")
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.FFmpegPath), "rejected")); err != nil || live.Opts().ToneMapMode != tonemap.ModeHardware {
		t.Fatalf("expected hardware HDR retry after subtitle failure, got %s (first attempt: %v)", live.Opts().ToneMapMode, err)
	}
}

func TestEnsureTranscodeSessionDisabledDuringSubtitleRetry(t *testing.T) {
	h, source := newQSVSubtitleRetryHandler(t)
	h.PlaybackConfig = func() config.PlaybackConfig {
		cfg := h.cfg.Playback
		_, err := os.Stat(filepath.Join(filepath.Dir(h.FFmpegPath), "rejected"))
		cfg.TranscodeEnabled = os.IsNotExist(err)
		return cfg
	}
	defer h.tm.CloseTranscodeSession("upstream-1", "")

	_, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if !errors.Is(err, errServerVideoTranscodingDisabled) {
		t.Fatalf("subtitle retry error = %v, want disabled transcoding", err)
	}
}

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

// Turn off encoding after the GPU rejects subtitles but before a CPU retry.
func TestEnsureTranscodeSessionDisabledDuringSubtitleRetry(t *testing.T) {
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
	h.compatToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{hardware}}, nil
	}
	h.TranscodeDir = t.TempDir()
	h.FFmpegPath = filepath.Join(t.TempDir(), "ffmpeg")
	const script = `#!/bin/sh
case " $* " in
  *" -filters "*) echo ' ... silo_subtitles_opencl V->V';;
  *" -f lavfi "*) printf 'lavfi.signalstats.YAVG=18\nlavfi.signalstats.YMAX=235\n';;
  *" -f hls "*)
    echo "$*" >> "$(dirname "$0")/starts"
    echo '[Parsed_silo_subtitles_opencl_4 @ 0x1] Cannot composite OpenCL subtitles' >&2
    exit 1;;
esac
`
	if err := os.WriteFile(h.FFmpegPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMatchingToneMapFFprobe(t, h.FFmpegPath, source.Version.VideoTracks[0])
	logPath := filepath.Join(filepath.Dir(h.FFmpegPath), "starts")
	h.PlaybackConfig = func() config.PlaybackConfig {
		cfg := h.cfg.Playback
		_, err := os.Stat(logPath)
		cfg.TranscodeEnabled = os.IsNotExist(err)
		return cfg
	}
	defer h.tm.CloseTranscodeSession("upstream-1", "")

	_, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	calls := readCompatFFmpegInvocations(t, logPath)
	if !errors.Is(err, errServerVideoTranscodingDisabled) || len(calls) != 1 || !strings.Contains(calls[0], "silo_subtitles_opencl=") {
		t.Fatalf("subtitle retry error = %v, starts = %d, want disabled transcoding after one GPU attempt", err, len(calls))
	}
}

// The worker rejects hardware tone mapping just as the admin disables encoding.
func TestStartRemoteTranscodeDisabledDuringToneMapRetry(t *testing.T) {
	var starts modeRecorder
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{testPQHardwareToneMap, testPQSoftwareToneMap}})
		case "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			starts.record(request.ToneMapMode)
			w.WriteHeader(http.StatusUnprocessableEntity)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(node.Close)
	h, _, _, _, source := newManifestToneMapFailoverHandler(t, node.URL, true)
	h.RecipeNodeStore = &stubRecipeNodeStore{}
	h.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{TranscodeEnabled: len(starts.snapshot()) == 0}
	}
	file, err := h.fileResolver.GetByID(t.Context(), source.FileID)
	if err != nil {
		t.Fatal(err)
	}
	err = h.startRemoteTranscode(t.Context(), "play-1", "upstream-1", source, file, 0, node.URL)
	if got := starts.snapshot(); !errors.Is(err, errServerVideoTranscodingDisabled) || len(got) != 1 || got[0] != tonemap.ModeHardware {
		t.Fatalf("worker retry error = %v, starts = %v, want disabled transcoding after one hardware attempt", err, got)
	}
}

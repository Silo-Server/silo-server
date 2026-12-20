package transcodenode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// newCapabilityTestServer builds a node whose configured ffmpeg is a script
// that records every invocation, so a test can assert nothing probed.
func newCapabilityTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ffmpeg-invocations.log")
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logPath + "\nexit 1\n"
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	cfg := &config.Config{}
	cfg.Playback.TranscodeDir = t.TempDir()
	cfg.Playback.FFmpegPath = ffmpegPath
	return &Server{watcher: newTestRuntime(cfg), nodeKey: testNodeKey, sessions: make(map[string]*playback.TranscodeSession)}, logPath
}

// newProbingTestServer builds a node whose configured ffmpeg answers every
// capability probe with success for the software backend, so the capability
// endpoint serves a report without probing the host's real ffmpeg.
func newProbingTestServer(t *testing.T) *Server {
	t.Helper()
	server := newTestServer(t)
	ffmpegPath := filepath.Join(t.TempDir(), "successful-probe.sh")
	if err := os.WriteFile(ffmpegPath, []byte("#!/bin/sh\necho tonemapx\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	server.watcher.Config().Playback.FFmpegPath = ffmpegPath
	server.watcher.Config().Playback.HWAccel = playback.HWAccelNone
	return server
}

func decodeHealth(t *testing.T, server *Server) HealthResponse {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("health status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var health HealthResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	return health
}

// Health is polled every 30 seconds per node and is the liveness signal the
// pools act on. It must publish the last snapshot's hash and nothing more: if
// it probed, a slow or wedged ffmpeg would make a live node look dead.
func TestHealthPublishesStoredCapabilityHashWithoutProbing(t *testing.T) {
	server, ffmpegLog := newCapabilityTestServer(t)

	if got := decodeHealth(t, server).CapabilitiesHash; got != "" {
		t.Fatalf("capabilities_hash = %q before any snapshot, want empty", got)
	}

	server.storeCapabilityHash("sha256:abc123")

	if got := decodeHealth(t, server).CapabilitiesHash; got != "sha256:abc123" {
		t.Fatalf("capabilities_hash = %q, want the stored snapshot hash", got)
	}
	if _, err := os.Stat(ffmpegLog); !os.IsNotExist(err) {
		contents, _ := os.ReadFile(ffmpegLog)
		t.Fatalf("health ran ffmpeg probes:\n%s", contents)
	}
}

func TestHWCapabilitiesWithholdsProgressiveRemuxWithoutNodeIdentity(t *testing.T) {
	server := newProbingTestServer(t)

	request := httptest.NewRequest(http.MethodGet, "/hw-capabilities", nil)
	nodeauthtest.Sign(t, request, testNodeKey)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code == http.StatusServiceUnavailable {
		t.Skip("this host's ffmpeg cannot answer a capability probe")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var info playback.HWAccelInfo
	if err := json.Unmarshal(recorder.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if slices.Contains(info.TransportFeatures, playback.TransportFeatureProgressiveRemuxExecutionV1) {
		t.Fatalf("transport features = %v, want progressive remux withheld without a resolved node row", info.TransportFeatures)
	}
}

// A snapshot that a transient failure produced expires and is rebuilt soon; one
// with nothing that could recover is served until the next scheduled refresh,
// so a node without a GPU does not re-probe every minute.
func TestConfiguredHardwareVerifiedSettlesOnlyRecoverableFailures(t *testing.T) {
	software := tonemap.Capability{
		Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware,
		Filter: tonemap.SoftwareFilterBT2390, SourceKinds: append(tonemap.StandardSourceKinds(), tonemap.SourcePQFullRange),
	}
	qsvToneMap := tonemap.Capability{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendQSV,
		Filter: tonemap.HardwareFilterOpenCL, SourceKinds: tonemap.StandardSourceKinds(),
	}
	softwareOnly := tonemap.Capabilities{software}
	cases := []struct {
		name       string
		configured string
		info       playback.HWAccelInfo
		want       bool
	}{
		{"no backend configured", playback.HWAccelNone,
			playback.HWAccelInfo{Resolved: playback.HWAccelNone, ToneMapCapabilities: softwareOnly}, true},
		{"auto with no device to try", playback.HWAccelAuto,
			playback.HWAccelInfo{Resolved: playback.HWAccelNone, ToneMapCapabilities: softwareOnly}, true},
		// Detection keeps an explicit backend as Resolved even with no device,
		// and lists only backends whose hardware is present.
		{"qsv configured but absent", "qsv",
			playback.HWAccelInfo{Resolved: "qsv", ToneMapCapabilities: softwareOnly}, true},
		{"nvenc present but failed its probe", "nvenc",
			playback.HWAccelInfo{Resolved: "nvenc", ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "nvenc"}}}, false},
		{"auto videotoolbox failed its probe", playback.HWAccelAuto,
			playback.HWAccelInfo{Resolved: playback.HWAccelNone, ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "videotoolbox"}}}, false},
		{"qsv device failed its probe", "qsv",
			playback.HWAccelInfo{Resolved: playback.HWAccelNone, ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "qsv", Devices: []string{"/dev/dri/renderD128"}}}}, false},
		{"auto device failed its probe", playback.HWAccelAuto,
			playback.HWAccelInfo{Resolved: playback.HWAccelNone, ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "vaapi", Devices: []string{"/dev/dri/renderD128"}}}}, false},
		{"qsv verified with hardware tone mapping", "qsv",
			playback.HWAccelInfo{Resolved: "qsv", ToneMapCapabilities: tonemap.Capabilities{software, qsvToneMap},
				DetectedBackends: []playback.DetectedBackend{{Backend: "qsv", Verified: true, Devices: []string{"/dev/dri/renderD128"}}}}, true},
		{"qsv verified but hardware tone mapping failed", "qsv",
			playback.HWAccelInfo{Resolved: "qsv", ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "qsv", Verified: true, Devices: []string{"/dev/dri/renderD128"}}}}, false},
	}
	for _, tc := range cases {
		if got := configuredHardwareVerified(tc.configured, tc.info); got != tc.want {
			t.Errorf("%s: configuredHardwareVerified = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The scheduled refresh rebuilds a missing snapshot, or one for another
// configuration, at once, and any other at its refreshAt.
func TestCapabilitySnapshotDue(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := &Server{}
	key := s.currentCapabilityKey()
	other := key
	other.ffmpegPath = "/other/ffmpeg"
	cases := []struct {
		name string
		snap *cachedTranscodeCapabilitySnapshot
		want bool
	}{
		{"none stored", nil, true},
		{"another configuration", &cachedTranscodeCapabilitySnapshot{key: other, refreshAt: now.Add(time.Hour)}, true},
		{"not yet due", &cachedTranscodeCapabilitySnapshot{key: key, refreshAt: now.Add(time.Second)}, false},
		{"due", &cachedTranscodeCapabilitySnapshot{key: key, refreshAt: now}, true},
	}
	for _, tc := range cases {
		s.cachedCapability.Store(tc.snap)
		if got := s.capabilitySnapshotDue(now); got != tc.want {
			t.Errorf("%s: capabilitySnapshotDue = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// An unsettled build that repeats the previous answer waits twice as long for
// its scheduled rebuild each time, up to the settled interval, so a backend
// this FFmpeg cannot tone map on does not re-probe every minute for good.
func TestUnsettledCapabilitySnapshotBacksOff(t *testing.T) {
	s := &Server{}
	key := s.currentCapabilityKey()
	unsettled := playback.HWAccelInfo{Resolved: playback.HWAccelNone, CapabilityHash: "same"}
	var waits []time.Duration
	for range 6 {
		before := time.Now()
		if !s.storeCapabilitySnapshotLocked(key, unsettled, "") {
			t.Fatal("snapshot for the current key was not stored")
		}
		waits = append(waits, s.cachedCapability.Load().refreshAt.Sub(before).Round(time.Minute))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, capabilitySnapshotInterval, capabilitySnapshotInterval}
	if !slices.Equal(waits, want) {
		t.Fatalf("scheduled waits = %v, want %v", waits, want)
	}
	unsettled.CapabilityHash = "changed"
	s.storeCapabilitySnapshotLocked(key, unsettled, "")
	if got := s.cachedCapability.Load().unsettledStreak; got != 0 {
		t.Fatalf("streak after a changed answer = %d, want 0", got)
	}
}

func TestHWCapabilitiesReportsPendingVulkanWithoutAnExecutor(t *testing.T) {
	s := newProbingTestServer(t)
	info := playback.HWAccelInfo{TransportFeatures: []string{playback.TransportFeaturePreparedTracksV1}}
	info.CapabilityHash = playback.ComputeCapabilityHash(info)
	info.MarkVulkanTimeout(tonemap.SourcePQ)
	s.storeCapabilitySnapshotLocked(s.currentCapabilityKey(), info, "")
	node := httptest.NewServer(s.Handler())
	defer node.Close()

	got, data, status, err := FetchHWCapabilitiesPayload(t.Context(), node.Client(), node.URL, nodeauth.TargetTranscode, nodeauthtest.NodeKey(testNodeKey))
	probe := got.ToneMapProbe()
	if err != nil || status != http.StatusOK || !slices.Contains(got.TransportFeatures, playback.TransportFeaturePreparedTracksV1) ||
		!probe.ProbePending(tonemap.PolicyHardwareOnly, tonemap.SourcePQ) {
		t.Fatalf("lost prepared tracks or pending PQ: %d, %v, %v", status, got, err)
	}
	var stored playback.HWAccelInfo
	if err := json.Unmarshal(data, &stored); err != nil || len(stored.ToneMapCapabilities) != 0 ||
		stored.VulkanTimedOut() || playback.ComputeCapabilityHash(got) != info.CapabilityHash {
		t.Fatalf("pending PQ changed the stored report: %s", data)
	}
}

// An older API caches a 200 as a settled result. Software PQ cannot satisfy
// a hardware recipe, but a verified VAAPI fallback can.
func TestHWCapabilitiesWithoutTimeoutSupport(t *testing.T) {
	s := newProbingTestServer(t)
	info := playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{
		{Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}},
	}}
	info.MarkVulkanTimeout(tonemap.SourcePQ)
	fetch := func() *httptest.ResponseRecorder {
		s.storeCapabilitySnapshotLocked(s.currentCapabilityKey(), info, "")
		req := httptest.NewRequest(http.MethodGet, "/hw-capabilities", nil)
		nodeauthtest.Sign(t, req, testNodeKey)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := fetch(); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("pending hardware PQ: got %d, want 503", rec.Code)
	}
	info.ToneMapCapabilities = append(info.ToneMapCapabilities, tonemap.Capability{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendVAAPI, Filter: tonemap.HardwareFilterVAAPI, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	})
	var got playback.HWAccelInfo
	if rec := fetch(); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil ||
		!got.ToneMapCapabilities.Supports(tonemap.ModeHardware, tonemap.SourcePQ) {
		t.Fatalf("lost the verified fallback: %d %s", rec.Code, rec.Body)
	}
}

// The worker must still answer a new client's first request while it retries
// a missing Vulkan conversion, even without the scheduled refresh loop.
func TestHWCapabilitiesServeValidatedRoutesDuringVulkanRetry(t *testing.T) {
	s := newProbingTestServer(t)
	synctest.Test(t, func(t *testing.T) {
		info := playback.HWAccelInfo{
			Resolved:          tonemap.BackendVAAPI,
			DetectedBackends:  []playback.DetectedBackend{{Backend: tonemap.BackendVAAPI, Verified: true}},
			TransportFeatures: []string{playback.TransportFeaturePreparedTracksV1},
			ToneMapCapabilities: tonemap.Capabilities{
				{Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}},
				{Mode: tonemap.ModeHardware, Backend: tonemap.BackendVAAPI, SourceKinds: []tonemap.SourceKind{tonemap.SourceSDRBT709}},
			},
		}
		info.MarkVulkanTimeout(tonemap.SourcePQ)
		s.storeCapabilitySnapshotLocked(s.currentCapabilityKey(), info, "")
		<-time.After(unsettledCapabilitySnapshotTTL)

		var builds atomic.Int32
		release := make(chan struct{}, 1)
		defer close(release)
		s.capabilityBuildAdmitted = func() {
			builds.Add(1)
			<-release
		}
		for range 2 {
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/hw-capabilities", nil)
				req.Header.Set("X-Silo-Accept-Tone-Map-Timeouts", "1")
				s.handleHWCapabilities(rec, req)
				result <- rec
			}()
			synctest.Wait()
			select {
			case rec := <-result:
				var got playback.HWAccelInfo
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil ||
					!slices.Contains(got.TransportFeatures, playback.TransportFeaturePreparedTracksV1) ||
					!got.ToneMapCapabilities.Supports(tonemap.ModeSoftware, tonemap.SourcePQ) ||
					rec.Header().Get(toneMapProbeTimeoutHeader) != string(tonemap.SourcePQ) {
					t.Fatalf("lost validated routes during retry: %d %s", rec.Code, rec.Body)
				}
			default:
				t.Fatal("the capability response waited for the Vulkan retry")
			}
		}
		if builds.Load() != 1 {
			t.Fatalf("started %d rebuilds, want one shared retry", builds.Load())
		}

		// A tick also saw the retry due, but the request finished it
		// before the tick could claim the refresh.
		release <- struct{}{}
		synctest.Wait()
		s.capabilityBuildAdmitted = func() { t.Fatal("a stale tick rebuilt the new snapshot") }
		s.refreshCapabilitySnapshot(t.Context())
	})
}

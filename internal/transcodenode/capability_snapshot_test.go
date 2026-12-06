package transcodenode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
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
		// Detection keeps an explicit backend as Resolved even with no device.
		{"qsv configured but absent", "qsv",
			playback.HWAccelInfo{Resolved: "qsv", ToneMapCapabilities: softwareOnly,
				DetectedBackends: []playback.DetectedBackend{{Backend: "qsv"}}}, true},
		{"qsv configured, nothing detected", "qsv",
			playback.HWAccelInfo{Resolved: "qsv", ToneMapCapabilities: softwareOnly}, true},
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

// The scheduled refresh rebuilds a missing or unsettled snapshot on its next
// look, whichever path stored it, and a settled one once it is
// capabilitySnapshotInterval old.
func TestCapabilitySnapshotDue(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	cases := []struct {
		name string
		snap *cachedTranscodeCapabilitySnapshot
		want bool
	}{
		{"none stored", nil, true},
		{"unsettled", &cachedTranscodeCapabilitySnapshot{builtAt: now, expiresAt: now.Add(time.Minute)}, true},
		{"settled and fresh", &cachedTranscodeCapabilitySnapshot{builtAt: now.Add(-time.Minute)}, false},
		{"settled and old", &cachedTranscodeCapabilitySnapshot{builtAt: now.Add(-capabilitySnapshotInterval)}, true},
	}
	for _, tc := range cases {
		s := &Server{}
		s.cachedCapability.Store(tc.snap)
		if got := s.capabilitySnapshotDue(now); got != tc.want {
			t.Errorf("%s: capabilitySnapshotDue = %v, want %v", tc.name, got, tc.want)
		}
	}
}

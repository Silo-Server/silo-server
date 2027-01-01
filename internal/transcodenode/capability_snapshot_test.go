package transcodenode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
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

func completeToneMapCapabilities(backend string) tonemap.Capabilities {
	allKinds := tonemap.AllSourceKinds()
	caps := tonemap.Capabilities{
		{Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterSilo, SourceKinds: allKinds},
	}
	if backend != "" && backend != playback.HWAccelNone {
		caps = append(caps, tonemap.Capability{
			Mode:        tonemap.ModeHardware,
			Backend:     backend,
			Filter:      tonemap.HardwareFilterSiloOpenCL,
			SourceKinds: allKinds,
		})
	}
	return caps
}

func partialMultiDeviceInfo(reason string) playback.HWAccelInfo {
	info := playback.HWAccelInfo{
		Resolved: "qsv",
		DetectedBackends: []playback.DetectedBackend{
			{
				Backend:  "qsv",
				Verified: true,
				Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
				Device:   "/dev/dri/renderD128",
				Reason:   reason,
			},
		},
		ToneMapCapabilities: completeToneMapCapabilities("qsv"),
	}
	info.CapabilityHash = playback.ComputeCapabilityHash(info)
	return info
}

// A configured multi-device backend with a failed secondary GPU stays servable
// (expiresAt == 0) while backing off background retries across repeated
// failures — even when FFmpeg stderr varies — and returns to the settled
// interval once the failed device recovers.
func TestStoreCapabilitySnapshotPartialMultiDeviceBackoffAndRecovery(t *testing.T) {
	server, _ := newCapabilityTestServer(t)
	server.watcher.Config().Playback.HWAccel = playback.HWAccelAuto
	server.watcher.Config().Playback.HWDevice = "/dev/dri/renderD128,/dev/dri/renderD129"
	key := server.currentCapabilityKey()

	// First partial failure: servable without 15s expiry, 1m background refresh.
	first := partialMultiDeviceInfo("/dev/dri/renderD129: [AVHWDeviceContext] device init failed")
	before := time.Now()
	if !server.storeCapabilitySnapshotLocked(key, first, "/dev/dri/renderD128") {
		t.Fatal("first storeCapabilitySnapshotLocked = false, want true")
	}
	snap1 := server.cachedCapability.Load()
	if !snap1.expiresAt.IsZero() {
		t.Fatalf("partial snapshot expiresAt = %v, want zero so valid report stays servable", snap1.expiresAt)
	}
	if snap1.unsettledStreak != 0 {
		t.Fatalf("first partial streak = %d, want 0", snap1.unsettledStreak)
	}
	if snap1.refreshAt.Before(before.Add(unsettledCapabilityRefreshInterval-time.Second)) || snap1.refreshAt.After(before.Add(unsettledCapabilityRefreshInterval+5*time.Second)) {
		t.Fatalf("first partial refreshAt = %v, want ~1m after %v", snap1.refreshAt, before)
	}
	if got, ok := server.cachedCapabilitySnapshot(key); !ok || got.CapabilityHash != first.CapabilityHash {
		t.Fatalf("cachedCapabilitySnapshot = (%+v, %v), want cached first snapshot", got, ok)
	}

	// Second partial failure with different stderr on the same device: hash stays
	// identical, streak advances, and refresh backs off to 2m.
	second := partialMultiDeviceInfo("/dev/dri/renderD129: device busy on retry")
	if second.CapabilityHash != first.CapabilityHash {
		t.Fatalf("hash changed across varying stderr: %q vs %q", first.CapabilityHash, second.CapabilityHash)
	}
	beforeSecond := time.Now()
	if !server.storeCapabilitySnapshotLocked(key, second, "/dev/dri/renderD128") {
		t.Fatal("second storeCapabilitySnapshotLocked = false, want true")
	}
	snap2 := server.cachedCapability.Load()
	if !snap2.expiresAt.IsZero() || snap2.unsettledStreak != 1 {
		t.Fatalf("second partial snapshot = {expiresAt:%v streak:%d}, want {zero, 1}", snap2.expiresAt, snap2.unsettledStreak)
	}
	wantDelay := 2 * unsettledCapabilityRefreshInterval
	if snap2.refreshAt.Before(beforeSecond.Add(wantDelay-time.Second)) || snap2.refreshAt.After(beforeSecond.Add(wantDelay+5*time.Second)) {
		t.Fatalf("second partial refreshAt = %v, want ~%v after %v", snap2.refreshAt, wantDelay, beforeSecond)
	}

	// Recovery clears Reason, changes CapabilityHash, and returns to the settled interval.
	recovered := partialMultiDeviceInfo("")
	if recovered.CapabilityHash == second.CapabilityHash {
		t.Fatal("recovered CapabilityHash matched failed hash")
	}
	beforeRecovered := time.Now()
	if !server.storeCapabilitySnapshotLocked(key, recovered, "/dev/dri/renderD128") {
		t.Fatal("recovered storeCapabilitySnapshotLocked = false, want true")
	}
	snap3 := server.cachedCapability.Load()
	if !snap3.expiresAt.IsZero() || snap3.unsettledStreak != 0 {
		t.Fatalf("recovered snapshot = {expiresAt:%v streak:%d}, want {zero, 0}", snap3.expiresAt, snap3.unsettledStreak)
	}
	if snap3.refreshAt.Before(beforeRecovered.Add(capabilitySnapshotInterval - time.Second)) {
		t.Fatalf("recovered refreshAt = %v, want settled interval >= %v", snap3.refreshAt, beforeRecovered.Add(capabilitySnapshotInterval-time.Second))
	}
}

func TestStoreCapabilitySnapshotSkipsPartialRetryWhenSingleOrUnrelated(t *testing.T) {
	tests := []struct {
		name     string
		hwAccel  string
		hwDevice string
		info     playback.HWAccelInfo
	}{
		{
			name:     "auto-discovered empty hw_device stays settled",
			hwAccel:  playback.HWAccelAuto,
			hwDevice: "",
			info:     partialMultiDeviceInfo("/dev/dri/renderD129: device busy"),
		},
		{
			name:     "unrelated backend partial failure stays settled",
			hwAccel:  "qsv",
			hwDevice: "/dev/dri/renderD128,/dev/dri/renderD129",
			info: playback.HWAccelInfo{
				Resolved: "qsv",
				DetectedBackends: []playback.DetectedBackend{
					{
						Backend:  "qsv",
						Verified: true,
						Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
						Device:   "/dev/dri/renderD128",
					},
					{
						Backend:  "vaapi",
						Verified: true,
						Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
						Device:   "/dev/dri/renderD128",
						Reason:   "/dev/dri/renderD129: driver error",
					},
				},
				ToneMapCapabilities: completeToneMapCapabilities("qsv"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newCapabilityTestServer(t)
			server.watcher.Config().Playback.HWAccel = tc.hwAccel
			server.watcher.Config().Playback.HWDevice = tc.hwDevice
			key := server.currentCapabilityKey()
			tc.info.CapabilityHash = playback.ComputeCapabilityHash(tc.info)

			before := time.Now()
			if !server.storeCapabilitySnapshotLocked(key, tc.info, "/dev/dri/renderD128") {
				t.Fatal("storeCapabilitySnapshotLocked = false, want true")
			}
			snap := server.cachedCapability.Load()
			if !snap.expiresAt.IsZero() {
				t.Fatalf("settled snapshot expiresAt = %v, want zero", snap.expiresAt)
			}
			if snap.refreshAt.Before(before.Add(capabilitySnapshotInterval - time.Second)) {
				t.Fatalf("settled snapshot refreshAt = %v, want >= %v", snap.refreshAt, before.Add(capabilitySnapshotInterval-time.Second))
			}
		})
	}
}

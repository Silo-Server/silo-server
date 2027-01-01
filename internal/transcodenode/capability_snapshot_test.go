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

// A verified multi-device backend that still carries per-device failure reasons
// must keep the capability snapshot unsettled so a transiently broken secondary
// GPU is re-probed instead of staying excluded for the full settled interval.
func TestStoreCapabilitySnapshotTreatsPartialDeviceProbeFailureAsUnsettled(t *testing.T) {
	tests := []struct {
		name         string
		hwAccel      string
		info         playback.HWAccelInfo
		wantSettled  bool
		wantVerified bool
	}{
		{
			name:    "auto mode resolved backend has partial device failure",
			hwAccel: playback.HWAccelAuto,
			info: playback.HWAccelInfo{
				Resolved: "qsv",
				DetectedBackends: []playback.DetectedBackend{
					{
						Backend:  "qsv",
						Verified: true,
						Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
						Device:   "/dev/dri/renderD128",
						Reason:   "/dev/dri/renderD129: h264_qsv smoke encode failed: device busy",
					},
				},
				ToneMapCapabilities: completeToneMapCapabilities("qsv"),
			},
			wantSettled:  false,
			wantVerified: false,
		},
		{
			name:    "explicit backend has partial device failure",
			hwAccel: "qsv",
			info: playback.HWAccelInfo{
				Resolved: "qsv",
				DetectedBackends: []playback.DetectedBackend{
					{
						Backend:  "qsv",
						Verified: true,
						Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
						Device:   "/dev/dri/renderD128",
						Reason:   "/dev/dri/renderD129: h264_qsv smoke encode failed: device busy",
					},
				},
				ToneMapCapabilities: completeToneMapCapabilities("qsv"),
			},
			wantSettled:  false,
			wantVerified: false,
		},
		{
			name:    "auto mode resolved backend clean while unchosen backend failed",
			hwAccel: playback.HWAccelAuto,
			info: playback.HWAccelInfo{
				Resolved: "qsv",
				DetectedBackends: []playback.DetectedBackend{
					{Backend: "nvenc", Verified: false, Reason: "cuda hwaccel unavailable"},
					{
						Backend:  "qsv",
						Verified: true,
						Devices:  []string{"/dev/dri/renderD128", "/dev/dri/renderD129"},
						Device:   "/dev/dri/renderD128",
					},
				},
				ToneMapCapabilities: completeToneMapCapabilities("qsv"),
			},
			wantSettled:  true,
			wantVerified: true,
		},
		{
			name:    "explicit backend clean while other backend has partial failure",
			hwAccel: "qsv",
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
						Reason:   "/dev/dri/renderD129: h264_vaapi smoke encode failed: driver error",
					},
				},
				ToneMapCapabilities: completeToneMapCapabilities("qsv"),
			},
			wantSettled:  true,
			wantVerified: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := configuredEncoderVerified(tc.hwAccel, tc.info); got != tc.wantVerified {
				t.Fatalf("configuredEncoderVerified(%q) = %v, want %v", tc.hwAccel, got, tc.wantVerified)
			}

			server, _ := newCapabilityTestServer(t)
			server.watcher.Config().Playback.HWAccel = tc.hwAccel
			server.watcher.Config().Playback.HWDevice = "/dev/dri/renderD128,/dev/dri/renderD129"
			key := server.currentCapabilityKey()
			tc.info.CapabilityHash = playback.ComputeCapabilityHash(tc.info)

			before := time.Now()
			if !server.storeCapabilitySnapshotLocked(key, tc.info, "/dev/dri/renderD128") {
				t.Fatal("storeCapabilitySnapshotLocked returned false, want true")
			}
			snap := server.cachedCapability.Load()
			if snap == nil {
				t.Fatal("cachedCapability is nil after store")
			}
			if tc.wantSettled {
				if !snap.expiresAt.IsZero() {
					t.Fatalf("settled snapshot expiresAt = %v, want zero", snap.expiresAt)
				}
				if snap.refreshAt.Before(before.Add(capabilitySnapshotInterval - time.Second)) {
					t.Fatalf("settled snapshot refreshAt = %v, want >= %v", snap.refreshAt, before.Add(capabilitySnapshotInterval-time.Second))
				}
			} else {
				if snap.expiresAt.IsZero() {
					t.Fatal("unsettled snapshot expiresAt is zero, want short expiry for partial failure retry")
				}
				if !snap.refreshAt.Before(before.Add(capabilitySnapshotInterval)) {
					t.Fatalf("unsettled snapshot refreshAt = %v, want earlier than %v", snap.refreshAt, before.Add(capabilitySnapshotInterval))
				}
			}
		})
	}
}

package playback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type hwAccelTestEnv struct {
	devDir string
	driDir string
	sysDir string
}

type fakeFFmpegProbe struct {
	cuda              bool
	qsvHWAccel        bool
	vaapiHWAccel      bool
	h264NVENC         bool
	hevcNVENC         bool
	h264QSV           bool
	hevcQSV           bool
	h264VAAPI         bool
	scaleCUDA         bool
	high10NVDEC       bool
	high10Unsupported bool
	uploadCUDA        bool
	videotoolbox      bool
	h264VT            bool
	hevcVT            bool
	smokeOK           bool
	failDevices       []string
	hang              bool
	delay             time.Duration
}

type fakeFFmpegBinary struct {
	path    string
	logPath string
}

// A proxy node reads the cluster-wide hw_device meant for the transcode nodes:
// the paths and their sysfs vendor entries are visible, but the devices cannot
// be opened. Detection must skip the probes entirely — no ffmpeg spawn, no
// alarming driver error — and say why.
func TestDetectHWAccelSkipsConfiguredDevicesItCannotOpen(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x8086")
	env.addRenderDevice(t, "renderD129", "0x8086")
	configured := filepath.Join(env.driDir, "renderD128") + "," + filepath.Join(env.driDir, "renderD129")
	for _, name := range []string{"renderD128", "renderD129"} {
		if err := os.Remove(filepath.Join(env.driDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	ffmpeg := writeFakeFFmpeg(t, fullyCapableProbe())

	info := DetectHWAccelWithFFmpeg("auto", ffmpeg.path, configured)
	if info.Resolved != HWAccelNone {
		t.Fatalf("Resolved = %q, want none", info.Resolved)
	}
	if len(info.DetectedBackends) == 0 {
		t.Fatal("DetectedBackends is empty, want skipped qsv/vaapi entries")
	}
	for _, backend := range info.DetectedBackends {
		if !backend.Skipped {
			t.Fatalf("backend %q Skipped = false, want true", backend.Backend)
		}
		if backend.Verified {
			t.Fatalf("backend %q Verified = true, want false", backend.Backend)
		}
		if !strings.Contains(backend.Reason, "not accessible") {
			t.Fatalf("backend %q Reason = %q, want an accessibility reason", backend.Backend, backend.Reason)
		}
	}
	if logData, err := os.ReadFile(ffmpeg.logPath); err == nil && len(strings.TrimSpace(string(logData))) > 0 {
		t.Fatalf("ffmpeg was spawned for inaccessible devices; log:\n%s", logData)
	}
}

// Only a missing default falls back. One that is installed and cannot run is
// kept, so its failure shows instead of another FFmpeg hiding it.
func TestResolveFFmpegPathKeepsADefaultThatCannotRun(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{fs.ErrNotExist, "found"}, {fs.ErrPermission, siloFFmpegPath}} {
		lookPath := func(string) (string, error) { return "", &exec.Error{Name: "ffmpeg", Err: tc.err} }
		got := resolveFFmpegPath(siloFFmpegPath, lookPath, func() string { return "found" }, func(string, string) {})
		if got != tc.want {
			t.Errorf("stored default with %v resolved to %q, want %q", tc.err, got, tc.want)
		}
	}
}

// The warning names the stored path and the path used, once per pair: the
// resolver runs on every playback start.
func TestFFmpegFallbackWarningIsLoggedOncePerPair(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	warned := &sync.Map{}
	warnFFmpegFallback(logger, warned, jellyfinFFmpegPath, siloFFmpegPath)
	warnFFmpegFallback(logger, warned, jellyfinFFmpegPath, siloFFmpegPath)
	warnFFmpegFallback(logger, warned, jellyfinFFmpegPath, "ffmpeg")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("logged %d lines, want 2:\n%s", len(lines), out.String())
	}
	for _, want := range []string{"level=WARN", "stored=" + jellyfinFFmpegPath, "using=" + siloFFmpegPath} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("warning %q lacks %q", lines[0], want)
		}
	}
}

// Hardware detection probes the binary playback runs: a stored default that
// is not installed must not send the probes to a missing file.
func TestHardwareProbesResolveTheStoredDefault(t *testing.T) {
	if _, err := os.Stat(jellyfinFFmpegPath); err == nil {
		t.Skip("the older package is installed on this host")
	}
	want := ResolveFFmpegPath(jellyfinFFmpegPath)
	if got := probeExecFFmpegPath(jellyfinFFmpegPath); got != want {
		t.Fatalf("probeExecFFmpegPath = %q, want %q", got, want)
	}
	if got := normalizeFFmpegPath(jellyfinFFmpegPath); got != want {
		t.Fatalf("normalizeFFmpegPath = %q, want %q", got, want)
	}
}
func successfulNVENCProbe() fakeFFmpegProbe {
	return fakeFFmpegProbe{
		cuda:       true,
		h264NVENC:  true,
		hevcNVENC:  true,
		scaleCUDA:  true,
		uploadCUDA: true,
		smokeOK:    true,
	}
}

func successfulVAAPIProbe() fakeFFmpegProbe {
	return fakeFFmpegProbe{
		vaapiHWAccel: true,
		h264VAAPI:    true,
		smokeOK:      true,
	}
}

func fullyCapableProbe() fakeFFmpegProbe {
	return fakeFFmpegProbe{
		cuda:         true,
		qsvHWAccel:   true,
		vaapiHWAccel: true,
		h264NVENC:    true,
		hevcNVENC:    true,
		h264QSV:      true,
		hevcQSV:      true,
		h264VAAPI:    true,
		scaleCUDA:    true,
		uploadCUDA:   true,
		smokeOK:      true,
	}
}

func setupHWAccelTest(t *testing.T) *hwAccelTestEnv {
	t.Helper()

	oldDRIDir := defaultDRIDir
	oldNVIDIAControlDevice := defaultNVIDIAControlDevice
	oldNVIDIADeviceGlob := defaultNVIDIADeviceGlob
	oldDXGDevice := defaultDXGDevice
	oldSysClassDRMDir := sysClassDRMDir
	oldSysBusPCIDevicesDir := sysBusPCIDevicesDir
	oldSysModuleNVIDIADir := sysModuleNVIDIADir
	oldGOOS := currentGOOS
	oldProbeTimeout := hwProbeCommandTimeout
	oldProbeNow := hwProbeNow
	resetHWProbeCacheForTest()

	tmp := t.TempDir()
	env := &hwAccelTestEnv{
		devDir: filepath.Join(tmp, "dev"),
		driDir: filepath.Join(tmp, "dev", "dri"),
		sysDir: filepath.Join(tmp, "sys", "class", "drm"),
	}
	defaultDRIDir = env.driDir
	defaultNVIDIAControlDevice = filepath.Join(env.devDir, "nvidiactl")
	defaultNVIDIADeviceGlob = filepath.Join(env.devDir, "nvidia[0-9]*")
	defaultDXGDevice = filepath.Join(env.devDir, "dxg")
	sysClassDRMDir = env.sysDir
	sysBusPCIDevicesDir = filepath.Join(tmp, "sys", "bus", "pci", "devices")
	sysModuleNVIDIADir = filepath.Join(tmp, "sys", "module", "nvidia")
	currentGOOS = "linux"
	hwProbeCommandTimeout = 200 * time.Millisecond

	if err := os.MkdirAll(env.driDir, 0o755); err != nil {
		t.Fatalf("create test dri dir: %v", err)
	}
	if err := os.MkdirAll(env.devDir, 0o755); err != nil {
		t.Fatalf("create test dev dir: %v", err)
	}

	t.Cleanup(func() {
		defaultDRIDir = oldDRIDir
		defaultNVIDIAControlDevice = oldNVIDIAControlDevice
		defaultNVIDIADeviceGlob = oldNVIDIADeviceGlob
		defaultDXGDevice = oldDXGDevice
		sysClassDRMDir = oldSysClassDRMDir
		sysBusPCIDevicesDir = oldSysBusPCIDevicesDir
		sysModuleNVIDIADir = oldSysModuleNVIDIADir
		currentGOOS = oldGOOS
		hwProbeCommandTimeout = oldProbeTimeout
		hwProbeNow = oldProbeNow
		resetHWProbeCacheForTest()
	})

	return env
}

func (e *hwAccelTestEnv) addRenderDevice(t *testing.T, name string, vendor string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.driDir, name), []byte{}, 0o600); err != nil {
		t.Fatalf("create render device: %v", err)
	}
	vendorPath := filepath.Join(e.sysDir, name, "device", "vendor")
	if err := os.MkdirAll(filepath.Dir(vendorPath), 0o755); err != nil {
		t.Fatalf("create vendor dir: %v", err)
	}
	if err := os.WriteFile(vendorPath, []byte(vendor+"\n"), 0o644); err != nil {
		t.Fatalf("write vendor file: %v", err)
	}
}

func writeFakeFFmpeg(t *testing.T, probe fakeFFmpegProbe) fakeFFmpegBinary {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	logPath := filepath.Join(dir, "probe.log")
	writeFakeFFmpegScript(t, path, logPath, probe)
	return fakeFFmpegBinary{path: path, logPath: logPath}
}

func writeFakeFFmpegScript(t *testing.T, path, logPath string, probe fakeFFmpegProbe) {
	t.Helper()

	script := "#!/bin/sh\n"
	script += fmt.Sprintf("printf '%%s\\n' \"$*\" >> %q\n", logPath)
	if probe.delay > 0 {
		script += fmt.Sprintf("sleep %.3f\n", probe.delay.Seconds())
	}
	if probe.hang {
		script += "exec sleep 2147483647\n"
	}
	script += "case \"$*\" in\n"
	script += "  *-hwaccels*)\n"
	script += "    echo 'Hardware acceleration methods:'\n"
	if probe.cuda {
		script += "    echo 'cuda'\n"
	}
	if probe.qsvHWAccel {
		script += "    echo 'qsv'\n"
	}
	if probe.vaapiHWAccel {
		script += "    echo 'vaapi'\n"
	}
	if probe.videotoolbox {
		script += "    echo 'videotoolbox'\n"
	}
	script += "    exit 0 ;;\n"
	script += "  *-encoders*)\n"
	if probe.h264NVENC {
		script += "    echo ' V..... h264_nvenc NVIDIA NVENC H.264 encoder'\n"
	}
	if probe.hevcNVENC {
		script += "    echo ' V..... hevc_nvenc NVIDIA NVENC hevc encoder'\n"
	}
	if probe.h264QSV {
		script += "    echo ' V..... h264_qsv H.264 QSV encoder'\n"
	}
	if probe.hevcQSV {
		script += "    echo ' V..... hevc_qsv HEVC QSV encoder'\n"
	}
	if probe.h264VAAPI {
		script += "    echo ' V..... h264_vaapi H.264 VAAPI encoder'\n"
	}
	if probe.h264VT {
		script += "    echo ' V..... h264_videotoolbox VideoToolbox H.264 encoder'\n"
	}
	if probe.hevcVT {
		script += "    echo ' V..... hevc_videotoolbox VideoToolbox hevc encoder'\n"
	}
	script += "    exit 0 ;;\n"
	script += "  *-filters*)\n"
	if probe.high10NVDEC {
		script += "    echo ' ... transpose_cuda V->V transpose'\n    echo ' ... silo_scale_cuda V->V scale'\n"
	}
	if probe.scaleCUDA {
		script += "    echo ' ... scale_cuda V->V GPU video scaling'\n"
	}
	if probe.uploadCUDA {
		script += "    echo ' ... hwupload V->V upload hardware frames'\n"
	}
	script += "    exit 0 ;;\n"
	if probe.high10Unsupported {
		script += "  *'data:video/h264'*) echo 'Hardware is lacking required capabilities' >&2; exit 1 ;;\n"
	} else if probe.high10NVDEC {
		script += "  *'-silo_autorotate_cuda'*'data:video/h264'*) echo '#dimensions 0: 72x128'; echo '0, 0, 0, 1, 13824, 0x7aa2e446'; echo 'frame=1'; echo 'progress=end'; exit 0 ;;\n"
	}
	for _, encoder := range []string{"h264_nvenc", "h264_qsv", "h264_vaapi", "h264_videotoolbox", "hevc_videotoolbox"} {
		script += fmt.Sprintf("  *%s*)\n", encoder)
		for _, dev := range probe.failDevices {
			quoted := strings.ReplaceAll(dev, "'", "'\\''")
			script += fmt.Sprintf("    case \"$*\" in *'%s'*) echo 'device init failed on %s for %s' >&2; exit 1 ;; esac\n", quoted, quoted, encoder)
		}
		if probe.smokeOK {
			script += "    exit 0 ;;\n"
		} else {
			script += fmt.Sprintf("    echo 'no capable devices found for %s' >&2\n", encoder)
			script += "    exit 1 ;;\n"
		}
	}
	script += "  *)\n"
	script += "    echo 'unexpected probe command' >&2\n"
	script += "    exit 1 ;;\n"
	script += "esac\n"

	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
}

// fakeFFmpegLog returns the command lines a fake ffmpeg has logged, one per
// invocation.
func fakeFFmpegLog(t *testing.T, ffmpeg fakeFFmpegBinary) string {
	t.Helper()
	data, err := os.ReadFile(ffmpeg.logPath)
	if err != nil {
		t.Fatalf("read fake ffmpeg log: %v", err)
	}
	return string(data)
}

// resetHWProbeCacheForTest clears the probe cache between cases. It delegates
// to the exported invalidation so tests exercise the same seam the re-probe
// action uses rather than a second, drifting implementation.
func resetHWProbeCacheForTest() {
	InvalidateHWProbeCache()
}

func successfulVideoToolboxProbe() fakeFFmpegProbe {
	return fakeFFmpegProbe{videotoolbox: true, h264VT: true, hevcVT: true, smokeOK: true}
}

func TestResolveHWAccelWithFFmpegDarwinAllowsH264OnlyVideoToolbox(t *testing.T) {
	setupHWAccelTest(t)
	currentGOOS = "darwin"
	ffmpeg := writeFakeFFmpeg(t, fakeFFmpegProbe{videotoolbox: true, h264VT: true, smokeOK: true})

	if got := ResolveHWAccelWithFFmpeg("auto", ffmpeg.path, ""); got != "videotoolbox" {
		t.Fatalf("ResolveHWAccelWithFFmpeg() = %q, want videotoolbox for H.264-only Mac", got)
	}
	if ok, _ := videoToolboxSupportsTargetCodec(ffmpeg.path, "hevc"); ok {
		t.Fatal("HEVC target unexpectedly accepted without hevc_videotoolbox")
	}
}

// A hardware tone-map recipe never retries as a software encode, for a live
// start or a download: changing only the encoder would drop the conversion
// graph and publish an unconverted picture tagged SDR.
func TestStartupRetryKeepsHardwareToneMapBackend(t *testing.T) {
	setupHWAccelTest(t)
	opts := TranscodeOpts{HWAccel: transcodeHWVideoToolbox, SourceVideoCodec: "hevc", TargetCodecVideo: "h264"}
	if got := StartupRetryHWAccel(opts); got != transcodeHWNone {
		t.Fatalf("ordinary VideoToolbox retry = %q, want %q", got, transcodeHWNone)
	}
	opts.ToneMapMode = tonemap.ModeHardware
	if got := StartupRetryHWAccel(opts); got != transcodeHWVideoToolbox {
		t.Fatalf("hardware tone-map retry = %q, want %q", got, transcodeHWVideoToolbox)
	}
}

type capturedProbeLogRecord struct {
	Level          string `json:"level"`
	Backend        string `json:"backend"`
	Encoder        string `json:"encoder"`
	Device         string `json:"device"`
	VerifiedDevice string `json:"verified_device"`
	Reason         string `json:"reason"`
}

func captureProbeJSONLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func parseCapturedProbeLogs(t *testing.T, data []byte) []capturedProbeLogRecord {
	t.Helper()
	var records []capturedProbeLogRecord
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec capturedProbeLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode json log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

// When probing multiple GPU devices and at least one verifies, failures on the
// remaining devices must remain visible in both DetectedBackend.Reason and
// structured warning logs rather than being silently discarded.
func TestDetectHWAccelPreservesAndLogsPartialMultiDeviceFailures(t *testing.T) {
	tests := []struct {
		name               string
		vendor             string
		configureDevices   bool
		failFirst          bool
		inaccessibleSecond bool
		wantResolved       string
		wantBackends       []string
	}{
		{
			name:             "configured multi-device second fails",
			vendor:           "0x8086",
			configureDevices: true,
			wantResolved:     transcodeHWQSV,
			wantBackends:     []string{transcodeHWQSV, transcodeHWVAAPI},
		},
		{
			name:             "configured multi-device first fails",
			vendor:           "0x8086",
			configureDevices: true,
			failFirst:        true,
			wantResolved:     transcodeHWQSV,
			wantBackends:     []string{transcodeHWQSV, transcodeHWVAAPI},
		},
		{
			name:             "discovered multi-device first fails before second passes",
			vendor:           "0x1002",
			configureDevices: false,
			failFirst:        true,
			wantResolved:     transcodeHWVAAPI,
			wantBackends:     []string{transcodeHWVAAPI},
		},
		{
			name:               "configured multi-device second inaccessible",
			vendor:             "0x8086",
			configureDevices:   true,
			inaccessibleSecond: true,
			wantResolved:       transcodeHWQSV,
			wantBackends:       []string{transcodeHWQSV, transcodeHWVAAPI},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupHWAccelTest(t)
			env.addRenderDevice(t, "renderD128", tc.vendor)
			env.addRenderDevice(t, "renderD129", tc.vendor)
			dev0 := filepath.Join(env.driDir, "renderD128")
			dev1 := filepath.Join(env.driDir, "renderD129")

			configured := ""
			if tc.configureDevices {
				configured = dev0 + "," + dev1
			}
			wantPassed := dev0
			wantFailed := dev1
			if tc.failFirst {
				wantPassed = dev1
				wantFailed = dev0
			}

			probe := fullyCapableProbe()
			if tc.inaccessibleSecond {
				if err := os.Remove(dev1); err != nil {
					t.Fatal(err)
				}
			} else {
				probe.failDevices = []string{wantFailed}
			}
			ffmpeg := writeFakeFFmpeg(t, probe)

			logs := captureProbeJSONLogs(t)
			info := DetectHWAccelWithFFmpeg(hwAccelAuto, ffmpeg.path, configured)

			if info.Resolved != tc.wantResolved {
				t.Fatalf("Resolved = %q, want %q", info.Resolved, tc.wantResolved)
			}
			if got := VerifiedHWDevices(tc.wantResolved); !slices.Equal(got, []string{wantPassed}) {
				t.Fatalf("VerifiedHWDevices(%q) = %v, want [%s]", tc.wantResolved, got, wantPassed)
			}

			wantReasonSubstr := "device init failed on " + wantFailed
			if tc.inaccessibleSecond {
				wantReasonSubstr = "not accessible"
			}

			records := parseCapturedProbeLogs(t, logs.Bytes())
			for _, backendName := range tc.wantBackends {
				idx := slices.IndexFunc(info.DetectedBackends, func(b DetectedBackend) bool {
					return b.Backend == backendName
				})
				if idx < 0 {
					t.Fatalf("missing backend %q in DetectedBackends: %+v", backendName, info.DetectedBackends)
				}
				entry := info.DetectedBackends[idx]
				if !entry.Verified {
					t.Fatalf("backend %q Verified = false, want true", backendName)
				}
				if entry.Skipped {
					t.Fatalf("backend %q Skipped = true, want false", backendName)
				}
				if entry.Device != wantPassed {
					t.Fatalf("backend %q Device = %q, want %q", backendName, entry.Device, wantPassed)
				}
				if !strings.Contains(entry.Reason, wantFailed) || !strings.Contains(entry.Reason, wantReasonSubstr) {
					t.Fatalf("backend %q Reason = %q, want failed device %q and %q", backendName, entry.Reason, wantFailed, wantReasonSubstr)
				}

				wantEncoder := hardwareEncoder(backendName)
				matchedLog := slices.ContainsFunc(records, func(rec capturedProbeLogRecord) bool {
					return rec.Level == slog.LevelWarn.String() &&
						rec.Backend == backendName &&
						rec.Encoder == wantEncoder &&
						rec.Device == wantFailed &&
						rec.VerifiedDevice == wantPassed &&
						strings.Contains(rec.Reason, wantReasonSubstr)
				})
				if !matchedLog {
					t.Fatalf("missing structured WARN log for backend=%q encoder=%q failed=%q verified=%q reason~=%q\nlogs:\n%s",
						backendName, wantEncoder, wantFailed, wantPassed, wantReasonSubstr, logs.String())
				}
			}

			if tc.inaccessibleSecond {
				if logStr := fakeFFmpegLog(t, ffmpeg); strings.Contains(logStr, dev1) {
					t.Fatalf("ffmpeg was spawned for inaccessible device %q:\n%s", dev1, logStr)
				}
			}
		})
	}
}

func TestDetectHWAccelCleanMultiDeviceLeavesReasonEmptyAndDoesNotWarn(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x8086")
	env.addRenderDevice(t, "renderD129", "0x8086")
	configured := filepath.Join(env.driDir, "renderD128") + "," + filepath.Join(env.driDir, "renderD129")
	ffmpeg := writeFakeFFmpeg(t, fullyCapableProbe())

	logs := captureProbeJSONLogs(t)
	info := DetectHWAccelWithFFmpeg(hwAccelAuto, ffmpeg.path, configured)

	for _, entry := range info.DetectedBackends {
		if !entry.Verified || entry.Reason != "" {
			t.Fatalf("clean multi-device entry = %+v, want Verified=true and empty Reason", entry)
		}
	}
	for _, rec := range parseCapturedProbeLogs(t, logs.Bytes()) {
		if rec.Level == slog.LevelWarn.String() {
			t.Fatalf("unexpected WARN log for clean multi-device probe:\n%s", logs.String())
		}
	}
}

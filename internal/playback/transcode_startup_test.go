package playback

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const startupTestManifest = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n"

// fakeStartupSession returns a session whose process has already exited
// (ready writes a manifest first) or, when running, is still starting.
func fakeStartupSession(t *testing.T, opts TranscodeOpts, outputDir string, ready, running bool) *TranscodeSession {
	t.Helper()
	session := &TranscodeSession{
		opts:                opts,
		outputDir:           outputDir,
		running:             running,
		stderr:              newBoundedTailBuffer(stderrTailMaxBytes),
		generationStartedAt: time.Now().Add(-time.Second),
		inheritedManifest:   statManifest(outputDir),
	}
	if ready {
		if err := os.WriteFile(filepath.Join(outputDir, "stream.m3u8"), []byte(startupTestManifest), 0o600); err != nil {
			t.Fatal(err)
		}
	} else if !running {
		session.waitErr = errors.New("gpu failed")
	}
	return session
}

func startupTestOpts() TranscodeOpts {
	opts := resolvedAutoOpts()
	opts.SessionID = "playback-1"
	opts.HWDevice = "gpu-0,gpu-1"
	opts.TargetCodecAudio = "aac"
	opts.SegmentDuration = 2
	return opts
}

// When no pictures reach HLS, FFmpeg can still flush a video playlist
// with zero duration and an audio-only segment. The pipeline must retry
// even if the process has already exited successfully.
func TestStartReadyTranscodeRejectsEmptyVideo(t *testing.T) {
	for _, test := range []struct {
		name, duration, media string
	}{
		{"no video", "0.000000", "audio only"},
		{"invalid duration", "NaN", "empty video"},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := startupTestOpts()
			opts.FastStart = true
			pipeline := newResolvedAutoTranscodePipeline(opts, newAutoTranscodePipelineCache())
			attempts := 0
			start := func(_ context.Context, current TranscodeOpts) (*TranscodeSession, error) {
				attempts++
				dir := t.TempDir()
				session := fakeStartupSession(t, current, dir, false, false)
				session.waitErr = nil
				duration, media := "0.042", "one frame"
				if attempts == 1 {
					duration, media = test.duration, test.media
				}
				playlist := strings.Replace(startupTestManifest, "#EXTINF:2,", "#EXTINF:"+duration+",", 1)
				writeManifestFixture(t, dir, playlist)
				if media != "" {
					if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), []byte(media), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return session, nil
			}
			session, err := StartReadyTranscode(t.Context(), pipeline, TranscodeStartup{Start: start, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			if attempts != 2 || !session.Opts().SoftwareVideoDecode {
				t.Fatalf("expected a single mixed retry, got %d attempts", attempts)
			}
		})
	}
}

func TestWaitForGenerationManifestChecksEncoderExit(t *testing.T) {
	for _, tc := range []struct {
		name, playlist string
		final          bool
	}{
		{"growing", strings.TrimSuffix(startupTestManifest, "#EXT-X-ENDLIST\n"), false},
		{"final", startupTestManifest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := startupTestOpts()
			opts.FastStart = true
			dir := t.TempDir()
			session := fakeStartupSession(t, opts, dir, false, true)
			writeManifestFixture(t, dir, tc.playlist, "seg_00000.ts")

			_, err := session.WaitForGenerationManifest(0)
			if (tc.final && !errors.Is(err, ErrManifestNotReady)) || (!tc.final && err != nil) {
				t.Errorf("while encoding: got %v, final %t", err, tc.final)
			}
			session.running = false
			session.waitErr = errors.New("decoder failed")
			_, _ = session.stderr.Write([]byte("Hardware is lacking required capabilities"))
			if _, err := session.WaitForGenerationManifest(0); !errors.Is(err, ErrTranscodeFailed) || !IsHardwareDecodeUnsupported(err) {
				t.Errorf("after failure: got %v, want a decoder retry", err)
			}
			if _, err := session.GetManifest(); err != nil {
				t.Errorf("ordinary read lost the existing segment: %v", err)
			}
		})
	}
}

// seedPreviousGeneration leaves the manifest and segment an earlier
// generation wrote into outputDir, as a restart-surviving directory holds.
func seedPreviousGeneration(t *testing.T, outputDir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for name, data := range map[string]string{"stream.m3u8": startupTestManifest, "seg_00000.ts": "segment"} {
		path := filepath.Join(outputDir, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartReadyTranscodeStopsWaitingWhenRequestEnds(t *testing.T) {
	for _, running := range []bool{true, false} {
		cache := newAutoTranscodePipelineCache()
		pipeline := newResolvedAutoTranscodePipeline(startupTestOpts(), cache)
		first := pipeline.Current()
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		var started *TranscodeSession
		start := func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
			attempts++
			started = fakeStartupSession(t, opts, t.TempDir(), false, running)
			cancel()
			return started, nil
		}

		begin := time.Now()
		_, err := StartReadyTranscode(ctx, pipeline, TranscodeStartup{Timeout: time.Minute, Start: start})
		if elapsed := time.Since(begin); elapsed > 10*time.Second {
			t.Fatalf("running=%v: startup waited %v after the request ended", running, elapsed)
		}
		var startupErr *TranscodeStartupError
		if !errors.As(err, &startupErr) {
			t.Fatalf("running=%v: error = %v, want TranscodeStartupError", running, err)
		}
		if running && !errors.Is(err, context.Canceled) {
			t.Fatalf("running=%v: error = %v, want context.Canceled cause", running, err)
		}
		if attempts != 1 {
			t.Fatalf("running=%v: attempt count = %d, want 1 (no fallback for a departed request)", running, attempts)
		}
		if started.IsRunning() {
			t.Fatalf("running=%v: abandoned attempt was not closed", running)
		}
		if got := pipeline.Current(); got.HWAccel != first.HWAccel || got.SoftwareVideoDecode != first.SoftwareVideoDecode || got.AvoidHWDevice != first.AvoidHWDevice {
			t.Fatalf("running=%v: pipeline advanced to %+v after a cancellation", running, got)
		}
		if len(cache.preferred) != 0 {
			t.Fatalf("running=%v: a cancellation must never be cached", running)
		}
	}
}

// An explicit NVENC start on a card whose NVDEC cannot decode the source
// (HEVC on a Maxwell GTX 970) failed the same way on its retry, because the
// retry changed only the render device. A decoder rejection now walks CPU
// decode with NVENC, then software; any other early exit keeps the old retry.
func TestStartReadyTranscodeRetriesDecoderRejectionOnCPU(t *testing.T) {
	const nvdecRejection = "[hevc @ 0x1] Hardware is lacking required capabilities\n" +
		"[hevc @ 0x1] Failed setup for format cuda: hwaccel initialisation returned error."
	base := startupTestOpts()
	base.HWAccel = transcodeHWNVENC
	base.HWDevice = ""
	tests := []struct {
		name      string
		policy    TranscodeStartupRetry
		stderr    string
		readyOn   int
		wantAccel []string
	}{
		{name: "mixed stage plays", policy: TranscodeStartupRetryAccelChange, stderr: nvdecRejection, readyOn: 2,
			wantAccel: []string{transcodeHWNVENC, transcodeHWNVENC}},
		{name: "software after mixed fails", policy: TranscodeStartupRetryOtherDevice, stderr: nvdecRejection,
			wantAccel: []string{transcodeHWNVENC, transcodeHWNVENC, HWAccelNone}},
		{name: "no retry policy", policy: TranscodeStartupRetryNone, stderr: nvdecRejection,
			wantAccel: []string{transcodeHWNVENC}},
		{name: "other failure keeps accel change rule", policy: TranscodeStartupRetryAccelChange, stderr: "[vost#0:0/h264_nvenc] Could not open encoder",
			wantAccel: []string{transcodeHWNVENC}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pipeline := newAutoTranscodePipeline(context.Background(), base, newAutoTranscodePipelineCache())
			if pipeline.Enabled() {
				t.Fatal("explicit nvenc must not enable the auto pipeline")
			}
			var attempts []TranscodeOpts
			start := func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
				attempts = append(attempts, opts)
				session := fakeStartupSession(t, opts, t.TempDir(), len(attempts) == tt.readyOn, false)
				_, _ = session.stderr.Write([]byte(tt.stderr))
				return session, nil
			}

			_, err := StartReadyTranscode(context.Background(), pipeline, TranscodeStartup{Timeout: time.Millisecond, Start: start, LegacyRetry: tt.policy})
			if (err == nil) != (tt.readyOn > 0) {
				t.Fatalf("error = %v, want ready on attempt %d", err, tt.readyOn)
			}
			if len(attempts) != len(tt.wantAccel) {
				t.Fatalf("attempt count = %d, want %d", len(attempts), len(tt.wantAccel))
			}
			for i, attempt := range attempts {
				if attempt.HWAccel != tt.wantAccel[i] {
					t.Fatalf("attempt %d HWAccel = %q, want %q", i, attempt.HWAccel, tt.wantAccel[i])
				}
				if wantCPUDecode := i > 0; attempt.SoftwareVideoDecode != wantCPUDecode {
					t.Fatalf("attempt %d SoftwareVideoDecode = %v, want %v", i, attempt.SoftwareVideoDecode, wantCPUDecode)
				}
			}
			if len(attempts) > 1 && !attempts[1].nvencSoftwareDecode {
				t.Fatal("CPU-decode retry must keep the NVENC encoder")
			}
		})
	}
}

func TestWaitForGenerationManifestIgnoresPreviousGenerationOutput(t *testing.T) {
	outputDir := t.TempDir()
	seedPreviousGeneration(t, outputDir)
	opts := startupTestOpts()
	opts.HWAccel = HWAccelNone

	running := fakeStartupSession(t, opts, outputDir, false, true)
	if _, err := running.WaitForGenerationManifest(time.Millisecond); !errors.Is(err, ErrManifestNotReady) {
		t.Fatalf("running WaitForGenerationManifest error = %v, want ErrManifestNotReady", err)
	}

	exited := fakeStartupSession(t, opts, outputDir, false, false)
	if _, err := exited.GetManifest(); err != nil {
		t.Fatalf("GetManifest: %v; want the directory's existing manifest", err)
	}
	if _, err := exited.WaitForGenerationManifest(time.Millisecond); !errors.Is(err, ErrTranscodeFailed) {
		t.Fatalf("exited WaitForGenerationManifest error = %v, want ErrTranscodeFailed", err)
	}

	if err := os.WriteFile(filepath.Join(outputDir, "stream.m3u8"), []byte(startupTestManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := exited.WaitForGenerationManifest(time.Millisecond); err != nil {
		t.Fatalf("WaitForGenerationManifest after this generation wrote its manifest: %v", err)
	}
}

func TestStartReadyTranscodeDoesNotDuplicateSlowProcess(t *testing.T) {
	cache := newAutoTranscodePipelineCache()
	pipeline := newResolvedAutoTranscodePipeline(startupTestOpts(), cache)
	attempts := 0
	var slow *TranscodeSession
	start := func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		attempts++
		slow = fakeStartupSession(t, opts, t.TempDir(), false, true)
		return slow, nil
	}

	_, err := StartReadyTranscode(context.Background(), pipeline, TranscodeStartup{Timeout: time.Millisecond, Start: start})
	var startupErr *TranscodeStartupError
	if !errors.As(err, &startupErr) || !startupErr.WasRunning {
		t.Fatalf("error = %v, want readiness failure of a running process", err)
	}
	if !errors.Is(err, ErrManifestNotReady) {
		t.Fatalf("error = %v, want ErrManifestNotReady cause", err)
	}
	if attempts != 1 {
		t.Fatalf("attempt count = %d, want 1", attempts)
	}
	if slow.IsRunning() {
		t.Fatal("slow fresh start was not closed at the deadline")
	}
	if len(cache.preferred) != 0 {
		t.Fatal("a timeout must never be cached")
	}
}

func TestStartReconstructTranscodeKeepsOutputForNextAttempt(t *testing.T) {
	pipeline := newResolvedAutoTranscodePipeline(startupTestOpts(), newAutoTranscodePipelineCache())
	outputDir := t.TempDir()
	servedSegment := filepath.Join(outputDir, "seg_00010.ts")
	if err := os.WriteFile(servedSegment, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The request that triggered the rebuild ends during the first attempt.
	// The rebuild serves every request waiting on it, so later attempts still
	// start. Like StartTranscode for some recipes, this seam returns a
	// canceled context's error.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	start := func(startCtx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		if err := startCtx.Err(); err != nil {
			return nil, err
		}
		attempts++
		cancel()
		if _, err := os.Stat(servedSegment); err != nil {
			t.Fatalf("attempt %d: failed attempt removed the shared output dir: %v", attempts, err)
		}
		return fakeStartupSession(t, opts, outputDir, attempts == 3, false), nil
	}

	session, err := StartReconstructTranscode(ctx, pipeline, TranscodeStartup{Timeout: time.Millisecond, Start: start})
	if err != nil {
		t.Fatalf("StartReconstructTranscode: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempt count = %d, want 3", attempts)
	}
	if got := session.Opts(); got.HWAccel != HWAccelNone || !got.SoftwareVideoDecode {
		t.Fatalf("final attempt = %+v, want software path", got)
	}
}

// gpuDecodeRejectingFFmpeg writes a fake FFmpeg that records each
// invocation's arguments under logDir. Asked to decode on the GPU, it prints
// stderr and then exits with 218, or, when keepRunning is set, keeps running
// in a child process the way FFmpeg reads on through an input its decoder
// rejects packet by packet. Without -hwaccel it writes a playable manifest and its segments,
// and runs until killed.
func gpuDecodeRejectingFFmpeg(t *testing.T, logDir, stderr string, keepRunning bool) string {
	t.Helper()
	dir := t.TempDir()
	stderrPath := filepath.Join(dir, "stderr.txt")
	manifestPath := filepath.Join(dir, "stream.m3u8")
	if err := os.WriteFile(stderrPath, []byte(stderr), 0o600); err != nil {
		t.Fatal(err)
	}
	// A fresh start waits for minManifestSegments listed, non-empty segments.
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n" +
		"#EXTINF:2,\nseg_00000.ts\n#EXTINF:2,\nseg_00001.ts\n#EXTINF:2,\nseg_00002.ts\n"
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	onGPUDecode := `cat "` + stderrPath + `" >&2; exit 218`
	if keepRunning {
		// The work runs in a child started first, as the real FFmpeg does
		// under a wrapper script, so stopping only the script would leave it
		// running.
		onGPUDecode = `sleep 30 & echo $! > "` + logDir + `/gpu-child.pid"; cat "` + stderrPath + `" >&2; wait; exit 218`
	}
	path := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
n=1
while [ -e "` + logDir + `/args-$n" ]; do n=$((n+1)); done
printf '%s\n' "$@" > "` + logDir + `/args-$n.tmp"
mv "` + logDir + `/args-$n.tmp" "` + logDir + `/args-$n"
for arg in "$@"; do
  if [ "$arg" = "-hwaccel" ]; then
    ` + onGPUDecode + `
  fi
done
for n in 0 1 2; do echo segment > "seg_0000$n.ts"; done
cp "` + manifestPath + `" stream.m3u8
while :; do sleep 0.1; done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// An explicit QSV or VAAPI start whose GPU cannot decode the source failed on
// every executor: the start-path retry only matched NVDEC's rejection, so
// a transcode node gave up and the local retry ran the same command again. The
// stderr below is FFmpeg's, from the two reports.
//   - #4319: a codec with no GPU decoder is decoded on the CPU, and the
//     VAAPI graph cannot take the frames. FFmpeg exits at once.
//   - #4279: FFmpeg's AV1 decoder has no software path, so on a GPU without
//     AV1 decode it rejects every packet and reads on. It must be stopped
//     for the retry to run before the startup wait ends.
//
// Both now move to CPU decode with the same GPU encoder.
func TestStartReadyTranscodeDecodesOnCPUWhenQSVOrVAAPICannotDecode(t *testing.T) {
	const filterRejectsCPUFrames = "Impossible to convert between the formats supported by the filter 'graph -1 input from stream 0:0' and the filter 'auto_scale_0'\n" +
		"Link 'graph -1 input from stream 0:0.default' -> 'auto_scale_0.default':\n" +
		"  Pixel formats:\n    src: yuv420p\n    dst: yuv420p\n" +
		"[vf#0:0 @ 0x1] Error reinitializing filters!\n" +
		"[vf#0:0 @ 0x1] Task finished with error code: -38 (Function not implemented)\n" +
		"[vost#0:0/hevc_vaapi @ 0x2] [enc:hevc_vaapi @ 0x3] Could not open encoder before EOF\n"
	const av1DecoderHasNoGPU = "[av1 @ 0x1] Your platform doesn't support hardware accelerated AV1 decoding.\n" +
		"[av1 @ 0x1] Failed to get pixel format.\n" +
		"[av1 @ 0x1] Get current frame error\n" +
		"[vist#0:0/av1 @ 0x2] [dec:av1 @ 0x3] Error submitting packet to decoder: Function not implemented\n" +
		"[av1 @ 0x1] No support for codec av1 profile 0.\n" +
		"[av1 @ 0x1] Failed setup for format vaapi: hwaccel initialisation returned error.\n"
	tests := []struct {
		name        string
		hwAccel     string
		codec       string
		bitDepth    int
		policy      TranscodeStartupRetry
		stderr      string
		keepRunning bool
	}{
		{name: "VAAPI node, codec without a GPU decoder", hwAccel: transcodeHWVAAPI, codec: "theora", bitDepth: 8,
			policy: TranscodeStartupRetryAccelChange, stderr: filterRejectsCPUFrames},
		{name: "VAAPI local, AV1 without a GPU decoder", hwAccel: transcodeHWVAAPI, codec: "av1", bitDepth: 10,
			policy: TranscodeStartupRetryOtherDevice, stderr: av1DecoderHasNoGPU, keepRunning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetDeviceLoad(t)
			fakeOpenableDevices(t, qsvPairDevA)
			logDir := t.TempDir()
			opts := TranscodeOpts{
				InputPath: "/nonexistent/input.mkv", OutputDir: t.TempDir(), SessionID: "decode-reject",
				SourceVideoCodec: tt.codec, SourceVideoProfile: "Main", SourceVideoBitDepth: tt.bitDepth,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "1080p",
				FFmpegPath: gpuDecodeRejectingFFmpeg(t, logDir, tt.stderr, tt.keepRunning),
				HWAccel:    tt.hwAccel, HWDevice: qsvPairDevA,
			}
			pipeline := newAutoTranscodePipeline(context.Background(), opts, newAutoTranscodePipelineCache())
			if pipeline.Enabled() {
				t.Fatalf("explicit %s must not enable the auto pipeline", tt.hwAccel)
			}

			const startupWait = 10 * time.Second
			began := time.Now()
			session, err := StartReadyTranscode(context.Background(), pipeline, TranscodeStartup{Timeout: startupWait, LegacyRetry: tt.policy})
			if err != nil {
				t.Fatalf("StartReadyTranscode: %v", err)
			}
			t.Cleanup(func() { _ = session.Close() })
			if elapsed := time.Since(began); elapsed >= startupWait/2 {
				t.Fatalf("startup took %s; the rejected GPU decode was not stopped early", elapsed)
			}
			if tt.keepRunning {
				assertProcessGone(t, filepath.Join(logDir, "gpu-child.pid"))
			}

			first := readFFmpegInvocation(t, logDir, 1)
			second := readFFmpegInvocation(t, logDir, 2)
			if !strings.Contains(first, "\n-hwaccel\n") {
				t.Fatalf("first attempt did not decode on the GPU:\n%s", first)
			}
			if strings.Contains(second, "\n-hwaccel\n") {
				t.Fatalf("retry decoded on the GPU again:\n%s", second)
			}
			if got := session.Opts(); got.HWAccel != tt.hwAccel || !got.SoftwareVideoDecode {
				t.Fatalf("running attempt = %s with CPU decode %v, want %s with CPU decode", got.HWAccel, got.SoftwareVideoDecode, tt.hwAccel)
			}
			if _, err := os.Stat(filepath.Join(logDir, "args-3")); err == nil {
				t.Fatal("startup ran a third attempt after the CPU-decode retry produced a manifest")
			}
		})
	}
}

// assertProcessGone fails unless the process whose pid pidFile holds has
// exited. Where nothing reaps orphans, a killed child stays a zombie, which
// procgrouptest.RequireExited counts as exited.
func assertProcessGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(pidFile), err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", data, err)
	}
	procgrouptest.RequireExited(t, pid)
}

// Windows Media Video 7 and 8 and the Microsoft MPEG-4 variants have no GPU
// decoder in FFmpeg, so they are planned on CPU decode. WMV3 is VC-1, which
// NVIDIA and most Intel GPUs decode, and keeps GPU decode.
func TestRequiresSoftwareVideoDecodeForCodecsWithoutGPUDecoder(t *testing.T) {
	for codec, want := range map[string]bool{
		"wmv1": true, "wmv2": true, " WMV2 ": true, "msmpeg4v1": true, "msmpeg4v2": true, "msmpeg4v3": true, "msmpeg4": true,
		"wmv3": false, "vc1": false, "h264": false, "hevc": false, "av1": false, "": false,
	} {
		if got := RequiresSoftwareVideoDecode(codec, "", 8); got != want {
			t.Errorf("RequiresSoftwareVideoDecode(%q) = %v, want %v", codec, got, want)
		}
	}
}

// A startup whose overlay_cuda composite failed retries on the same GPU decode
// and encoder with the subtitle composited on the CPU. An SDR attempt then
// walks the decode fallback; a tone-mapped one, whose graph names its
// executor, stops there.
func TestSoftwareDecodeRetryPipelineAnswersAFailedGPUComposite(t *testing.T) {
	sdr := TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "composite-retry",
		SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		nvencOverlayCUDAState: nvencOverlayCUDAEnabled,
	}
	stderr := "Impossible to convert between the formats supported by the filter 'Parsed_hwupload_13' and the filter 'auto_scale_0'\n" +
		"[fc#0 @ 0x1] Error reinitializing filters!\n"
	cause := classifyGenerationFailure(errors.New("exit status 218"), sdr, stderr)
	if !errors.Is(cause, ErrGPUCompositeFailed) {
		t.Fatalf("a failed overlay_cuda graph was not classified as ErrGPUCompositeFailed: %v", cause)
	}

	pipeline := NewSoftwareDecodeRetryPipeline(sdr, cause)
	first := pipeline.Current()
	if !pipeline.Enabled() || !first.gpuCompositeFailed || first.SoftwareVideoDecode {
		t.Fatalf("first retry = enabled %v, CPU composite %v, CPU decode %v; want the CPU composite on GPU decode",
			pipeline.Enabled(), first.gpuCompositeFailed, first.SoftwareVideoDecode)
	}
	if joined := strings.Join(buildFFmpegArgs(first), " "); strings.Contains(joined, "overlay_cuda") || !strings.Contains(joined, "-hwaccel cuda") {
		t.Fatalf("first retry should composite on the CPU and keep GPU decode:\n%s", joined)
	}
	if !pipeline.AdvanceAfterFailure("") || !pipeline.Current().SoftwareVideoDecode {
		t.Fatal("an SDR composite retry that fails again should move on to CPU decode")
	}
	// The retry's own failure is no longer a GPU composite failure.
	if errors.Is(classifyGenerationFailure(errors.New("exit status 218"), first, stderr), ErrGPUCompositeFailed) {
		t.Fatal("a CPU-composite generation was classified as a GPU composite failure")
	}

	hdr := sdr
	hdr.SourceVideoCodec, hdr.SourceVideoBitDepth = "hevc", 10
	hdr.ToneMapPolicy, hdr.ToneMapMode = tonemap.PolicyHardwareOnly, tonemap.ModeHardware
	hdr.ToneMapSourceKind, hdr.ToneMapFilter = tonemap.SourcePQ, tonemap.HardwareFilterCUDA
	hdr.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
	hdrPipeline := NewSoftwareDecodeRetryPipeline(hdr, classifyGenerationFailure(errors.New("exit status 218"), hdr, stderr))
	if !hdrPipeline.Enabled() || !hdrPipeline.Current().gpuCompositeFailed {
		t.Fatal("a tone-mapped start whose overlay_cuda graph failed should retry on the CPU composite")
	}
	if hdrPipeline.AdvanceAfterFailure("") {
		t.Fatal("a tone-mapped composite retry must not move to another decode path")
	}

	// The same stderr from a generation that never used overlay_cuda keeps the
	// decoder-rejection retry.
	plain := sdr
	plain.nvencOverlayCUDAState = nvencOverlayCUDADisabled
	if errors.Is(classifyGenerationFailure(errors.New("exit status 218"), plain, stderr), ErrGPUCompositeFailed) {
		t.Fatal("a generation without overlay_cuda was classified as a GPU composite failure")
	}
}

// A failed render can leave a plausible playlist before the monitor
// learns its exit status. Both attempts need complete media and a clean
// exit for a final playlist, even on a movie shorter than one segment.
func TestVulkanQueueStartupFallback(t *testing.T) {
	for _, outcome := range []string{"short movie", "late error", "missing first", "expired", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := vulkanQueueStartupOpts(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var attempts int
				start := func(_ context.Context, attempt TranscodeOpts) (*TranscodeSession, error) {
					attempts++
					args := strings.Join(appendHWAccelArgs(nil, attempt), " ")
					if !strings.Contains(args, "-abort_on partial_hls") {
						t.Error("a failed encoder could publish a partial tail")
					}
					if attempts == 1 {
						if !strings.Contains(toneMapScaleFilter(attempt), ":silo_amd_queue=1,format=vulkan") {
							t.Fatal("first attempt did not queue the render")
						}
						attempt.HWDevice = "gpu-1"
						return fakeStartupSession(t, attempt, opts.OutputDir, false, false), nil
					}
					if attempts != 2 || attempt.HWDevice != "gpu-1" ||
						!strings.Contains(toneMapScaleFilter(attempt), tonemap.VulkanFilter(tonemap.SourcePQ, 0)) {
						t.Fatal("expected one ordinary retry on the selected device")
					}
					if err := os.Mkdir(opts.OutputDir, 0o700); err != nil {
						t.Fatalf("failed generation survived the retry: %v", err)
					}
					session := fakeStartupSession(t, attempt, opts.OutputDir, false, true)
					name := "seg_00000.m4s"
					switch outcome {
					case "missing first":
						name = "seg_00001.m4s"
					case "expired":
						<-time.After(2 * time.Second)
					case "canceled":
						cancel()
					}
					playlist := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0.5,\n" + name + "\n#EXT-X-ENDLIST\n"
					for file, data := range map[string]string{"stream.m3u8": playlist, name: "media", "init.mp4": "init"} {
						if err := os.WriteFile(filepath.Join(opts.OutputDir, file), []byte(data), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					session.done = make(chan struct{})
					time.AfterFunc(10*time.Millisecond, func() {
						session.mu.Lock()
						session.running = false
						if outcome == "late error" {
							session.waitErr = errors.New("failed after publishing")
						}
						session.mu.Unlock()
						if outcome == "short movie" {
							// Exit logging can block after recording success.
							<-time.After(2 * time.Second)
						}
						close(session.done)
					})
					return session, nil
				}
				s, err := StartReadyTranscode(ctx, NewAutoTranscodePipeline(ctx, opts), TranscodeStartup{Start: start, Timeout: time.Second})
				if s != nil {
					_ = s.Close()
				}
				if attempts != 2 || (err == nil) != (outcome == "short movie") {
					t.Fatalf("%d attempts, startup error %v", attempts, err)
				}
			})
		})
	}
}

func vulkanQueueStartupOpts(t *testing.T) TranscodeOpts {
	t.Helper()
	return TranscodeOpts{
		SessionID: "vulkan-start", OutputDir: t.TempDir(), InputPath: "film.mkv", FastStart: true,
		HWAccel: transcodeHWVAAPI, HWDevice: "gpu-1", ExecutionMode: "integrated",
		SourceVideoCodec: transcodeCodecHEVC, SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10, SourceVideoProgressive: true,
		SourceVideoWidth: 3840, SourceVideoHeight: 2160, TargetResolution: "2160p",
		TargetCodecVideo: transcodeCodecHEVC, TargetCodecAudio: "aac", TargetBitrateKbps: 20000,
		ToneMapMode: tonemap.ModeHardware, ToneMapFilter: tonemap.HardwareFilterLibplacebo, ToneMapSourceKind: tonemap.SourcePQ,
		ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
	}
}

func TestInitialStartSecondsWholeTitlePlannedCopy(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-write a 10-segment (20s) keyframe plan record so StartTranscode adopts
	// it without running ffprobe on a real media file.
	durations := make([]float64, 10)
	keys := make([]float64, 10)
	firstKey := make([]int, 10)
	for i := range 10 {
		durations[i] = 2.0
		keys[i] = float64(2 * i)
		firstKey[i] = i
	}
	record, err := json.Marshal(map[string]any{
		"planned":     true,
		"input_start": 0.0,
		"durations":   durations,
		"keyframes":   keys,
		"first_key":   firstKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "keyframe-plan.json"), record, 0o600); err != nil {
		t.Fatal(err)
	}

	argsLog := filepath.Join(dir, "ffmpeg.args")
	startedFlag := filepath.Join(dir, "ffmpeg.started")
	fakeFFmpeg := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + strconv.Quote(argsLog) + "\ntouch " + strconv.Quote(startedFlag) + "\ncat >/dev/null\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	session, err := StartTranscode(t.Context(), TranscodeOpts{
		SessionID:             "planned-mid-start",
		FFmpegPath:            fakeFFmpeg,
		InputPath:             "http://127.0.0.1:1/src/" + strings.Repeat("0", 32),
		OutputDir:             outDir,
		SourceVideoCodec:      "h264",
		TargetCodecVideo:      "copy",
		TargetCodecAudio:      "copy",
		SegmentDuration:       2,
		TotalDuration:         20,
		KeyframePlaylist:      true,
		StreamOriginSeconds:   0,
		InitialStartSeconds:   10.5, // falls in segment 5 ([10.0, 12.0))
		CopyFMP4RecipeVersion: CopyFMP4RecipeVersion,
	})
	if err != nil {
		t.Fatalf("StartTranscode: %v", err)
	}
	defer func() { _ = session.Close() }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFlag); err == nil {
			break
		}
		<-time.After(10 * time.Millisecond)
	}
	if session.Opts().StartSegmentNumber != 5 {
		t.Fatalf("initial StartSegmentNumber = %d, want 5", session.Opts().StartSegmentNumber)
	}
	recipe := session.RecipeOpts()
	if recipe.StartSegmentNumber != 0 || recipe.SeekSeconds != 0 {
		t.Fatalf("RecipeOpts() moved whole-title origin: start=%d seek=%.3f, want 0/0", recipe.StartSegmentNumber, recipe.SeekSeconds)
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read ffmpeg args: %v", err)
	}
	if !strings.Contains(string(loggedArgs), "-ss ") {
		t.Fatalf("expected direct -ss launch for InitialStartSeconds=10.5, got:\n%s", loggedArgs)
	}
}

func TestWatchDirRenameInotifyWakesAndCleansUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux inotify test")
	}
	dir := t.TempDir()
	slotsBefore := len(playlistWatches)
	stop := make(chan struct{})
	ready := watchDirRename(dir, "seg_00000.ts", stop, 5*time.Second)
	if ready == nil {
		t.Fatal("expected non-nil inotify wakeup channel on Linux")
	}

	// Unrelated rename should not trigger the target watcher.
	otherTmp := filepath.Join(dir, "other.tmp")
	if err := os.WriteFile(otherTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(otherTmp, filepath.Join(dir, "other.ts")); err != nil {
		t.Fatal(err)
	}

	// Atomic rename of target file wakes ready promptly.
	tmpFile := filepath.Join(dir, "seg_00000.ts.tmp")
	if err := os.WriteFile(tmpFile, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := os.Rename(tmpFile, filepath.Join(dir, "seg_00000.ts")); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ready:
		if !ok {
			t.Fatal("ready channel closed before wakeup")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("inotify wakeup took %s, want immediate", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for inotify rename wakeup")
	}

	// Closing stop terminates the watcher goroutine and releases its slot immediately.
	close(stop)
	select {
	case _, ok := <-ready:
		if ok {
			// Drain any buffered wakeup, then wait for close.
			select {
			case <-ready:
			case <-time.After(time.Second):
				t.Fatal("watcher did not close after stop")
			}
		}
	case <-time.After(time.Second):
		t.Fatal("watcher goroutine did not exit after stop")
	}
	if got := len(playlistWatches); got > slotsBefore {
		t.Fatalf("playlistWatches slot leak: before=%d after=%d", slotsBefore, got)
	}

	// WaitForOpenSegmentContext wakes promptly when target file is atomically renamed.
	waitDir := t.TempDir()
	session := &TranscodeSession{
		outputDir: waitDir,
		running:   true,
	}
	go func() {
		<-time.After(15 * time.Millisecond)
		tmp := filepath.Join(waitDir, "seg_00001.ts.tmp")
		_ = os.WriteFile(tmp, []byte("segment-data"), 0o600)
		_ = os.Rename(tmp, filepath.Join(waitDir, "seg_00001.ts"))
	}()
	lease, err := session.WaitForOpenSegmentContext(t.Context(), "seg_00001.ts", 2*time.Second)
	if err != nil {
		t.Fatalf("WaitForOpenSegmentContext: %v", err)
	}
	_ = lease.Close()
}

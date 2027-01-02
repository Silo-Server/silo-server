package playback

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestSelectStartupRamp(t *testing.T) {
	base := TranscodeOpts{
		TargetCodecVideo: "h264",
		TargetCodecAudio: "aac",
		SegmentDuration:  2,
		TotalDuration:    120,
		FastStart:        true,
		SourceFrameRate:  23.976,
	}

	t.Run("fresh 24p starts at slot 0 in half-second mode", func(t *testing.T) {
		mode, slot := selectStartupRamp(base)
		if mode != StartupRampHalfSecond || slot != 0 {
			t.Fatalf("selectStartupRamp(24p) = (%d, %d), want (%d, 0)", mode, slot, StartupRampHalfSecond)
		}
	})

	t.Run("fresh 60p starts in quarter-second mode", func(t *testing.T) {
		opts := base
		opts.SourceFrameRate = 59.94
		mode, slot := selectStartupRamp(opts)
		if mode != StartupRampQuarterSecond || slot != 0 {
			t.Fatalf("selectStartupRamp(60p) = (%d, %d), want (%d, 0)", mode, slot, StartupRampQuarterSecond)
		}
	})

	t.Run("fresh 48p threshold uses quarter-second mode", func(t *testing.T) {
		opts := base
		opts.SourceFrameRate = 48
		mode, slot := selectStartupRamp(opts)
		if mode != StartupRampQuarterSecond || slot != 0 {
			t.Fatalf("selectStartupRamp(48p) = (%d, %d), want (%d, 0)", mode, slot, StartupRampQuarterSecond)
		}
	})

	t.Run("mid-file resume places ramp at StartSegmentNumber", func(t *testing.T) {
		opts := base
		opts.StartSegmentNumber = 15
		opts.SeekSeconds = 30.0
		mode, slot := selectStartupRamp(opts)
		if mode != StartupRampHalfSecond || slot != 15 {
			t.Fatalf("selectStartupRamp(resume) = (%d, %d), want (%d, 15)", mode, slot, StartupRampHalfSecond)
		}
	})

	t.Run("misaligned resume seek disables ramp", func(t *testing.T) {
		opts := base
		opts.StartSegmentNumber = 15
		opts.SeekSeconds = 31.2
		mode, slot := selectStartupRamp(opts)
		if mode != StartupRampNone || slot != 0 {
			t.Fatalf("selectStartupRamp(misaligned) = (%d, %d), want (0, 0)", mode, slot)
		}
	})

	t.Run("preserves existing ramp on reconstruct or restart", func(t *testing.T) {
		opts := base
		opts.FastStart = false
		opts.Reconstructed = true
		opts.StartupRampMode = StartupRampHalfSecond
		opts.StartupRampSlot = 7
		mode, slot := selectStartupRamp(opts)
		if mode != StartupRampHalfSecond || slot != 7 {
			t.Fatalf("selectStartupRamp(reconstruct) = (%d, %d), want (%d, 7)", mode, slot, StartupRampHalfSecond)
		}
	})

	disabledCases := []struct {
		name   string
		mutate func(*TranscodeOpts)
	}{
		{"FastStart false", func(o *TranscodeOpts) { o.FastStart = false }},
		{"Reconstructed", func(o *TranscodeOpts) { o.Reconstructed = true }},
		{"copy video", func(o *TranscodeOpts) { o.TargetCodecVideo = "copy" }},
		{"audio only", func(o *TranscodeOpts) { o.AudioOnly = true }},
		{"prepared file", func(o *TranscodeOpts) { o.preparedFileEncode = true }},
		{"segment duration 1", func(o *TranscodeOpts) { o.SegmentDuration = 1 }},
		{"unknown duration", func(o *TranscodeOpts) { o.TotalDuration = 0 }},
		{"single segment clip", func(o *TranscodeOpts) { o.TotalDuration = 2.0 }},
		{"partial final slot", func(o *TranscodeOpts) { o.TotalDuration = 11.0; o.StartSegmentNumber = 5; o.SeekSeconds = 10.0 }},
		{"oversized synthetic bound", func(o *TranscodeOpts) { o.TotalDuration = float64(maxSyntheticManifestSegments) * 2 }},
	}
	for _, tc := range disabledCases {
		t.Run("disabled/"+tc.name, func(t *testing.T) {
			opts := base
			tc.mutate(&opts)
			mode, slot := selectStartupRamp(opts)
			if mode != StartupRampNone || slot != 0 {
				t.Fatalf("selectStartupRamp(%s) = (%d, %d), want (0, 0)", tc.name, mode, slot)
			}
		})
	}
}

func TestStartupTimelineGeometry(t *testing.T) {
	cases := []struct {
		name          string
		segDur        int
		totalDuration float64
		mode          int
		slot          int
		wantParts     []float64
		wantCount     int
	}{
		{
			name: "mode 1 slot 0 segDur 2", segDur: 2, totalDuration: 10.5,
			mode: StartupRampHalfSecond, slot: 0,
			wantParts: []float64{0.5, 0.5, 1.0}, wantCount: 8,
		},
		{
			name: "mode 1 slot 3 segDur 2", segDur: 2, totalDuration: 10.5,
			mode: StartupRampHalfSecond, slot: 3,
			wantParts: []float64{0.5, 0.5, 1.0}, wantCount: 8,
		},
		{
			name: "mode 2 slot 0 segDur 2", segDur: 2, totalDuration: 10.0,
			mode: StartupRampQuarterSecond, slot: 0,
			wantParts: []float64{0.25, 0.25, 0.5, 1.0}, wantCount: 8,
		},
		{
			name: "mode 2 slot 2 segDur 4", segDur: 4, totalDuration: 20.0,
			mode: StartupRampQuarterSecond, slot: 2,
			wantParts: []float64{0.25, 0.25, 0.5, 1.0, 2.0}, wantCount: 9,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := buildStartupTimeline(tc.segDur, tc.totalDuration, tc.mode, tc.slot)
			if !tl.Active() {
				t.Fatal("expected timeline to be active")
			}
			if !slices.Equal(tl.RampParts(), tc.wantParts) {
				t.Fatalf("RampParts() = %v, want %v", tl.RampParts(), tc.wantParts)
			}
			if got := tl.TotalSegmentCount(); got != tc.wantCount {
				t.Fatalf("TotalSegmentCount() = %d, want %d", got, tc.wantCount)
			}
			if got := tl.RampEndSegment(); got != tc.slot+len(tc.wantParts) {
				t.Fatalf("RampEndSegment() = %d, want %d", got, tc.slot+len(tc.wantParts))
			}

			var cursor float64
			for seg := range tc.wantCount {
				start, dur := tl.SegmentRange(seg)
				if math.Abs(start-cursor) > 1e-9 {
					t.Fatalf("seg %d start = %v, want %v", seg, start, cursor)
				}
				if dur <= 0 {
					t.Fatalf("seg %d dur = %v, want > 0", seg, dur)
				}
				// Midpoint and near-start/near-end must map back to seg.
				for _, probe := range []float64{start + 1e-6, start + dur/2, start + dur - 1e-6} {
					if gotSeg := tl.SegmentAtTime(probe); gotSeg != seg {
						t.Fatalf("SegmentAtTime(%.6f) = %d, want %d (seg range [%.3f, %.3f))", probe, gotSeg, seg, start, start+dur)
					}
				}
				cursor += dur
			}
			if math.Abs(cursor-tc.totalDuration) > 1e-9 {
				t.Fatalf("total covered duration = %.6f, want %.6f", cursor, tc.totalDuration)
			}
		})
	}
}

func TestStartupTimelineForceKeyFramesAndEncoderGOP(t *testing.T) {
	tl1 := buildStartupTimeline(2, 60, StartupRampHalfSecond, 0)
	if got := tl1.HLSTimeForRun(0); got != "0.4" {
		t.Fatalf("mode 1 HLSTimeForRun(0) = %q, want 0.4", got)
	}
	if got := tl1.ForceKeyFramesExpr(0); got != "expr:if(lt(n_forced,3),gte(t,n_forced*0.5),gte(t,(n_forced-2)*2))" {
		t.Fatalf("mode 1 expr = %q", got)
	}
	if tl1.RampActiveForRun(3) {
		t.Fatal("mode 1 should not be ramp-active after ramp slot")
	}
	if got := tl1.HLSTimeForRun(3); got != "2" {
		t.Fatalf("mode 1 post-ramp HLSTimeForRun(3) = %q, want 2", got)
	}
	if got := tl1.ForceKeyFramesExpr(3); got != "expr:gte(t,n_forced*2)" {
		t.Fatalf("mode 1 post-ramp expr = %q", got)
	}

	tl2 := buildStartupTimeline(2, 60, StartupRampQuarterSecond, 5)
	if got := tl2.HLSTimeForRun(5); got != "0.2" {
		t.Fatalf("mode 2 HLSTimeForRun(5) = %q, want 0.2", got)
	}
	if got := tl2.ForceKeyFramesExpr(5); got != "expr:if(lt(n_forced,3),gte(t,n_forced*0.25),if(eq(n_forced,3),gte(t,1),gte(t,(n_forced-3)*2)))" {
		t.Fatalf("mode 2 expr = %q", got)
	}
	// Restart before ramp slot (startSeg=3 < slot=5) emits constant-size offset expr.
	beforeExpr := tl2.ForceKeyFramesExpr(3)
	if !strings.HasPrefix(beforeExpr, "expr:if(lt(n_forced,2),gte(t,n_forced*2),") ||
		!strings.Contains(beforeExpr, "if(eq(n_forced,2),gte(t,4),") ||
		!strings.Contains(beforeExpr, "if(eq(n_forced,3),gte(t,4.25),") ||
		!strings.Contains(beforeExpr, "if(eq(n_forced,4),gte(t,4.5),") ||
		!strings.Contains(beforeExpr, "if(eq(n_forced,5),gte(t,5),gte(t,(n_forced-3)*2)") {
		t.Fatalf("unexpected pre-ramp expr: %s", beforeExpr)
	}
	// Restart inside ramp slot (startSeg=6 => remaining parts [0.25, 0.5, 1.0]).
	insideExpr := tl2.ForceKeyFramesExpr(6)
	if insideExpr != "expr:if(eq(n_forced,0),gte(t,0),if(eq(n_forced,1),gte(t,0.25),if(eq(n_forced,2),gte(t,0.75),gte(t,1.75+(n_forced-3)*2))))" {
		t.Fatalf("unexpected mid-ramp expr: %s", insideExpr)
	}

	// Verify buildFFmpegArgs pads GOP above SegmentDuration across backends
	// whenever a ramp run is active so automatic GOP never injects stray IDRs.
	for _, tc := range []struct {
		name      string
		hwAccel   string
		codec     string
		toneMap   bool
		wantToken []string
	}{
		{
			name: "CPU h264 SDR", hwAccel: transcodeHWNone, codec: "h264",
			wantToken: []string{"-hls_time 0.4", "-g 72 -keyint_min 72", "sync-lookahead=4:"},
		},
		{
			name: "CPU hevc SDR", hwAccel: transcodeHWNone, codec: "hevc",
			wantToken: []string{"-hls_time 0.4", "keyint=72:min-keyint=1:scenecut=0:open-gop=0:"},
		},
		{
			name: "CPU hevc HDR", hwAccel: transcodeHWNone, codec: "hevc", toneMap: true,
			wantToken: []string{"-hls_time 0.4", "keyint=72:min-keyint=1:scenecut=0:open-gop=0:"},
		},
		{
			name: "NVENC h264 SDR", hwAccel: transcodeHWNVENC, codec: "h264",
			wantToken: []string{"-hls_time 0.4", "-g 72 -keyint_min 72", "-forced-idr 1"},
		},
		{
			name: "QSV hevc SDR", hwAccel: transcodeHWQSV, codec: "hevc",
			wantToken: []string{"-hls_time 0.4", "-g 72 -keyint_min 72", "-forced_idr 1"},
		},
		{
			name: "VAAPI h264 SDR", hwAccel: transcodeHWVAAPI, codec: "h264",
			wantToken: []string{"-hls_time 0.4", "-g 72 -keyint_min 72"},
		},
		{
			name: "VideoToolbox h264 SDR", hwAccel: transcodeHWVideoToolbox, codec: "h264",
			wantToken: []string{"-hls_time 0.4", "-g 72 -keyint_min 72"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := TranscodeOpts{
				InputPath:        "/media/movie.mkv",
				OutputDir:        t.TempDir(),
				FFmpegPath:       videoToolboxTestFFmpegFor(t, tc.hwAccel),
				HWAccel:          tc.hwAccel,
				TargetCodecVideo: tc.codec,
				TargetCodecAudio: "aac",
				SegmentDuration:  2,
				TotalDuration:    120,
				SourceFrameRate:  24,
				StartupRampMode:  StartupRampHalfSecond,
				StartupRampSlot:  0,
			}
			if tc.toneMap {
				opts.ToneMapPolicy = tonemap.PolicySoftwareOnly
				opts.ToneMapMode = tonemap.ModeSoftware
				opts.ToneMapSourceKind = tonemap.SourcePQ
				opts.ToneMapFilter = tonemap.SoftwareFilterSilo
				opts.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
			}
			joined := strings.Join(buildFFmpegArgs(opts), " ")
			for _, tok := range tc.wantToken {
				if !strings.Contains(joined, tok) {
					t.Fatalf("%s args missing %q:\n%s", tc.name, tok, joined)
				}
			}
		})
	}
}

func TestStartupRampManifestSeekResumeRecipeAndSubtitles(t *testing.T) {
	opts := TranscodeOpts{
		SessionID:          "ramp-sync",
		InputPath:          "/media/movie.mkv",
		OutputDir:          t.TempDir(),
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
		SegmentDuration:    2,
		TotalDuration:      12.0,
		StartSegmentNumber: 2,
		SeekSeconds:        4.0,
		StartupRampMode:    StartupRampHalfSecond,
		StartupRampSlot:    2,
		SubtitleRendition:  true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "subrip",
	}

	// RecipeCard JSON round-trip preserves StartupRampMode and StartupRampSlot.
	card := NewRecipeCard(1, "prof-1", 42, "", opts)
	wire, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RecipeCard
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.StartupRampMode != StartupRampHalfSecond || decoded.StartupRampSlot != 2 {
		t.Fatalf("RecipeCard round-trip lost ramp: mode=%d slot=%d", decoded.StartupRampMode, decoded.StartupRampSlot)
	}
	rebuiltOpts := decoded.TranscodeOpts(t.TempDir(), "", nil)
	if rebuiltOpts.StartupRampMode != StartupRampHalfSecond || rebuiltOpts.StartupRampSlot != 2 {
		t.Fatalf("RecipeCard.TranscodeOpts lost ramp: mode=%d slot=%d", rebuiltOpts.StartupRampMode, rebuiltOpts.StartupRampSlot)
	}

	// Expected segment grid for TotalDuration=12, segDur=2, Mode 1 at slot 2:
	// seg 0: [0.0, 2.0)  seg 1: [2.0, 4.0)
	// seg 2: [4.0, 4.5)  seg 3: [4.5, 5.0)  seg 4: [5.0, 6.0)
	// seg 5: [6.0, 8.0)  seg 6: [8.0, 10.0) seg 7: [10.0, 12.0)
	wantRanges := [][2]float64{
		{0, 2}, {2, 2},
		{4, 0.5}, {4.5, 0.5}, {5, 1},
		{6, 2}, {8, 2}, {10, 2},
	}

	session := &TranscodeSession{opts: opts}
	manifest, err := session.GenerateFullManifest("segment/", "")
	if err != nil {
		t.Fatalf("GenerateFullManifest: %v", err)
	}
	if strings.Contains(string(manifest), "#EXT-X-DISCONTINUITY") {
		t.Fatalf("single-stage ramp manifest unexpectedly emitted discontinuity:\n%s", manifest)
	}
	parsed, err := parseManifestTimeline(manifest)
	if err != nil {
		t.Fatalf("parseManifestTimeline: %v", err)
	}
	if len(parsed.entries) != len(wantRanges) {
		t.Fatalf("manifest has %d segments, want %d:\n%s", len(parsed.entries), len(wantRanges), manifest)
	}

	for seg, want := range wantRanges {
		if math.Abs(parsed.entries[seg].duration-want[1]) > 1e-5 {
			t.Fatalf("manifest seg %d EXTINF = %.6f, want %.6f", seg, parsed.entries[seg].duration, want[1])
		}
		if gotSeg := session.SegmentAt(want[0] + want[1]/2); gotSeg != seg {
			t.Fatalf("SegmentAt(%.2f) = %d, want %d", want[0]+want[1]/2, gotSeg, seg)
		}
		if gotSeek, ok, err := session.RestartSeekTarget(seg); err != nil || !ok || math.Abs(gotSeek-want[0]) > 1e-6 {
			t.Fatalf("RestartSeekTarget(%d) = (%.3f, %v, %v), want (%.3f, true, nil)", seg, gotSeek, ok, err, want[0])
		}
		if seg > decoded.StartSegmentNumber {
			if gotStart, gotResume, ok := fastResumeSeek(decoded, seg); !ok || math.Abs(gotResume-want[0]) > 1e-6 || gotStart != seg {
				t.Fatalf("fastResumeSeek(%d) = (%d, %.3f, %v), want (%d, %.3f, true)", seg, gotStart, gotResume, ok, seg, want[0])
			}
		} else if _, _, ok := fastResumeSeek(decoded, seg); ok {
			t.Fatalf("fastResumeSeek(%d) = ok for segment <= StartSegmentNumber (%d)", seg, decoded.StartSegmentNumber)
		}
		w := session.subtitleSegmentWindow(t.Context(), "", seg)
		wantStart90k := int64(math.Round(want[0] * 90_000))
		wantEnd90k := int64(math.Round((want[0] + want[1]) * 90_000))
		if math.Abs((w.origin+w.offset)-want[0]) > 1e-6 || math.Abs(w.duration-want[1]) > 1e-6 {
			t.Fatalf("subtitleSegmentWindow(%d) = origin=%.3f offset=%.3f dur=%.3f, want start=%.3f dur=%.3f",
				seg, w.origin, w.offset, w.duration, want[0], want[1])
		}
		winStart, winEnd := subtitleWindowBounds(opts, seg, w, 0)
		if seg == len(wantRanges)-1 {
			wantEnd90k = math.MaxInt64
		}
		if winStart != wantStart90k || winEnd != wantEnd90k {
			t.Fatalf("subtitleWindowBounds(%d) = [%d, %d), want [%d, %d)",
				seg, winStart, winEnd, wantStart90k, wantEnd90k)
		}
	}
}

func TestStartupRampRealFFmpegBoundaries(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg ramp verification skipped in -short mode")
	}
	ffmpegBin := ResolveFFmpegPath("")
	ffprobeBin := ffprobePathFromFFmpeg(ffmpegBin)
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	if _, err := exec.LookPath(ffprobeBin); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}

	makeSource := func(t *testing.T, rate string, duration int) string {
		t.Helper()
		src := filepath.Join(t.TempDir(), "source.mkv")
		cmd := exec.CommandContext(t.Context(), ffmpegBin,
			"-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", rate, duration),
			"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
			"-t", fmt.Sprintf("%d", duration),
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "24",
			"-c:a", "aac", src,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate test source (%s): %v\n%s", rate, err, out)
		}
		return src
	}

	src24 := makeSource(t, "24000/1001", 6)
	src60 := makeSource(t, "60000/1001", 6)

	cases := []struct {
		name      string
		src       string
		fps       float64
		codec     string
		mode      int
		slot      int
		startSeg  int
		seekSec   float64
		wantDurs  []float64
		tolerance float64
	}{
		{
			name: "mode 1 24p libx264 slot 0",
			src:  src24, fps: 23.976, codec: "h264",
			mode: StartupRampHalfSecond, slot: 0, startSeg: 0, seekSec: 0,
			wantDurs: []float64{0.5, 0.5, 1.0, 2.0, 2.0}, tolerance: 0.08,
		},
		{
			name: "mode 2 60p libx264 slot 0",
			src:  src60, fps: 59.94, codec: "h264",
			mode: StartupRampQuarterSecond, slot: 0, startSeg: 0, seekSec: 0,
			wantDurs: []float64{0.25, 0.25, 0.5, 1.0, 2.0, 2.0}, tolerance: 0.06,
		},
		{
			name: "mode 1 24p libx265 fmp4 slot 0",
			src:  src24, fps: 23.976, codec: "hevc",
			mode: StartupRampHalfSecond, slot: 0, startSeg: 0, seekSec: 0,
			wantDurs: []float64{0.5, 0.5, 1.0, 2.0, 2.0}, tolerance: 0.08,
		},
		{
			name: "mode 1 24p libx264 restart before slot 2",
			src:  src24, fps: 23.976, codec: "h264",
			mode: StartupRampHalfSecond, slot: 2, startSeg: 0, seekSec: 0,
			wantDurs: []float64{2.0, 2.0, 0.5, 0.5, 1.0}, tolerance: 0.08,
		},
		{
			name: "mode 1 24p libx264 mid-file resume at slot 1",
			src:  src24, fps: 23.976, codec: "h264",
			mode: StartupRampHalfSecond, slot: 1, startSeg: 1, seekSec: 2.0,
			wantDurs: []float64{0.5, 0.5, 1.0, 2.0}, tolerance: 0.08,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outDir := t.TempDir()
			opts := TranscodeOpts{
				FFmpegPath:         ffmpegBin,
				InputPath:          tc.src,
				OutputDir:          outDir,
				HWAccel:            transcodeHWNone,
				TargetCodecVideo:   tc.codec,
				TargetCodecAudio:   "aac",
				SegmentDuration:    2,
				TotalDuration:      6,
				SourceFrameRate:    tc.fps,
				SourceVideoWidth:   320,
				SourceVideoHeight:  180,
				SourceContainer:    "mkv",
				StartSegmentNumber: tc.startSeg,
				SeekSeconds:        tc.seekSec,
				StartupRampMode:    tc.mode,
				StartupRampSlot:    tc.slot,
				FastStart:          true,
			}
			args := buildFFmpegArgs(opts)
			cmd := exec.CommandContext(t.Context(), ffmpegBin, args...)
			cmd.Dir = outDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg failed: %v\nargs: %s\n%s", err, strings.Join(args, " "), out)
			}
			rawManifest, err := os.ReadFile(filepath.Join(outDir, "stream.m3u8"))
			if err != nil {
				t.Fatalf("read stream.m3u8: %v", err)
			}
			parsed, err := parseManifestTimeline(rawManifest)
			if err != nil {
				t.Fatalf("parseManifestTimeline: %v\n%s", err, rawManifest)
			}
			if len(parsed.entries) < len(tc.wantDurs) {
				t.Fatalf("got %d segments, want at least %d:\n%s", len(parsed.entries), len(tc.wantDurs), rawManifest)
			}
			for i, wantDur := range tc.wantDurs {
				gotDur := parsed.entries[i].duration
				if math.Abs(gotDur-wantDur) > tc.tolerance {
					t.Fatalf("segment %d duration = %.6f, want %.3f +/- %.3f\nmanifest:\n%s",
						i, gotDur, wantDur, tc.tolerance, rawManifest)
				}
				// For MPEG-TS segments, verify frame 0 is IDR (key_frame=1,I) and non_idr_i == 0.
				if !videoUsesFMP4(opts) {
					segPath := filepath.Join(outDir, segmentFilename(parsed.entries[i].number, opts))
					probeOut, err := exec.CommandContext(t.Context(), ffprobeBin,
						"-v", "error", "-select_streams", "v:0",
						"-show_entries", "frame=key_frame,pict_type",
						"-of", "csv=p=0", segPath,
					).CombinedOutput()
					if err != nil {
						t.Fatalf("ffprobe %s: %v\n%s", segPath, err, probeOut)
					}
					lines := strings.Split(strings.TrimSpace(string(probeOut)), "\n")
					if len(lines) == 0 || !strings.HasPrefix(lines[0], "1,I") {
						t.Fatalf("segment %d first frame = %q, want 1,I", i, lines)
					}
					for _, line := range lines {
						if strings.HasPrefix(line, "0,I") {
							t.Fatalf("segment %d contains stray non-IDR I-frame: %s", i, probeOut)
						}
					}
				}
			}
			// Verify continuous HLS decode across all ramp boundaries with -xerror.
			if decOut, err := exec.CommandContext(t.Context(), ffmpegBin,
				"-v", "error", "-xerror",
				"-i", filepath.Join(outDir, "stream.m3u8"),
				"-f", "null", "-",
			).CombinedOutput(); err != nil {
				t.Fatalf("continuous HLS decode across ramp failed: %v\n%s", err, decOut)
			}
		})
	}
}

package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

//nolint:misspell // ASS uses the literal Dialogue record type.
const burnInTestASS = `[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 240

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,DejaVu Sans,28,&H0000FFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.50,0:00:02.00,Default,,0,0,0,,First line
Dialogue: 0,0:00:03.00,0:00:04.50,Default,,0,0,0,,{\an8}Second line
`

// testFontFile is a TrueType font on this host to attach to fixtures.
func testFontFile(t *testing.T) string {
	t.Helper()
	font := "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"
	if _, err := os.Stat(font); err == nil {
		return font
	}
	if out, err := exec.Command("fc-match", "--format=%{file}", "sans:fontformat=TrueType").Output(); err == nil && strings.HasSuffix(string(out), ".ttf") {
		return string(out)
	}
	t.Skip("no TrueType font installed")
	return ""
}

func burnInTestOpts(t *testing.T, ffmpeg, src string) TranscodeOpts {
	return TranscodeOpts{
		InputPath:          src,
		OutputDir:          t.TempDir(),
		FFmpegPath:         ffmpeg,
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "ass",
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
	}
}

// burnInTestFrame hashes the first frame from seek, filtered by vf, with the
// timestamps a burn-in transcode keeps (-copyts). FFmpeg counts -ss from the
// source's start time.
func burnInTestFrame(t *testing.T, ffmpeg, src string, seek float64, vf string) string {
	t.Helper()
	out, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-copyts", "-ss", fmt.Sprint(seek), "-i", src,
		"-map", "0:v:0", "-vf", vf, "-frames:v", "1", "-f", "framemd5", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("render %s at %v: %v\n%s", vf, seek, err, out)
	}
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	last := string(lines[len(lines)-1])
	if strings.HasPrefix(last, "#") {
		t.Fatalf("render %s at %v: no frame", vf, seek)
	}
	fields := strings.Split(last, ",")
	return strings.TrimSpace(fields[1]) + "/" + strings.TrimSpace(fields[len(fields)-1])
}

// TestBitmapSubtitleBurnInSeekShowsActivePGSCue runs real FFmpeg (~5s) because
// only FFmpeg's demuxer, sub2video, and overlay pipeline exhibit the seek-into-
// cue omission, container start_time alignment, PGS epoch state dependencies,
// and zero-cue-tail EOF behavior.
func TestBitmapSubtitleBurnInSeekShowsActivePGSCue(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}

	// Probe the real binary so the test uses the graph this FFmpeg supports.
	prevScaleRef := scaleReferenceSupported
	scaleReferenceSupported = supportsScaleReference
	t.Cleanup(func() { scaleReferenceSupported = prevScaleRef })

	// Place the bright PGS band near the bottom of a 1920x1080 canvas when the
	// cropped-frame fit is active (matching a cropped Blu-ray encode), or inside
	// the 320x134 frame on older FFmpeg builds that fall back to plain overlay.
	cueY := uint16(900)
	if !supportsScaleReference(ffmpeg) {
		cueY = 40
	}

	t.Run("long cue past 15s preroll matches uninterrupted first frame and clearance timestamp", func(t *testing.T) {
		// Blocking regression case: cue active 2.0s..23.0s with 1s video GOPs,
		// seeking to 22.0s (20s after cue start, past the 15s fallback window).
		src := buildPGSSeekFixture(t, ffmpeg, 26, testPGSCueStream(2.0, 23.0, cueY), 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		seeked, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, 22.0)
		if opts.bitmapSubtitleInputPath == "" {
			t.Fatal("expected Matroska PGS track to be staged")
		}
		if opts.bitmapSubtitleInputSeekSet {
			t.Fatalf("expected active cue at first packet to omit -ss, got seek %v", opts.bitmapSubtitleInputSeek)
		}
		assertSeekMatchesUninterrupted(t, uninterrupted, seeked, 22.0, 23.0, 1)
	})

	t.Run("PGS normal-case update walks back to enclosing epoch start", func(t *testing.T) {
		// Epoch Start at 2.0s defines object 0 and palette 0; Normal Case update
		// at 10.0s reuses them without resending ODS/PDS; Clear at 22.9s (between
		// 5 fps frames 22.8s and 23.0s) so seeked and uninterrupted must clear
		// on the exact same video frame (0 frames drift).
		src := buildPGSSeekFixture(t, ffmpeg, 26, testPGSIncrementalCueStream(2.0, 10.0, 22.9, cueY), 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		seeked, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, 22.0)
		if opts.bitmapSubtitleInputPath == "" {
			t.Fatal("expected Matroska PGS track to be staged")
		}
		assertSeekMatchesUninterrupted(t, uninterrupted, seeked, 22.0, 22.9, 0)
	})

	t.Run("non-zero container start_time aligns nonzero staged seek and clearance", func(t *testing.T) {
		// Container timestamps shifted by +1.5s (matching a Blu-ray remux with
		// non-zero format start_time); an earlier cue (1.0s..2.9s relative,
		// container ~2.5s..4.4s) precedes the active cue (6.0s..22.9s relative,
		// container ~7.5s..24.4s). Seeking at 6.4s relative (container ~7.9s)
		// catches a dropped +1.5s offset because 6.4s < 7.5s would select the
		// earlier cue's clear instead of the second cue; seeking at 22.0s also
		// covers a long seek past the 15s fallback window.
		sup := testPGSMultiCueStream([]pgsCueWindow{
			{start: 1.0, end: 2.9},
			{start: 6.0, end: 22.9},
		}, cueY)
		src := buildPGSSeekFixture(t, ffmpeg, 26, sup, 1.5)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		for _, seekSec := range []float64{6.4, 22.0} {
			seeked, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, seekSec)
			if opts.bitmapSubtitleInputPath == "" {
				t.Fatalf("seek %.1fs: expected shifted Matroska PGS track to be staged", seekSec)
			}
			if opts.bitmapSubtitleSourceStart < time.Second {
				t.Fatalf("seek %.1fs: expected non-zero source start_time, got %v", seekSec, opts.bitmapSubtitleSourceStart)
			}
			if !opts.bitmapSubtitleInputSeekSet {
				t.Fatalf("seek %.1fs: expected shifted second cue to use nonzero staged -ss", seekSec)
			}
			wantSeek := opts.bitmapSubtitleSourceStart + 6*time.Second
			if diff := (opts.bitmapSubtitleInputSeek - wantSeek).Abs(); diff > 50*time.Millisecond {
				t.Fatalf("seek %.1fs: shifted staged seek = %v, want within 50ms of %v", seekSec, opts.bitmapSubtitleInputSeek, wantSeek)
			}
			assertSeekMatchesUninterrupted(t, uninterrupted, seeked, seekSec, 22.9, 0)
		}
	})

	t.Run("PGS normal-case clear preserves epoch state for blank-gap and resumed-cue seeks", func(t *testing.T) {
		// Epoch 1 (1.0s..2.5s) ensures Epoch 2 (4.0s) exercises nonzero staged
		// -ss. Epoch 2 defines object 0 and palette 0 at 4.0s, hides them with
		// a Normal Case clear at 6.0s, re-displays them via Normal Case at 8.0s
		// without resending ODS/PDS, and clears at 10.9s.
		sup := testPGSClearThenResumeStream(1.0, 2.5, 4.0, 6.0, 8.0, 10.9, cueY)
		src := buildPGSSeekFixture(t, ffmpeg, 14, sup, 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)

		// Seek into the blank gap (7.0s) between the 6.0s clear and 8.0s resumed cue:
		// frame 0 must stay blank, then the resumed cue must appear at 8.0s and
		// clear at 10.9s matching uninterrupted playback.
		gapSeeked, gapOpts := runPGSSeekBurnInStaged(t, ffmpeg, src, 7.0)
		if !gapOpts.bitmapSubtitleInputSeekSet || gapOpts.bitmapSubtitleInputSeek != 4*time.Second {
			t.Fatalf("blank-gap staged seek = (%v, %v), want (4s, true)", gapOpts.bitmapSubtitleInputSeek, gapOpts.bitmapSubtitleInputSeekSet)
		}
		assertGapThenResumedCueMatchesUninterrupted(t, uninterrupted, gapSeeked, 7.0, 8.0, 10.9)

		// Seek directly into the resumed cue (9.0s) after the 6.0s clear:
		// frame 0 must be bright and clear at 10.9s matching uninterrupted playback.
		resumedSeeked, resumedOpts := runPGSSeekBurnInStaged(t, ffmpeg, src, 9.0)
		if !resumedOpts.bitmapSubtitleInputSeekSet || resumedOpts.bitmapSubtitleInputSeek != 4*time.Second {
			t.Fatalf("resumed-cue staged seek = (%v, %v), want (4s, true)", resumedOpts.bitmapSubtitleInputSeek, resumedOpts.bitmapSubtitleInputSeekSet)
		}
		assertSeekMatchesUninterrupted(t, uninterrupted, resumedSeeked, 9.0, 10.9, 0)
	})

	t.Run("PGS epoch with more than 64 normal-case updates resolves back to epoch start", func(t *testing.T) {
		// Epoch 1 (0.5s..1.5s) precedes Epoch 2 (2.0s) followed by 70 Normal Case
		// updates (2.2s..16.0s) reusing object 0 / palette 0 and clearing at 22.9s.
		// Seeking to 22.0s must recover back to 2.0s rather than truncating at 64.
		sup := testPGSManyNormalUpdatesStream(0.5, 1.5, 2.0, 70, 0.2, 22.9, cueY)
		src := buildPGSSeekFixture(t, ffmpeg, 26, sup, 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		seeked, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, 22.0)
		if !opts.bitmapSubtitleInputSeekSet || opts.bitmapSubtitleInputSeek != 2*time.Second {
			t.Fatalf("64+ updates staged seek = (%v, %v), want (2s, true)", opts.bitmapSubtitleInputSeek, opts.bitmapSubtitleInputSeekSet)
		}
		assertSeekMatchesUninterrupted(t, uninterrupted, seeked, 22.0, 22.9, 0)
	})
}

// TestBitmapSubtitleBurnInSeekMultiCueAndFallback verifies seeking into a
// multi-cue staged PGS track, reusing the staged file across restarts, clean
// EOF past the last cue, and the 15s dual-input fallback when unstaged.
func TestBitmapSubtitleBurnInSeekMultiCueAndFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}

	prevScaleRef := scaleReferenceSupported
	scaleReferenceSupported = supportsScaleReference
	t.Cleanup(func() { scaleReferenceSupported = prevScaleRef })

	cueY := uint16(900)
	if !supportsScaleReference(ffmpeg) {
		cueY = 40
	}

	t.Run("multi-cue track seeks directly to active cue and reuses staged file on restart", func(t *testing.T) {
		// Earlier cues at 2.0..3.9s and 6.0..7.9s followed by a long cue 10.0..30.9s.
		// Seeking to 30.0s must seek the staged .mks to 10.0s (skipping earlier cues).
		sup := testPGSMultiCueStream([]pgsCueWindow{
			{start: 2.0, end: 3.9},
			{start: 6.0, end: 7.9},
			{start: 10.0, end: 30.9},
		}, cueY)
		src := buildPGSSeekFixture(t, ffmpeg, 34, sup, 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		seeked, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, 30.0)
		if !opts.bitmapSubtitleInputSeekSet || opts.bitmapSubtitleInputSeek != 10*time.Second {
			t.Fatalf("staged seek = (%v, %v), want (10s, true)", opts.bitmapSubtitleInputSeek, opts.bitmapSubtitleInputSeekSet)
		}
		assertSeekMatchesUninterrupted(t, uninterrupted, seeked, 30.0, 30.9, 0)

		// Simulate a second seek restart on the same session: reuses the staged file.
		stagedPath := opts.bitmapSubtitleInputPath
		opts.OutputDir = t.TempDir()
		opts.SeekSeconds = 3.0
		if err := prepareBitmapSubtitleInput(t.Context(), &opts, stageSubtitleTimeout); err != nil {
			t.Fatalf("re-prepare staged seek: %v", err)
		}
		if opts.bitmapSubtitleInputPath != stagedPath {
			t.Fatalf("restart re-staged track: got %q, want %q", opts.bitmapSubtitleInputPath, stagedPath)
		}
		if opts.bitmapSubtitleInputSeekSet {
			t.Fatalf("seek into first cue should omit -ss, got %v", opts.bitmapSubtitleInputSeek)
		}
		restarted := runPGSBurnInWithOpts(t, ffmpeg, opts)
		assertSeekMatchesUninterrupted(t, uninterrupted, restarted, 3.0, 3.9, 0)
	})

	t.Run("seek past last cue finishes without stalling and stays blank from frame 0", func(t *testing.T) {
		// Last cue clears at 6.8s; seeking to 23.5s starts staged input at the
		// 6.8s clear packet with zero remaining cues after it.
		src := buildPGSSeekFixture(t, ffmpeg, 25, testPGSCueStream(2.0, 6.8, cueY), 0)
		frames, opts := runPGSSeekBurnInStaged(t, ffmpeg, src, 23.5)
		if opts.bitmapSubtitleInputPath == "" {
			t.Fatal("expected Matroska PGS track to be staged")
		}
		if len(frames) == 0 {
			t.Fatal("expected decoded frames after seek past last cue")
		}
		for i, f := range frames {
			if f.peak > 40 {
				t.Fatalf("frame %d (pts=%.3fs) has unexpected bright pixels past last cue (peak luma = %d, want <= 40)", i, f.ptsSec, f.peak)
			}
		}
	})

	t.Run("unstaged dual-input fallback recovers cue within 15s window from frame 0", func(t *testing.T) {
		// Simulates a non-Matroska or unindexed source taking the 15s dual-input
		// fallback without staging: cue 12.0s..22.9s, seek to 22.3s.
		src := buildPGSSeekFixture(t, ffmpeg, 26, testPGSCueStream(12.0, 22.9, cueY), 0)
		uninterrupted := runPGSBurnIn(t, ffmpeg, src, 0, false)
		seeked := runPGSBurnIn(t, ffmpeg, src, 22.3, false)
		assertSeekMatchesUninterrupted(t, uninterrupted, seeked, 22.3, 22.9, 0)
	})
}

type pgsCueWindow struct {
	start float64
	end   float64
}

type pgsFrameSample struct {
	ptsSec float64
	peak   byte
}

func buildPGSSeekFixture(t *testing.T, ffmpeg string, durationSeconds int, supData []byte, startOffsetSeconds float64) string {
	t.Helper()
	dir := t.TempDir()
	supPath := filepath.Join(dir, "sub.sup")
	if err := os.WriteFile(supPath, supData, 0o600); err != nil {
		t.Fatal(err)
	}
	mkvPath := filepath.Join(dir, "movie.mkv")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-y", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=320x134:r=5:d=%d", durationSeconds),
		"-f", "lavfi", "-i", fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%d", durationSeconds),
		"-f", "sup", "-i", supPath,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-copyts",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "5", "-keyint_min", "5", "-sc_threshold", "0",
		"-c:a", "aac", "-c:s", "copy",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build PGS fixture: %v\n%s", err, out)
	}
	if startOffsetSeconds <= 0 {
		return mkvPath
	}
	shiftedPath := filepath.Join(dir, "movie_shifted.mkv")
	shiftCmd := exec.CommandContext(ctx, ffmpeg, "-y", "-nostdin", "-v", "error",
		"-i", mkvPath, "-map", "0", "-c", "copy",
		"-output_ts_offset", fmt.Sprintf("%.3f", startOffsetSeconds),
		shiftedPath,
	)
	if out, err := shiftCmd.CombinedOutput(); err != nil {
		t.Fatalf("shift PGS fixture start_time: %v\n%s", err, out)
	}
	return shiftedPath
}

func runPGSSeekBurnInStaged(t *testing.T, ffmpeg, src string, seekSeconds float64) ([]pgsFrameSample, TranscodeOpts) {
	t.Helper()
	opts := newPGSBurnInTestOpts(t, ffmpeg, src, seekSeconds)
	if err := prepareBitmapSubtitleInput(t.Context(), &opts, stageSubtitleTimeout); err != nil {
		t.Fatalf("prepareBitmapSubtitleInput: %v", err)
	}
	return runPGSBurnInWithOpts(t, ffmpeg, opts), opts
}

func runPGSBurnIn(t *testing.T, ffmpeg, src string, seekSeconds float64, stage bool) []pgsFrameSample {
	t.Helper()
	opts := newPGSBurnInTestOpts(t, ffmpeg, src, seekSeconds)
	if stage {
		if err := prepareBitmapSubtitleInput(t.Context(), &opts, stageSubtitleTimeout); err != nil {
			t.Fatalf("prepareBitmapSubtitleInput: %v", err)
		}
	}
	return runPGSBurnInWithOpts(t, ffmpeg, opts)
}

func newPGSBurnInTestOpts(t *testing.T, ffmpeg, src string, seekSeconds float64) TranscodeOpts {
	t.Helper()
	return TranscodeOpts{
		InputPath:          src,
		OutputDir:          t.TempDir(),
		FFmpegPath:         ffmpeg,
		HWAccel:            HWAccelNone,
		SourceVideoCodec:   "h264",
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
		SegmentDuration:    2,
		SeekSeconds:        seekSeconds,
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "hdmv_pgs_subtitle",
	}
}

func runPGSBurnInWithOpts(t *testing.T, ffmpeg string, opts TranscodeOpts) []pgsFrameSample {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	args := buildFFmpegArgs(opts)
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
	}
	playlist := filepath.Join(opts.OutputDir, "stream.m3u8")
	// Read per-frame PTS timestamps and peak luma together so assertions check
	// frame 0 and exact clearance timing against the emitted timeline.
	out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error",
		"-copyts", "-i", playlist,
		"-vf", "signalstats,metadata=mode=print:file=-",
		"-f", "null", "-",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("probe playlist %s: %v\n%s", playlist, err, out)
	}
	return parsePGSSignalStatsFrames(t, string(out))
}

func parsePGSSignalStatsFrames(t *testing.T, output string) []pgsFrameSample {
	t.Helper()
	var (
		frames  []pgsFrameSample
		curPTS  float64
		havePTS bool
	)
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "frame:") {
			idx := strings.Index(line, "pts_time:")
			if idx < 0 {
				continue
			}
			ptsStr := strings.Fields(line[idx+len("pts_time:"):])[0]
			pts, err := strconv.ParseFloat(ptsStr, 64)
			if err != nil {
				t.Fatalf("parse pts_time %q: %v", ptsStr, err)
			}
			curPTS = pts
			havePTS = true
			continue
		}
		if havePTS && strings.HasPrefix(line, "lavfi.signalstats.YMAX=") {
			valStr := strings.TrimPrefix(line, "lavfi.signalstats.YMAX=")
			v, err := strconv.Atoi(valStr)
			if err != nil {
				t.Fatalf("parse YMAX %q: %v", valStr, err)
			}
			frames = append(frames, pgsFrameSample{ptsSec: curPTS, peak: byte(v)})
			havePTS = false
		}
	}
	if len(frames) == 0 {
		t.Fatalf("no signalstats frames parsed from output:\n%s", output)
	}
	return frames
}

// assertSeekMatchesUninterrupted verifies that frame 0 (the first emitted
// frame after seek) displays the active cue, that every frame before clearance
// stays bright, and that the elapsed time from the first emitted frame to the
// first blank frame matches uninterrupted playback from the same source frame
// (normalizing out MPEG-TS's B-frame DTS lift at t=0) and lands at cueEndSec.
// maxBoundaryFrames is 0 for mid-frame clears and 1 when cueEndSec falls on an
// exact video-frame microsecond, where sub2video's (pts-1µs) pre-clear refresh
// can tie-break by one frame through the scale=rw:rh framesync stage.
func assertSeekMatchesUninterrupted(t *testing.T, uninterrupted, seeked []pgsFrameSample, seekSeconds, cueEndSec float64, maxBoundaryFrames int) {
	t.Helper()
	const (
		brightFloor = 180
		darkCeiling = 40
		framePeriod = 0.2  // 5 fps fixture
		frameTolSec = 0.08 // < half a 5 fps frame period
	)
	if len(seeked) < 2 {
		t.Fatalf("seeked stream emitted only %d frames", len(seeked))
	}
	if seeked[0].peak < brightFloor {
		t.Fatalf("first emitted frame (frame 0, pts=%.3fs) missing active PGS cue after seek %.2fs (peak luma = %d, want >= %d)",
			seeked[0].ptsSec, seekSeconds, seeked[0].peak, brightFloor)
	}

	// Map seekSeconds onto the first 5 fps video frame at or after seekSeconds
	// on uninterrupted playback's relative timeline (starting at uninterrupted[0]).
	firstSeekFrameRel := math.Ceil(seekSeconds/framePeriod-1e-6) * framePeriod
	uStart := -1
	for i, f := range uninterrupted {
		if math.Abs((f.ptsSec-uninterrupted[0].ptsSec)-firstSeekFrameRel) <= frameTolSec {
			uStart = i
			break
		}
	}
	if uStart < 0 {
		t.Fatalf("could not match seek frame (rel=%.3fs) in uninterrupted playback (duration %.3fs)",
			firstSeekFrameRel, uninterrupted[len(uninterrupted)-1].ptsSec-uninterrupted[0].ptsSec)
	}
	if uninterrupted[uStart].peak < brightFloor {
		t.Fatalf("uninterrupted frame %d (rel=%.3fs) was not bright (peak=%d); fixture does not have an active cue at seek %.2fs",
			uStart, firstSeekFrameRel, uninterrupted[uStart].peak, seekSeconds)
	}

	// Find the first dark frame (cue clearance) in both uninterrupted and seeked output.
	findClear := func(frames []pgsFrameSample, from int) (int, pgsFrameSample, bool) {
		for i := from; i < len(frames); i++ {
			if frames[i].peak <= darkCeiling {
				return i, frames[i], true
			}
		}
		return -1, pgsFrameSample{}, false
	}
	uClearIdx, uClear, okU := findClear(uninterrupted, uStart)
	if !okU {
		t.Fatalf("uninterrupted playback never cleared cue after frame %d (rel=%.3fs)", uStart, firstSeekFrameRel)
	}
	sClearIdx, sClear, okS := findClear(seeked, 0)
	if !okS {
		t.Fatalf("seeked playback never cleared active PGS cue (expected clear after %.3fs)", uClear.ptsSec-uninterrupted[uStart].ptsSec)
	}
	uElapsed := uClear.ptsSec - uninterrupted[uStart].ptsSec
	sElapsed := sClear.ptsSec - seeked[0].ptsSec
	allowedDiff := float64(maxBoundaryFrames)*framePeriod + frameTolSec
	if math.Abs(sElapsed-uElapsed) > allowedDiff {
		t.Fatalf("PGS cue clearance timing drifted after seek: seeked cleared at frame %d (+%.3fs from frame 0), uninterrupted cleared at frame %d (+%.3fs from seek frame)",
			sClearIdx, sElapsed, uClearIdx, uElapsed)
	}
	sClearSourceSec := firstSeekFrameRel + sElapsed
	if sClearSourceSec < cueEndSec-frameTolSec || sClearSourceSec > cueEndSec+framePeriod+frameTolSec {
		t.Fatalf("PGS cue cleared at source time %.3fs, outside expected clear window [%.3fs, %.3fs]",
			sClearSourceSec, cueEndSec, cueEndSec+framePeriod)
	}
	// Every frame strictly before clearance must stay bright (no flicker/drop).
	for i := 0; i < sClearIdx; i++ {
		if seeked[i].peak < brightFloor {
			t.Fatalf("frame %d (pts=%.3fs) dropped active PGS cue before clearance at frame %d (peak luma = %d, want >= %d)",
				i, seeked[i].ptsSec, sClearIdx, seeked[i].peak, brightFloor)
		}
	}
	// And the frame after clearance must stay dark (no lingering cue).
	if sClearIdx+1 < len(seeked) && seeked[sClearIdx+1].peak > darkCeiling {
		t.Fatalf("frame %d (pts=%.3fs) stayed bright after clearance at frame %d (peak luma = %d, want <= %d)",
			sClearIdx+1, seeked[sClearIdx+1].ptsSec, sClearIdx, seeked[sClearIdx+1].peak, darkCeiling)
	}
}

// assertGapThenResumedCueMatchesUninterrupted verifies a seek into a blank gap
// after a Normal Case clear: frame 0 stays blank until the resumed Normal Case
// cue appears at cueStartSec, every frame during the resumed cue stays bright,
// and clearance lands at cueEndSec matching uninterrupted playback.
func assertGapThenResumedCueMatchesUninterrupted(t *testing.T, uninterrupted, seeked []pgsFrameSample, seekSeconds, cueStartSec, cueEndSec float64) {
	t.Helper()
	const (
		brightFloor = 180
		darkCeiling = 40
		framePeriod = 0.2
		frameTolSec = 0.08
	)
	if len(seeked) < 3 {
		t.Fatalf("seeked stream emitted only %d frames", len(seeked))
	}
	if seeked[0].peak > darkCeiling {
		t.Fatalf("first emitted frame (frame 0, pts=%.3fs) should be blank during gap at %.2fs (peak luma = %d, want <= %d)",
			seeked[0].ptsSec, seekSeconds, seeked[0].peak, darkCeiling)
	}

	firstSeekFrameRel := math.Ceil(seekSeconds/framePeriod-1e-6) * framePeriod
	uStart := -1
	for i, f := range uninterrupted {
		if math.Abs((f.ptsSec-uninterrupted[0].ptsSec)-firstSeekFrameRel) <= frameTolSec {
			uStart = i
			break
		}
	}
	if uStart < 0 {
		t.Fatalf("could not match gap seek frame (rel=%.3fs) in uninterrupted playback", firstSeekFrameRel)
	}
	if uninterrupted[uStart].peak > darkCeiling {
		t.Fatalf("uninterrupted frame %d (rel=%.3fs) was not blank (peak=%d); fixture is not in a blank gap",
			uStart, firstSeekFrameRel, uninterrupted[uStart].peak)
	}

	findBright := func(frames []pgsFrameSample, from int) (int, pgsFrameSample, bool) {
		for i := from; i < len(frames); i++ {
			if frames[i].peak >= brightFloor {
				return i, frames[i], true
			}
		}
		return -1, pgsFrameSample{}, false
	}
	findClear := func(frames []pgsFrameSample, from int) (int, pgsFrameSample, bool) {
		for i := from; i < len(frames); i++ {
			if frames[i].peak <= darkCeiling {
				return i, frames[i], true
			}
		}
		return -1, pgsFrameSample{}, false
	}

	uOnIdx, uOn, okUOn := findBright(uninterrupted, uStart)
	if !okUOn {
		t.Fatalf("uninterrupted playback never displayed resumed cue after gap frame %d", uStart)
	}
	sOnIdx, sOn, okSOn := findBright(seeked, 0)
	if !okSOn {
		t.Fatalf("seeked playback missed resumed Normal Case cue after blank-gap seek %.2fs (expected onset near %.2fs)", seekSeconds, cueStartSec)
	}
	uOnElapsed := uOn.ptsSec - uninterrupted[uStart].ptsSec
	sOnElapsed := sOn.ptsSec - seeked[0].ptsSec
	// Exact-frame onset (e.g. 8.0s) can tie-break by at most one fixture frame.
	if math.Abs(sOnElapsed-uOnElapsed) > framePeriod+frameTolSec {
		t.Fatalf("resumed cue onset drifted after blank-gap seek: seeked appeared at frame %d (+%.3fs), uninterrupted at frame %d (+%.3fs)",
			sOnIdx, sOnElapsed, uOnIdx, uOnElapsed)
	}
	for i := 0; i < sOnIdx; i++ {
		if seeked[i].peak > darkCeiling {
			t.Fatalf("frame %d (pts=%.3fs) flashed bright before resumed cue onset at frame %d (peak luma = %d)",
				i, seeked[i].ptsSec, sOnIdx, seeked[i].peak)
		}
	}

	uClearIdx, uClear, okUClear := findClear(uninterrupted, uOnIdx)
	if !okUClear {
		t.Fatalf("uninterrupted playback never cleared resumed cue after frame %d", uOnIdx)
	}
	sClearIdx, sClear, okSClear := findClear(seeked, sOnIdx)
	if !okSClear {
		t.Fatalf("seeked playback never cleared resumed cue after onset at frame %d", sOnIdx)
	}
	uClearElapsed := uClear.ptsSec - uninterrupted[uStart].ptsSec
	sClearElapsed := sClear.ptsSec - seeked[0].ptsSec
	if math.Abs(sClearElapsed-uClearElapsed) > frameTolSec {
		t.Fatalf("resumed cue clearance drifted after blank-gap seek: seeked cleared at frame %d (+%.3fs), uninterrupted at frame %d (+%.3fs)",
			sClearIdx, sClearElapsed, uClearIdx, uClearElapsed)
	}
	sClearSourceSec := firstSeekFrameRel + sClearElapsed
	if sClearSourceSec < cueEndSec-frameTolSec || sClearSourceSec > cueEndSec+framePeriod+frameTolSec {
		t.Fatalf("resumed cue cleared at source time %.3fs, outside expected clear window [%.3fs, %.3fs]",
			sClearSourceSec, cueEndSec, cueEndSec+framePeriod)
	}
	for i := sOnIdx; i < sClearIdx; i++ {
		if seeked[i].peak < brightFloor {
			t.Fatalf("frame %d (pts=%.3fs) dropped resumed cue before clearance at frame %d (peak luma = %d)",
				i, seeked[i].ptsSec, sClearIdx, seeked[i].peak)
		}
	}
}

// testPGSCueStream builds a minimal PGS elementary stream with one bright
// display set starting at startSec and an empty clear set at endSec.
func testPGSCueStream(startSec, endSec float64, yPos uint16) []byte {
	return testPGSMultiCueStream([]pgsCueWindow{{start: startSec, end: endSec}}, yPos)
}

func testPGSMultiCueStream(cues []pgsCueWindow, yPos uint16) []byte {
	var out bytes.Buffer
	compID := uint16(0)
	for _, c := range cues {
		writePGSEpochCue(&out, compID, c.start, yPos)
		compID++
		writePGSClear(&out, compID, c.end)
		compID++
	}
	return out.Bytes()
}

// testPGSIncrementalCueStream builds a PGS stream whose Epoch Start at
// epochSec defines object 0 and palette 0, followed by a Normal Case (0x00)
// composition update at updateSec that references object 0 without resending
// ODS/PDS, and a Clear at endSec.
func testPGSIncrementalCueStream(epochSec, updateSec, endSec float64, yPos uint16) []byte {
	var out bytes.Buffer
	writePGSEpochCue(&out, 0, epochSec, yPos)
	writePGSNormalUpdate(&out, 1, updateSec, yPos)
	writePGSClear(&out, 2, endSec)
	return out.Bytes()
}

// testPGSClearThenResumeStream builds an earlier independent epoch followed by
// an epoch that defines object 0 and palette 0 at epochSec, hides them with a
// Normal Case clear at clearSec, re-displays them via a Normal Case update at
// resumeSec without resending ODS/PDS, and clears at endSec.
func testPGSClearThenResumeStream(prevStart, prevEnd, epochSec, clearSec, resumeSec, endSec float64, yPos uint16) []byte {
	var out bytes.Buffer
	writePGSEpochCue(&out, 0, prevStart, yPos)
	writePGSClear(&out, 1, prevEnd)
	writePGSEpochCue(&out, 2, epochSec, yPos)
	writePGSClear(&out, 3, clearSec)
	writePGSNormalUpdate(&out, 4, resumeSec, yPos)
	writePGSClear(&out, 5, endSec)
	return out.Bytes()
}

// testPGSManyNormalUpdatesStream builds an earlier independent epoch followed
// by an Epoch Start at epochSec, count consecutive Normal Case updates spaced
// by stepSec reusing object 0 / palette 0 without resending ODS/PDS, and a
// final Clear at endSec.
func testPGSManyNormalUpdatesStream(prevStart, prevEnd, epochSec float64, count int, stepSec, endSec float64, yPos uint16) []byte {
	var out bytes.Buffer
	compID := uint16(0)
	writePGSEpochCue(&out, compID, prevStart, yPos)
	compID++
	writePGSClear(&out, compID, prevEnd)
	compID++
	writePGSEpochCue(&out, compID, epochSec, yPos)
	compID++
	for i := 1; i <= count; i++ {
		writePGSNormalUpdate(&out, compID, epochSec+float64(i)*stepSec, yPos)
		compID++
	}
	writePGSClear(&out, compID, endSec)
	return out.Bytes()
}

func writePGSNormalUpdate(out *bytes.Buffer, compID uint16, ptsSec float64, yPos uint16) {
	var pcs bytes.Buffer
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1920))
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1080))
	pcs.WriteByte(0x10)
	_ = binary.Write(&pcs, binary.BigEndian, compID)
	pcs.Write([]byte{0x00, 0x00, 0x00, 0x01})           // Normal Case, 1 composition object
	_ = binary.Write(&pcs, binary.BigEndian, uint16(0)) // object id 0 (defined at enclosing epoch)
	pcs.Write([]byte{0x00, 0x00})                       // window id 0, uncropped
	_ = binary.Write(&pcs, binary.BigEndian, uint16(100))
	_ = binary.Write(&pcs, binary.BigEndian, yPos)
	writePGSSegment(out, 0x16, ptsSec, pcs.Bytes())

	var wds bytes.Buffer
	wds.WriteByte(1)
	wds.WriteByte(0)
	_ = binary.Write(&wds, binary.BigEndian, uint16(100))
	_ = binary.Write(&wds, binary.BigEndian, yPos)
	_ = binary.Write(&wds, binary.BigEndian, uint16(1024))
	_ = binary.Write(&wds, binary.BigEndian, uint16(40))
	writePGSSegment(out, 0x17, ptsSec, wds.Bytes())
	writePGSSegment(out, 0x80, ptsSec, nil)
}

func writePGSSegment(out *bytes.Buffer, kind byte, ptsSec float64, body []byte) {
	header := make([]byte, 13)
	header[0], header[1] = 'P', 'G'
	binary.BigEndian.PutUint32(header[2:], uint32(ptsSec*90000))
	header[10] = kind
	binary.BigEndian.PutUint16(header[11:], uint16(len(body)))
	out.Write(header)
	out.Write(body)
}

func writePGSEpochCue(out *bytes.Buffer, compID uint16, startSec float64, yPos uint16) {
	var pcs bytes.Buffer
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1920))
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1080))
	pcs.WriteByte(0x10)
	_ = binary.Write(&pcs, binary.BigEndian, compID)
	pcs.Write([]byte{0x80, 0x00, 0x00, 0x01}) // Epoch Start, 1 composition object
	_ = binary.Write(&pcs, binary.BigEndian, uint16(0))
	pcs.Write([]byte{0x00, 0x00})
	_ = binary.Write(&pcs, binary.BigEndian, uint16(100))
	_ = binary.Write(&pcs, binary.BigEndian, yPos)
	writePGSSegment(out, 0x16, startSec, pcs.Bytes())

	var wds bytes.Buffer
	wds.WriteByte(1)
	wds.WriteByte(0)
	_ = binary.Write(&wds, binary.BigEndian, uint16(100))
	_ = binary.Write(&wds, binary.BigEndian, yPos)
	_ = binary.Write(&wds, binary.BigEndian, uint16(1024))
	_ = binary.Write(&wds, binary.BigEndian, uint16(40))
	writePGSSegment(out, 0x17, startSec, wds.Bytes())

	writePGSSegment(out, 0x14, startSec, []byte{0x00, 0x00, 0x01, 0xeb, 0x80, 0x80, 0xff})

	// 40 lines of 1024 pixels in palette entry 1 (bright white).
	rleLine := []byte{0x00, 0xc4, 0x00, 0x01, 0x00, 0x00}
	rle := bytes.Repeat(rleLine, 40)
	objLen := len(rle) + 4
	ods := []byte{0x00, 0x00, 0x00, 0xc0, byte(objLen >> 16), byte(objLen >> 8), byte(objLen)}
	ods = binary.BigEndian.AppendUint16(ods, 1024)
	ods = binary.BigEndian.AppendUint16(ods, 40)
	ods = append(ods, rle...)
	writePGSSegment(out, 0x15, startSec, ods)
	writePGSSegment(out, 0x80, startSec, nil)
}

func writePGSClear(out *bytes.Buffer, compID uint16, endSec float64) {
	var pcs bytes.Buffer
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1920))
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1080))
	pcs.WriteByte(0x10)
	_ = binary.Write(&pcs, binary.BigEndian, compID)
	pcs.Write([]byte{0x00, 0x00, 0x00, 0x00}) // Normal Case, 0 objects (clear)
	writePGSSegment(out, 0x16, endSec, pcs.Bytes())
	writePGSSegment(out, 0x80, endSec, nil)
}

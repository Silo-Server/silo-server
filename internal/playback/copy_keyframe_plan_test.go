package playback

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

func stubKeyframeIndex(t *testing.T, idx keyframes.Index, err error) {
	t.Helper()
	previous := loadKeyframeIndex
	loadKeyframeIndex = func(context.Context, string) (keyframes.Index, error) { return idx, err }
	t.Cleanup(func() { loadKeyframeIndex = previous })
	// The source starts with its first keyframe unless a test says otherwise.
	start := 0.0
	if len(idx.Keyframes) > 0 {
		start = idx.Keyframes[0]
	}
	stubInputStart(t, start, nil)
}

func stubInputStart(t *testing.T, start float64, err error) {
	t.Helper()
	previous := probeInputStart
	probeInputStart = func(context.Context, TranscodeOpts) (float64, error) { return start, err }
	t.Cleanup(func() { probeInputStart = previous })
}

func plannedOpts() TranscodeOpts {
	return TranscodeOpts{
		InputPath:        "/media/episode.mkv",
		SessionID:        "planned",
		TargetCodecVideo: "copy",
		TargetCodecAudio: "copy",
		SegmentDuration:  2,
		TotalDuration:    10,
		KeyframePlaylist: true,
	}
}

// An MPEG-TS copy that asks for a keyframe playlist is planned when it carries
// H.264 or HEVC; MPEG-2 keeps FFmpeg's playlist.
func TestPlanCopySegmentsForMPEGTS(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 1, 2.6, 7.0, 7.4, 9.0}, VideoEnd: 10}, nil)
	for codec, planned := range map[string]bool{"h264": true, "hevc": true, "mpeg2video": false} {
		t.Run(codec, func(t *testing.T) {
			opts := plannedOpts()
			opts.SourceVideoCodec, opts.CopyVideoMPEGTS = codec, true
			if plan := planOrNil(t, opts); (plan != nil) != planned || plan != nil && !plan.mpegts {
				t.Fatalf("plan = %+v, want planned %v as MPEG-TS", plan, planned)
			}
		})
	}
}

func TestPlanCopySegments(t *testing.T) {
	// The container runs to 12s, but FFmpeg's last segment ends with the
	// video at 10s.
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 1, 2.6, 7.0, 7.4, 9.0}, Duration: 12, VideoEnd: 10}, nil)

	plan := planOrNil(t, plannedOpts())
	if plan == nil {
		t.Fatal("no plan for an eligible session")
	}
	// Starts 0, 2.6, 7.0, 7.4 (catching up after the long gap), 9.0; the
	// last segment runs to the video's end.
	want := []float64{2.6, 4.4, 0.4, 1.6, 1.0}
	if len(plan.durations) != len(want) {
		t.Fatalf("durations = %v, want %v", plan.durations, want)
	}
	for i := range want {
		if math.Abs(plan.durations[i]-want[i]) > 1e-9 {
			t.Fatalf("durations = %v, want %v", plan.durations, want)
		}
	}
}

// Replace the inode while preserving both the size and modification time.
func replaceCopyFixture(t *testing.T) func(string) {
	stamp := time.Unix(1770000000, 0)
	return func(path string) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, []byte("stub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
}

// Replacing either input with a different inode of the same size and
// modification time must force another probe, including during a miss.
func TestPlanCopySegmentsReusesOnlyCurrentStartTimes(t *testing.T) {
	dir := t.TempDir()
	opts := plannedOpts()
	opts.InputPath = filepath.Join(dir, "movie.mkv")
	opts.FFmpegPath = filepath.Join(dir, "ffmpeg")
	if runtime.GOOS == "windows" {
		opts.FFmpegPath += ".exe"
	}
	probe := mediaprobe.FFprobePathFromFFmpeg(opts.FFmpegPath)
	replace := replaceCopyFixture(t)
	replace(opts.InputPath)
	replace(probe)
	if _, ok := copyProbe(opts); !ok {
		t.Skip("filesystem needs a handle to identify the probe binary")
	}
	stubKeyframeIndex(t, keyframes.Index{}, nil)
	var afterIndex func()
	loadKeyframeIndex = func(_ context.Context, path string) (keyframes.Index, error) {
		f, err := os.Open(path)
		if err != nil {
			return keyframes.Index{}, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return keyframes.Index{}, err
		}
		idx := keyframes.Index{File: keyframes.SourceVersion(path, f, info), Keyframes: []float64{1, 3, 5}, VideoEnd: 7}
		if afterIndex != nil {
			afterIndex()
		}
		return idx, nil
	}
	var calls int
	var duringProbe func()
	probeInputStart = func(context.Context, TranscodeOpts) (float64, error) {
		calls++
		if calls == 1 {
			return 0, os.ErrPermission
		}
		if duringProbe != nil {
			duringProbe()
		}
		return float64(calls) / 100, nil
	}
	check := func(want int) {
		t.Helper()
		plan, err := planCopySegments(t.Context(), opts)
		if err != nil || plan == nil || calls != want || plan.inputStart != float64(want)/100 {
			t.Fatalf("plan %+v, %v, probes %d, want %d", plan, err, calls, want)
		}
	}
	if _, err := planCopySegments(t.Context(), opts); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("failed probe: %v", err)
	}
	check(2)
	check(2)
	replace(opts.InputPath)
	check(3)
	replace(probe)
	check(4)
	InvalidateHWProbeCache()
	check(5)
	replace(opts.InputPath)
	// One change during the probe reads the new source. A source that keeps
	// changing is refused.
	duringProbe = func() {
		duringProbe = nil
		replace(opts.InputPath)
	}
	check(7)
	check(7)
	replace(opts.InputPath)
	duringProbe = func() { replace(opts.InputPath) }
	if plan, err := planCopySegments(t.Context(), opts); plan != nil || !errors.Is(err, ErrKeyframePlanUnavailable) {
		t.Fatalf("source kept changing during probe: plan %v, error %v", plan, err)
	}
	duringProbe = nil
	check(11)
	check(11)

	// The source can also change after loading the index on a cache hit.
	afterIndex = func() { replace(opts.InputPath) }
	if plan, err := planCopySegments(t.Context(), opts); plan != nil || !errors.Is(err, ErrKeyframePlanUnavailable) {
		t.Errorf("stale cache hit: got plan %v, error %v", plan, err)
	}
	afterIndex = nil

	// The first generation owns these segments. A restart or a rebuild
	// must not splice the replacement's packets into that playlist.
	opts.OutputDir = t.TempDir()
	plan := mustResolveCopyPlan(t, t.Context(), opts)
	if plan == nil {
		t.Fatal("expected a plan")
	}
	session := &TranscodeSession{opts: opts, copyPlan: plan, outputDir: opts.OutputDir}
	replace(opts.InputPath)
	if err := session.Restart(t.Context(), 2, 1); !errors.Is(err, ErrKeyframePlanChanged) {
		t.Errorf("restart after replacement: %v", err)
	}
	opts.Reconstructed = true
	opts.KeyframePlanned = true
	if _, err := resolveCopyPlan(t.Context(), opts); !errors.Is(err, ErrKeyframePlanChanged) {
		t.Errorf("restoring an obsolete playlist: %v", err)
	}
}

// A failed probe of the source's start (its timeout, a storage error, the
// caller going away) says nothing about the file, so it records nothing. A
// rebuild fails, and the next one plans; a first start serves FFmpeg's
// playlist, which a later rebuild that plans still matches.
func TestResolveCopyPlanLeavesNoRecordWhenTheProbeFails(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 1, 2.6, 7.0, 7.4, 9.0}, VideoEnd: 10}, nil)
	stubInputStart(t, 0, errors.New("ffprobe failed"))
	noRecord := func(t *testing.T, opts TranscodeOpts) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(opts.OutputDir, copyPlanRecordFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("an unprobed start left a plan record: %v", err)
		}
	}

	rebuilt := plannedOpts()
	rebuilt.OutputDir = t.TempDir()
	rebuilt.Reconstructed = true
	if plan, err := resolveCopyPlan(t.Context(), rebuilt); plan != nil || err == nil {
		t.Fatalf("unprobed rebuild = plan %v, err %v; want no plan and the probe's failure", plan != nil, err)
	}
	noRecord(t, rebuilt)

	fresh := plannedOpts()
	fresh.OutputDir = t.TempDir()
	if plan := mustResolveCopyPlan(t, t.Context(), fresh); plan != nil {
		t.Fatal("an unprobed first start planned")
	}
	noRecord(t, fresh)

	stubInputStart(t, 0, nil)
	if plan := mustResolveCopyPlan(t, t.Context(), rebuilt); plan == nil {
		t.Fatal("the next rebuild didn't plan")
	}
}

// A caller that goes away during the keyframe read says nothing about the
// file either: the read stops with the caller, and no record keeps the
// session's rebuilds off the plan.
func TestResolveCopyPlanLeavesNoRecordWhenTheCallerGoesDuringTheRead(t *testing.T) {
	stubInputStart(t, 0, nil)
	ctx, cancel := context.WithCancel(t.Context())
	previous := loadKeyframeIndex
	loadKeyframeIndex = func(context.Context, string) (keyframes.Index, error) {
		cancel()
		return keyframes.Index{}, context.Canceled
	}
	t.Cleanup(func() { loadKeyframeIndex = previous })

	opts := plannedOpts()
	opts.OutputDir = t.TempDir()
	if plan := mustResolveCopyPlan(t, ctx, opts); plan != nil {
		t.Fatal("a canceled read planned")
	}
	if _, err := os.Stat(filepath.Join(opts.OutputDir, copyPlanRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a canceled read left a plan record: %v", err)
	}
}

func mustResolveCopyPlan(t *testing.T, ctx context.Context, opts TranscodeOpts) *copySegmentPlan {
	t.Helper()
	plan, err := resolveCopyPlan(ctx, opts)
	if err != nil {
		t.Fatalf("resolve plan: %v", err)
	}
	return plan
}

// The previous implementation also planned copies packaged as MPEG-TS, from
// durations alone, and served FFmpeg's own cuts. A rebuild of such a session
// ends it rather than serve that playlist from keyframe groups, even when the
// index gives the recorded durations.
func TestResolveCopyPlanRejectsADurationsOnlyRecordOfAnMPEGTSCopy(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 1, 2.6, 7.0, 7.4, 9.0}, VideoEnd: 10}, nil)

	rebuilt := plannedOpts()
	rebuilt.CopyVideoMPEGTS = true
	rebuilt.OutputDir = t.TempDir()
	rebuilt.Reconstructed = true
	record := filepath.Join(rebuilt.OutputDir, copyPlanRecordFile)
	if err := os.WriteFile(record, []byte(`{"planned":true,"durations":[2.6,4.4,0.4,1.6,1]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if plan, err := resolveCopyPlan(t.Context(), rebuilt); !errors.Is(err, ErrKeyframePlanChanged) {
		t.Fatalf("MPEG-TS record = %+v, %v; want ErrKeyframePlanChanged", plan, err)
	}
}

func TestPlannedSessionServesPlanForEveryManifest(t *testing.T) {
	plan := &copySegmentPlan{durations: []float64{2, 2, 1}}
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: plan}
	want := plan.manifest(s.opts, "", "")
	for name, build := range map[string]func(string, string) ([]byte, error){
		"playback":       s.BuildPlaybackManifest,
		"source aligned": s.BuildSourceAlignedPlaybackManifest,
	} {
		got, err := build("", "")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s manifest = %q, %v; want the plan", name, got, err)
		}
	}
}

func TestPlannedSegmentRecoveryDecision(t *testing.T) {
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: &copySegmentPlan{durations: make([]float64, 500)}, lastRequestedSegment: 3}
	decide := func(segNum int, progress SegmentProgress) SegmentRecoveryDecision {
		return s.plannedSegmentRecoveryDecision(segNum, SegmentRecoveryDecision{RestartOnTimeout: true, Progress: progress})
	}

	// A segment the running FFmpeg is about to reach is waited for and
	// becomes the throttler's target.
	near := decide(25, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20})
	if !near.Wait || near.WaitTimeout != activeSegmentWait || !near.RestartOnTimeout {
		t.Fatalf("near the head: %+v, want a wait that restarts on timeout", near)
	}
	if got := s.LastRequestedSegment(); got != 25 {
		t.Fatalf("last requested segment = %d, want 25", got)
	}

	for name, c := range map[string]struct {
		seg      int
		progress SegmentProgress
	}{
		"far ahead":            {400, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20}},
		"behind the run start": {5, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20}},
		"FFmpeg stopped":       {15, SegmentProgress{Running: false, StartSegmentNumber: 10, ProducedHead: 20}},
		// Missing at or behind the head: pruned, and the run won't write it
		// again.
		"pruned behind the head": {15, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20}},
		"pruned at the head":     {20, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20}},
	} {
		if got := decide(c.seg, c.progress); got.Wait || !got.RestartOnTimeout {
			t.Fatalf("%s: %+v, want a restart at the segment", name, got)
		}
	}

	// A segment assembled between the request finding it missing and the
	// decision is served, though the head has passed it.
	dir := t.TempDir()
	plan := &copySegmentPlan{durations: make([]float64, 500), keyframes: make([]float64, 500), firstKey: make([]int, 500)}
	s.copyGroups = newCopyGroupAssembler(dir, plan)
	s.copyGroups.assembled[15] = true
	if err := os.WriteFile(filepath.Join(dir, plannedSegmentName(15)), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := decide(15, SegmentProgress{Running: true, StartSegmentNumber: 10, ProducedHead: 20}); !got.Wait {
		t.Fatalf("assembled behind the head: %+v, want a wait", got)
	}
	s.copyGroups = nil

	restarting := decide(10, SegmentProgress{Restarting: true})
	if !restarting.Wait || restarting.RestartOnTimeout {
		t.Fatalf("restarting: %+v, want a wait", restarting)
	}

	// A segment number outside the playlist neither waits nor restarts.
	for _, seg := range []int{-1, 500} {
		if got := decide(seg, SegmentProgress{Running: true}); got.Wait || got.RestartOnTimeout {
			t.Fatalf("segment %d: %+v, want neither a wait nor a restart", seg, got)
		}
	}
}

// A request that decided to restart for a segment the running FFmpeg wrote
// while the request waited serves it instead of replacing that FFmpeg.
func TestPlannedRestartSkipsASegmentAssembledMeanwhile(t *testing.T) {
	plan := evenPlan()
	dir := t.TempDir()
	a := newCopyGroupAssembler(dir, plan)
	a.assembled[3] = true
	if err := os.WriteFile(filepath.Join(dir, plannedSegmentName(3)), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The request decided under the FFmpeg still running, so no other
	// restart has covered the segment.
	generation := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := &TranscodeSession{opts: plannedOpts(), outputDir: dir, copyPlan: plan, copyGroups: a, generationStartedAt: generation}
	target, ok, err := s.RestartSegmentSince(t.Context(), 3, generation)
	if err != nil || !ok || target.StartSegmentNumber != 3 {
		t.Fatalf("RestartSegmentSince = %+v, %v, %v; want segment 3 served without a restart", target, ok, err)
	}
	if got := s.plannedSegmentProgress().GenerationStartedAt; !got.Equal(generation) {
		t.Cleanup(func() { _ = s.Close() })
		t.Fatalf("FFmpeg was restarted (generation %v) for a segment already on disk", got)
	}
}

func TestPlannedProgressDatesOutputForTheThrottler(t *testing.T) {
	plan := evenPlan()
	a := newCopyGroupAssembler(t.TempDir(), plan)
	a.startRun(0, "audio", 0)
	produced := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a.run.lastProducedAt = produced
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: plan, copyGroups: a, generationStartedAt: produced.Add(-time.Minute)}
	progress := s.plannedSegmentProgress()
	if !progress.ManifestModTime.Equal(produced) || progressPredatesGeneration(progress) {
		t.Fatalf("progress = %+v, want output dated after the generation started", progress)
	}
}

// keyframes 0..9 at 1s apart, segments of 2s: {0,1} {2,3} ... {8,9}.
func evenPlan() *copySegmentPlan {
	keys := []float64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	return &copySegmentPlan{
		durations: []float64{2, 2, 2, 2, 2},
		keyframes: keys,
		firstKey:  []int{0, 2, 4, 6, 8},
	}
}

func TestPlannedSegmentRecoveryTargetRestartsAtTheSegment(t *testing.T) {
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: evenPlan()}
	target, ok, err := s.ResolveSegmentRecoveryTarget(context.Background(), 3)
	if err != nil || !ok {
		t.Fatalf("ResolveSegmentRecoveryTarget = %v, %v", ok, err)
	}
	if target.StartSegmentNumber != 3 || target.SeekSeconds != 5 || !target.CopySeekAnchorResolved {
		t.Fatalf("target = %+v, want segment 3 seeking to 5s", target)
	}
}

// A planned session's segments must match its playlist, from the start and
// after FFmpeg restarts in the middle of the stream, including for a source
// whose timestamps start later than zero.
func TestPlannedCopySessionMatchesFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	source := filepath.Join(dir, "irregular.mkv")
	// A second audio track the session doesn't select runs 20s past the
	// video, so the container's duration does too.
	out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=96x54:rate=25:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=60",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "1000", "-bf", "2",
		"-sc_threshold", "0", "-force_key_frames", "0,0.9,2.2,2.6,5.2,7.2,7.6,8.9,12.6,13,15,17.6,18.5,25,26.1,31,33.3,38",
		"-c:a", "aac", source).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make the test file (%v): %s", err, out)
	}
	shifted := filepath.Join(dir, "shifted.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", source, "-c", "copy",
		"-output_ts_offset", "7", shifted).CombinedOutput(); err != nil {
		t.Fatalf("shift the test file: %v: %s", err, out)
	}
	// The audio starts at zero and the video 2s later, so FFmpeg's zero is
	// the audio's start, not the first keyframe. (A later video start would
	// be past the session's 3s -analyzeduration, which leaves FFmpeg's own
	// output with broken B-frame timing at the start.)
	lateVideo := filepath.Join(dir, "late-video.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", source, "-itsoffset", "2", "-i", source,
		"-map", "1:v", "-map", "0:a", "-c", "copy", lateVideo).CombinedOutput(); err != nil {
		t.Fatalf("delay the test file's video: %v: %s", err, out)
	}
	// The first keyframes are closer together than FFmpeg's B-frame shift,
	// so the first group's time is past the second and third keyframes.
	closeKeys := filepath.Join(dir, "close-keyframes.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=96x54:rate=25:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=60",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "1000", "-bf", "2",
		"-sc_threshold", "0", "-force_key_frames", "0,0.04,0.12,2.2,2.6,5.2,7.2,7.6,8.9,12.6,13,15,17.6,18.5,25,26.1,31,33.3,38",
		"-c:a", "aac", closeKeys).CombinedOutput(); err != nil {
		t.Fatalf("make the close-keyframe file: %v: %s", err, out)
	}
	// Open-GOP keyframes, as on Blu-ray remuxes: B-frames after a keyframe
	// in decode order show before it (#4664).
	openGOP := filepath.Join(dir, "open-gop.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=96x54:rate=25:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=40",
		"-map", "0", "-map", "1",
		"-c:v", "libx264", "-preset", "ultrafast", "-bf", "3", "-forced-idr", "0",
		"-x264-params", "open-gop=1:keyint=1000:scenecut=0:b-pyramid=normal:aud=1",
		"-force_key_frames", "0,0.9,2.2,2.6,5.2,7.2,7.6,8.9,12.6,13,15,17.6,18.5,25,26.1,31,33.3,38",
		"-c:a", "aac", openGOP).CombinedOutput(); err != nil {
		t.Fatalf("make the open-GOP file: %v: %s", err, out)
	}
	// The same open GOP in HEVC, whose CRA keyframes carry their parameter
	// sets through hevc_mp4toannexb.
	openGOPHEVC := filepath.Join(dir, "open-gop-hevc.mkv")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=96x54:rate=25:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=40",
		"-map", "0", "-map", "1",
		"-c:v", "libx265", "-preset", "ultrafast", "-bf", "3", "-forced-idr", "0",
		"-x265-params", "log-level=error:open-gop=1:keyint=1000:min-keyint=1:scenecut=0",
		"-force_key_frames", "0,0.9,2.2,2.6,5.2,7.2,7.6,8.9,12.6,13,15,17.6,18.5,25,26.1,31,33.3,38",
		"-c:a", "aac", openGOPHEVC).CombinedOutput(); err != nil {
		t.Logf("no HEVC test file (%v): %s", err, out)
		openGOPHEVC = ""
	}
	for _, mpegts := range []bool{false, true} {
		container := "fmp4"
		sources := []string{source, shifted, lateVideo, closeKeys, openGOP}
		if mpegts {
			container = "mpegts"
			if openGOPHEVC != "" {
				sources = append(sources, openGOPHEVC)
			}
		}
		for _, src := range sources {
			t.Run(container+"/"+filepath.Base(src), func(t *testing.T) {
				checkPlannedCopySession(t, ctx, ffmpeg, src, mpegts)
			})
		}
	}
}

//nolint:funlen,gocyclo // One end-to-end walk through a planned session; its steps share the running FFmpeg's state.
func checkPlannedCopySession(t *testing.T, ctx context.Context, ffmpeg, source string, mpegts bool) {
	dir := t.TempDir()
	if _, err := keyframes.Load(t.Context(), source); err != nil {
		t.Fatal(err)
	}

	codec := "h264"
	if strings.Contains(filepath.Base(source), "hevc") {
		codec = "hevc"
	}
	opts := TranscodeOpts{
		InputPath:        source,
		OutputDir:        filepath.Join(dir, "out"),
		SessionID:        "planned-integration",
		SourceVideoCodec: codec,
		TargetCodecVideo: "copy",
		TargetCodecAudio: "copy",
		CopyVideoMPEGTS:  mpegts,
		SegmentDuration:  2,
		TotalDuration:    60,
		KeyframePlaylist: true,
		FFmpegPath:       ffmpeg,
		HWAccel:          HWAccelNone,
	}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	plan := s.copyPlan
	if plan == nil || s.copyGroups == nil {
		t.Fatal("no plan for a Matroska source with complete Cues")
	}
	if plan.mpegts != mpegts {
		t.Fatalf("plan packages MPEG-TS %v, want %v", plan.mpegts, mpegts)
	}
	segments := len(plan.durations)
	format := plan.groupFormat()
	segmentPath := func(n int) string { return filepath.Join(opts.OutputDir, format.segmentName(n)) }

	waitAssembled := func(label string, from int) {
		t.Helper()
		select {
		case <-s.Done():
		case <-ctx.Done():
			t.Fatalf("%s: FFmpeg didn't finish", label)
		}
		// Done closes only after the final groups are assembled.
		for n := from; n < segments; n++ {
			if _, err := os.Stat(segmentPath(n)); err != nil {
				t.Fatalf("%s: segment %d of %d was never assembled", label, n, segments)
			}
		}
	}
	waitAssembled("from the start", 0)
	// An MPEG-TS segment carries its own program tables; fMP4 segments
	// follow the session's init.mp4.
	var init []byte
	if !mpegts {
		if init, err = os.ReadFile(filepath.Join(opts.OutputDir, "init.mp4")); err != nil {
			t.Fatal(err)
		}
	}
	starts := func() []float64 {
		t.Helper()
		reader := format.newReader(opts.OutputDir)
		out := make([]float64, segments)
		for n := range segments {
			data, err := os.ReadFile(segmentPath(n))
			if err != nil {
				t.Fatal(err)
			}
			if out[n], err = reader.start(data); err != nil {
				t.Fatalf("segment %d: %v", n, err)
			}
		}
		return out
	}
	// Within a run, consecutive segments start the planned duration apart.
	checkRun := func(label string, got []float64, from, to int) {
		t.Helper()
		for n := from; n < to-1; n++ {
			if d := got[n+1] - got[n]; math.Abs(d-plan.durations[n]) > 0.002 {
				t.Fatalf("%s: segment %d spans %.3fs, the playlist says %.3fs", label, n, d, plan.durations[n])
			}
		}
	}
	// The playlist ends with the video at 40s, not with the unselected audio
	// track at 60s.
	var total float64
	for _, d := range plan.durations {
		total += d
	}
	if math.Abs(total-40) > 0.041 {
		t.Fatalf("playlist runs %.3fs, want the video's 40s", total)
	}
	stream := filepath.Join(dir, "assembled"+format.ext)
	ffprobe := mediaprobe.FFprobePathFromFFmpeg(ffmpeg)
	// The assembled output's video, measured by ffprobe, runs as long as the
	// playlist says, in all and in its last segment, which the spacing of
	// segment starts doesn't cover.
	checkOutput := func(label string, got []float64) {
		t.Helper()
		joined := slices.Clone(init)
		for n := range segments {
			data, err := os.ReadFile(segmentPath(n))
			if err != nil {
				t.Fatal(err)
			}
			joined = append(joined, data...)
		}
		if mpegts {
			checkTransportContinuity(t, joined)
		}
		if err := os.WriteFile(stream, joined, 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(ctx, ffprobe, "-v", "error",
			"-show_entries", "packet=stream_index,pts_time,dts_time,duration_time", "-of", "csv=p=0", stream).Output()
		if err != nil {
			t.Fatalf("%s: ffprobe: %v", label, err)
		}
		firstPTS, end := math.Inf(1), math.Inf(-1)
		lastDTS := map[string]float64{}
		for line := range strings.FieldsSeq(string(out)) {
			fields := strings.Split(strings.TrimSuffix(line, ","), ",")
			if len(fields) != 4 {
				t.Fatalf("%s: ffprobe packet %q", label, line)
			}
			dts, err := strconv.ParseFloat(fields[2], 64)
			if err != nil {
				t.Fatalf("%s: ffprobe packet %q", label, line)
			}
			// Each stream's decode times rise through every join, the ones
			// between runs included.
			if last, ok := lastDTS[fields[0]]; ok && dts <= last {
				t.Fatalf("%s: stream %s decode time goes from %.4fs to %.4fs", label, fields[0], last, dts)
			}
			lastDTS[fields[0]] = dts
			if fields[0] != "0" {
				continue
			}
			p, err1 := strconv.ParseFloat(fields[1], 64)
			d, err2 := strconv.ParseFloat(fields[3], 64)
			if err1 != nil || err2 != nil {
				t.Fatalf("%s: ffprobe packet %q", label, line)
			}
			firstPTS, end = min(firstPTS, p), max(end, p+d)
		}
		if measured := end - firstPTS; math.Abs(measured-total) > 0.041 {
			t.Fatalf("%s: the video runs %.3fs, the playlist %.3fs", label, measured, total)
		}
		last := segments - 1
		if measured := end - firstPTS - (got[last] - got[0]); math.Abs(measured-plan.durations[last]) > 0.041 {
			t.Fatalf("%s: the last segment runs %.3fs, the playlist says %.3fs", label, measured, plan.durations[last])
		}
	}
	first := starts()
	checkRun("from the start", first, 0, segments)
	checkOutput("from the start", first)

	// A permission change invalidates cached timings, but it must
	// not end playback when a restart still produces the same cuts.
	checkMode := func() {
		t.Helper()
		if runtime.GOOS == "windows" {
			return
		}
		info, err := os.Stat(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(source, info.Mode().Perm()^0o200); err != nil {
			t.Fatal(err)
		}
		rebuild := opts
		rebuild.Reconstructed, rebuild.KeyframePlanned = true, true
		if restored, err := resolveCopyPlan(ctx, rebuild); err != nil || restored == nil || !slices.Equal(restored.durations, plan.durations) {
			t.Errorf("rebuild after changing mode: %v", err)
		}
	}
	checkMode()

	// Drop the second half, as if pruned, and restart mid-stream.
	const restartAt = 9
	for n := restartAt; n < segments; n++ {
		if err := os.Remove(segmentPath(n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := s.RestartSegment(ctx, restartAt); err != nil || !ok {
		t.Fatalf("RestartSegment = %v, %v", ok, err)
	}
	if o := s.Opts(); o.StartSegmentNumber != restartAt || o.SeekSeconds <= 0 {
		t.Fatalf("restart at segment %d seeking %.3fs, want segment %d mid-stream", o.StartSegmentNumber, o.SeekSeconds, restartAt)
	}
	waitAssembled("after a restart", restartAt)
	again := starts()
	for n := range restartAt {
		if again[n] != first[n] {
			t.Fatalf("segment %d changed across the restart", n)
		}
	}
	checkRun("after a restart", again, restartAt, segments)
	checkOutput("after a restart", again)
	// Segments from the two runs line up on one timeline.
	if seam := (again[restartAt] - again[restartAt-1]) - plan.durations[restartAt-1]; math.Abs(seam) > 0.002 {
		t.Fatalf("timeline steps %.3fs where the runs meet", seam)
	}
	// FFmpeg's seek for segment 1 aims at the keyframe before it. Where the
	// keyframes are closer together than the run's shift (close-keyframes),
	// it lands on an earlier one, and the run must still place its groups.
	// Restore the permissions before seeking again. This must compare
	// with the last accepted mode on disk and in the active session.
	checkMode()
	if err := os.Remove(segmentPath(1)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.RestartSegment(ctx, 1); err != nil || !ok {
		t.Fatalf("RestartSegment(1) = %v, %v", ok, err)
	}
	waitAssembled("after an early restart", 1)
	if mpegts {
		checkOutput("after an early restart", again)
	}
	if early := starts(); !slices.Equal(early, again) {
		t.Fatalf("segments after an early restart start at %v, want %v", early, again)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(opts.OutputDir, "gop*")); len(leftovers) != 0 {
		t.Fatalf("groups left after assembly: %v", leftovers)
	}

	// Decode across the restart, including FFmpeg's corrupt packet checks.
	decode := []string{"-v", "error", "-xerror", "-i", stream, "-f", "null", "-"}
	if out, err := exec.CommandContext(ctx, ffmpeg, decode...).CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("assembled stream doesn't decode cleanly (%v): %s", err, out)
	}
	if !mpegts {
		return
	}
	// A player can start at any MPEG-TS segment, which must then carry the
	// parameter sets its first keyframe needs: H.264 open-GOP keyframes get
	// them only from dump_extra. An access unit delimiter, which the
	// open-GOP source carries, must still come first.
	for n := range segments {
		out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", segmentPath(n), "-map", "0:v", "-f", "null", "-").CombinedOutput()
		if err != nil || bytes.Contains(out, []byte("PPS")) || bytes.Contains(out, []byte("SPS")) {
			t.Fatalf("segment %d doesn't decode on its own (%v): %s", n, err, out)
		}
		if codec != "h264" {
			continue
		}
		data, err := os.ReadFile(segmentPath(n))
		if err != nil {
			t.Fatal(err)
		}
		if nals := firstH264NALTypes(t, data); len(nals) < 3 || nals[0] != 9 || nals[1] != 7 || nals[2] != 8 {
			t.Fatalf("segment %d starts with NAL units %v, want AUD, SPS, PPS", n, nals)
		}
	}
}

// firstH264NALTypes returns the NAL unit types that start the first video PES
// of an MPEG-TS segment, from its first packet.
func firstH264NALTypes(t *testing.T, data []byte) []int {
	t.Helper()
	pmts := map[uint16]bool{}
	video := -1
	var payload []byte
	err := mpegtsPackets(data, func(pkt mpegtsPacket) (bool, error) {
		switch {
		case !pkt.pusi:
		case pkt.pid == 0:
			pids, err := mpegtsPATPrograms(pkt.payload)
			for _, pid := range pids {
				pmts[pid] = true
			}
			return false, err
		case pmts[pkt.pid] && video < 0:
			pid, err := mpegtsPMTVideoPID(pkt.payload)
			video = pid
			return false, err
		case int(pkt.pid) == video:
			header, _ := mpegtsPESHeader(pkt.payload)
			payload = pkt.payload[len(header):]
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var types []int
	for i := 0; i+3 < len(payload) && len(types) < 6; i++ {
		if payload[i] == 0 && payload[i+1] == 0 && payload[i+2] == 1 {
			types = append(types, int(payload[i+3]&0x1F))
			i += 3
		}
	}
	return types
}

// planOrNil is planCopySegments for a source whose start probes.
func planOrNil(t *testing.T, opts TranscodeOpts) *copySegmentPlan {
	t.Helper()
	plan, err := planCopySegments(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// A remount, SMB or FUSE can renumber an unchanged file, and chown or a backup
// touches only its ctime. A seek must survive all of them, and must still
// refuse other bytes under the same size and modification time.
func TestPlannedRestartFollowsTheSourceBytes(t *testing.T) {
	stamp := time.Unix(1770000000, 0)
	path := filepath.Join(t.TempDir(), "movie.mkv")
	replace := func(data string) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	replace("original")
	if copyTestVersion(t, path).Revision == "" {
		t.Skip("this filesystem has no file revision")
	}
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6}}, nil)
	loadKeyframeIndex = func(_ context.Context, path string) (keyframes.Index, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return keyframes.Index{}, err
		}
		return keyframes.Index{Keyframes: []float64{0, 2, 4, 6}, VideoEnd: 8, File: copyTestVersion(t, path), Sample: data}, nil
	}
	opts := plannedOpts()
	opts.InputPath = path
	plan := planOrNil(t, opts)
	if plan == nil {
		t.Fatal("no plan")
	}
	before := copyTestVersion(t, path).Revision
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if copyTestVersion(t, path).Revision == before {
		t.Log("the filesystem did not advance ctime")
	}
	if err := plan.checkSource(t.Context(), path); err != nil {
		t.Errorf("ctime alone ended the session: %v", err)
	}
	replace("original")
	if err := plan.checkSource(t.Context(), path); err != nil {
		t.Errorf("a new inode ended the session: %v", err)
	}
	// A mount that reports a wrong ctime for a moment changes it back while
	// the restart is still probing the file.
	probeInputStart = func(context.Context, TranscodeOpts) (float64, error) {
		probeInputStart = func(context.Context, TranscodeOpts) (float64, error) { return 0, nil }
		replace("original")
		return 0, nil
	}
	replace("original")
	if err := plan.checkSource(t.Context(), path); err != nil {
		t.Errorf("a change during the recheck ended the session: %v", err)
	}
	replace("replaced")
	if err := plan.checkSource(t.Context(), path); !errors.Is(err, ErrKeyframePlanChanged) {
		t.Errorf("accepted other bytes: %v", err)
	}
}

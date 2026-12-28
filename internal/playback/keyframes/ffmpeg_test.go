package keyframes

import (
	"bufio"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// These tests check the reader and planner against FFmpeg itself, on a file
// with irregular keyframes. They skip when ffmpeg or ffprobe isn't installed.

func requireFFmpeg(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err = exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	return ffmpeg, ffprobe
}

// irregularKeyframes are the forced keyframe times of the test file, with
// gaps both shorter and longer than the 2s segment length.
var irregularKeyframes = []float64{0, 0.9, 2.2, 2.6, 5.2, 7.2, 7.6, 8.9, 12.6, 13.0, 15.0, 17.6, 18.5}

func makeTestMKV(t *testing.T, ffmpeg string) string {
	t.Helper()
	times := make([]string, len(irregularKeyframes))
	for i, k := range irregularKeyframes {
		times[i] = strconv.FormatFloat(k, 'f', -1, 64)
	}
	path := filepath.Join(t.TempDir(), "in.mkv")
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "20", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "1000", "-sc_threshold", "0", "-bf", "0",
		"-force_key_frames", strings.Join(times, ","),
		"-c:a", "aac", path).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make the test file (%v): %s", err, out)
	}
	return path
}

// The plan must match the segments FFmpeg's HLS muxer writes for copied
// video, or the complete playlist would list durations the segments don't
// have.
func TestPlanSegmentsMatchesFFmpegHLS(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	// Regular 2s keyframes on a timeline that starts at 0.28s land exactly
	// on every target, which float error in the planner must not skip.
	// A second audio track FFmpeg doesn't select runs 10s past the video, so
	// the container's duration does too; the plan must still end with the
	// video.
	regular := filepath.Join(t.TempDir(), "regular.mkv")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=20",
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-g", "50", "-sc_threshold", "0", "-bf", "0",
		"-c:a", "aac", "-output_ts_offset", "0.28", regular).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg can't make the test file (%v): %s", err, out)
	}
	for name, path := range map[string]string{"irregular": makeTestMKV(t, ffmpeg), "regular with an offset": regular} {
		t.Run(name, func(t *testing.T) { checkPlanMatchesFFmpegHLS(t, ffmpeg, path) })
	}
}

func checkPlanMatchesFFmpegHLS(t *testing.T, ffmpeg, path string) {
	dir := t.TempDir()
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-i", path, "-map", "0:v:0", "-map", "0:a:0",
		"-copyts", "-avoid_negative_ts", "make_non_negative", "-start_at_zero",
		"-c:v", "copy", "-c:a", "copy",
		"-f", "hls", "-hls_time", "2", "-hls_list_size", "0",
		"-hls_segment_type", "fmp4",
		"-hls_segment_filename", filepath.Join(dir, "seg_%05d.m4s"),
		filepath.Join(dir, "stream.m3u8")).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	written := playlistDurations(t, filepath.Join(dir, "stream.m3u8"))

	// Plan as a session does: from the index, to the video's end.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := readPlanIndex(t.Context(), f, info.Size())
	if err != nil {
		t.Fatal(err)
	}
	planned := SegmentDurations(PlanSegments(idx.Keyframes, 2), idx.VideoEnd)
	if len(planned) != len(written) {
		t.Fatalf("planned %d segments %v, FFmpeg wrote %d %v", len(planned), planned, len(written), written)
	}
	var plannedTotal, writtenTotal float64
	for i := range written {
		tolerance := 0.002
		if i == len(written)-1 {
			// FFmpeg measures the last segment to a late packet, within a
			// frame of the video's end.
			tolerance = 0.041
		}
		if math.Abs(planned[i]-written[i]) > tolerance {
			t.Fatalf("segment %d: planned %.3fs, FFmpeg wrote %.3fs (planned %v, written %v)",
				i, planned[i], written[i], planned, written)
		}
		plannedTotal += planned[i]
		writtenTotal += written[i]
	}
	// Per-segment tolerances could hide drift that adds up.
	if math.Abs(plannedTotal-writtenTotal) > 0.041 {
		t.Fatalf("planned %.3fs in all, FFmpeg wrote %.3fs", plannedTotal, writtenTotal)
	}
}

func playlistDurations(t *testing.T, path string) []float64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var durations []float64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if v, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			d, err := strconv.ParseFloat(strings.TrimSuffix(v, ","), 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			durations = append(durations, d)
		}
	}
	return durations
}

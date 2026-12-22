package playback

import (
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// An audiobook HLS run plays several files as one timeline: each file starts
// at its catalog offset even when its predecessor is shorter than the catalog
// says, and a segment covers the same book time whether the run started at
// the beginning or with a seek into a later file.
func TestAudiobookHLSSegmentsKeepTheBookTimelineAcrossSeeks(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not found")
	}
	dir := t.TempDir()
	// The second file is 9.5 s long but cataloged as 10 s, as the catalog's
	// whole seconds round it.
	files := make([]AudiobookFile, 3)
	for i, actual := range []float64{10, 9.5, 7} {
		path := filepath.Join(dir, fmt.Sprintf("part%d.flac", i))
		out, err := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(300+100*i)+":sample_rate=48000",
			"-t", strconv.FormatFloat(actual, 'f', -1, 64), "-c:a", "flac", "-y", path).CombinedOutput()
		if err != nil {
			t.Fatalf("make %s: %v\n%s", path, err, out)
		}
		files[i] = AudiobookFile{Path: path, Duration: math.Ceil(actual)}
	}

	start := func(name string, segment int) (*TranscodeSession, string) {
		t.Helper()
		out := filepath.Join(dir, name)
		session, err := StartTranscode(t.Context(), TranscodeOpts{
			SessionID:           name,
			AudiobookFiles:      files,
			OutputDir:           out,
			FFmpegPath:          ffmpeg,
			HWAccel:             HWAccelNone,
			TargetCodecAudio:    "aac",
			TargetAudioChannels: 1,
			SourceAudioChannels: 1,
			SegmentDuration:     6,
			StartSegmentNumber:  segment,
			SeekSeconds:         float64(6 * segment),
			TotalDuration:       27,
		})
		if err != nil {
			t.Fatalf("StartTranscode: %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session, out
	}
	// packets returns the book times (less the MPEG-TS muxer's fixed
	// offset) at which segment n's first audio packet starts and its last
	// one ends.
	packets := func(session *TranscodeSession, out string, n int) (first, end float64) {
		t.Helper()
		name := fmt.Sprintf("seg_%05d.ts", n)
		lease, err := session.WaitForOpenSegmentContext(t.Context(), name, 30*time.Second)
		if err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		_ = lease.Close()
		probe, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-select_streams", "a:0",
			"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", filepath.Join(out, name)).Output()
		if err != nil {
			t.Fatalf("probe segment %d: %v", n, err)
		}
		lines := strings.Fields(string(probe))
		offset := float64(HLSMPEGTSTimestampOffset90k) / 90_000
		parse := func(line string) (pts, duration float64) {
			fields := strings.Split(line, ",")
			pts, err1 := strconv.ParseFloat(fields[0], 64)
			duration, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 != nil || err2 != nil {
				t.Fatalf("segment %d packet %q", n, line)
			}
			return pts - offset, duration
		}
		first, _ = parse(lines[0])
		last, duration := parse(lines[len(lines)-1])
		return first, last + duration
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 0.1 }

	fromStart, out := start("from-start", 0)
	for n := range 5 {
		if got, _ := packets(fromStart, out, n); !near(got, float64(6*n)) {
			t.Fatalf("segment %d starts at %.3f s of the book, want %d", n, got, 6*n)
		}
	}
	// The third file starts at 20 s, its catalog offset, not at 19.5 s
	// where the second file's audio ends, so the book ends at 27 s.
	if _, end := packets(fromStart, out, 4); !near(end, 27) {
		t.Fatalf("the book ends at %.3f s, want 27", end)
	}

	// A run that starts with a seek into the second file puts its segments
	// where the run from the start put them.
	seeked, out := start("seeked", 3)
	for n := 3; n < 5; n++ {
		if got, _ := packets(seeked, out, n); !near(got, float64(6*n)) {
			t.Fatalf("after a seek segment %d starts at %.3f s of the book, want %d", n, got, 6*n)
		}
	}
}

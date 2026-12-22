package playback

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Copied segments are as long as the source's keyframes make them, so the
// throttle must measure the lead from their durations, not from the requested
// segment length.
func TestTranscodeThrottlerCountsCopiedSegmentDurations(t *testing.T) {
	const threshold = 300
	tests := []struct {
		name      string
		durations []float64
		// want is the commands sent while the client has segment 0, then 1.
		want string
	}{
		{name: "long segments pause at the threshold", durations: slices.Repeat([]float64{10}, 31), want: "pu"},
		{name: "short segments run on to it", durations: slices.Repeat([]float64{1}, 201), want: ""},
		// A timestamp gap in the source, not media the client can play.
		{name: "one huge duration is not a full buffer", durations: []float64{2, 2, 90000, 2}, want: ""},
	}
	for _, tt := range tests {
		for _, planned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/planned=%t", tt.name, planned), func(t *testing.T) {
				session := copySessionWithOutput(t, tt.durations, planned)
				writer := &recordingWriteCloser{}
				throttler := NewTranscodeThrottler(session, writer, threshold, 2)

				throttler.CheckOnce()
				session.lastRequestedSegment = 1
				throttler.CheckOnce()

				if writer.writes != tt.want {
					t.Fatalf("commands = %q, want %q", writer.writes, tt.want)
				}
			})
		}
	}
}

// copySessionWithOutput is a running copy session whose FFmpeg has produced a
// segment of each duration, from a keyframe plan or as its own playlist.
func copySessionWithOutput(t *testing.T, durations []float64, planned bool) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	session := &TranscodeSession{outputDir: dir, running: true, opts: plannedOpts(), generationStartedAt: now.Add(-time.Minute)}
	if planned {
		session.copyPlan = &copySegmentPlan{durations: durations}
		session.copyGroups = newCopyGroupAssembler(dir, session.copyPlan)
		session.copyGroups.startRun(0, "audio", 0)
		session.copyGroups.run.lastProducedAt = now
		for n := range durations {
			session.copyGroups.assembled[n] = true
		}
		return session
	}
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for n, d := range durations {
		fmt.Fprintf(&playlist, "#EXTINF:%.6f,\n%s\n", d, segmentFilename(n, session.opts))
	}
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(playlist.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSegmentFile(t, dir, segmentFilename(len(durations)-1, session.opts), []byte("x"), now)
	return session
}

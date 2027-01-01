//go:build linux

package intromarkers

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// Every marker analysis ffmpeg process — scheduled, admin refresh, and
// playback-triggered alike — must run at background OS priority (nice 19) so
// marker extraction never preempts active playback or transcoding.
func TestAnalysisFFmpegRunsAtBackgroundPriority(t *testing.T) {
	var (
		lowered  bool
		probeErr error
	)
	procgroup.OnDiscardedThread(func() {
		lowered, probeErr = procgroup.LowerThread(19)
	})
	if probeErr != nil {
		t.Skipf("cannot lower thread priority here: %v", probeErr)
	}
	if !lowered {
		t.Skip("the test already runs at nice 19 or lower")
	}

	candidate := Candidate{
		FileID:          1,
		FilePath:        "/media/show/S01E01.mkv",
		DurationSeconds: 1500,
		CodecVideo:      "h264",
		CodecAudio:      "aac",
	}
	segment := Segment{Start: 60, End: 120, Confidence: 0.95, Algorithm: ChapterAlgorithm}
	silenceWindow := fingerprintWindow{Start: 1200, End: 1212}

	for _, mode := range []struct {
		name     string
		playback bool
	}{
		{"background", false},
		{"playback", true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := t.Context()
			if mode.playback {
				ctx = WithPlaybackPriority(ctx)
			}
			out := filepath.Join(t.TempDir(), "stats")
			ffmpeg := writeFakeFFmpeg(t, fmt.Sprintf(
				"cat /proc/$$/stat >> %q\necho 'frame=    0 fps=0.0 q=-0.0 Lsize=N/A' >&2\nprintf '\\001\\000\\000\\000'",
				out,
			))
			cfg := DefaultConfig(ffmpeg)
			extractor := NewChromaprintExtractor(cfg)
			extractor.hardware.Set("none", "")
			refiner := NewSilenceBoundaryRefiner(cfg)

			runs := []struct {
				name string
				run  func() error
			}{
				{"intro fingerprint", func() error {
					_, _, err := extractor.Extract(ctx, candidate)
					return err
				}},
				{"credits fingerprint", func() error {
					_, _, err := extractor.ExtractCredits(ctx, candidate)
					return err
				}},
				{"episode credits tail", func() error {
					_, err := extractor.SampleCreditsTail(ctx, candidate, false)
					return err
				}},
				{"movie credits tail", func() error {
					_, err := extractor.SampleMovieTail(ctx, candidate)
					return err
				}},
				{"movie credits silence", func() error {
					_, err := extractor.SampleMovieSilences(ctx, candidate, silenceWindow)
					return err
				}},
				{"chapter silence refinement", func() error {
					_, _, err := refiner.RefineChapterEnd(ctx, candidate, segment)
					return err
				}},
			}

			for _, tc := range runs {
				t.Run(tc.name, func(t *testing.T) {
					if err := os.Remove(out); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if err := tc.run(); err != nil {
						t.Fatalf("%s: %v", tc.name, err)
					}
					data, err := os.ReadFile(out)
					if err != nil {
						t.Fatal(err)
					}
					lines := strings.Split(strings.TrimSpace(string(data)), "\n")
					if len(lines) == 0 || lines[0] == "" {
						t.Fatalf("%s: fake ffmpeg did not run", tc.name)
					}
					for i, line := range lines {
						nice := parseProcStatNice(t, line)
						if nice != 19 {
							t.Fatalf("%s invocation %d ran at nice %d, want 19 (background)", tc.name, i+1, nice)
						}
					}
				})
			}
		})
	}
}

func parseProcStatNice(t *testing.T, stat string) int {
	t.Helper()
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		t.Fatalf("malformed /proc/pid/stat line: %q", stat)
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 17 {
		t.Fatalf("too few fields in /proc/pid/stat line: %q", stat)
	}
	nice, err := strconv.Atoi(fields[16])
	if err != nil {
		t.Fatalf("invalid nice value in %q: %v", stat, err)
	}
	return nice
}

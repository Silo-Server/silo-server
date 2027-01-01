package mediasample

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// TestRunSheetsSplitMatchesOneReader reads long-GOP clips, whose samples share
// keyframes, with one ffmpeg and with several. The sheets must be the same
// bytes: a split Matroska list whose repeats are still repaired, and the lists
// a split would read differently left whole: an MP4's, and an open-GOP HEVC
// file's, which falls back to sample times. Only ffmpeg shows this; encoding
// the clips takes a few seconds.
func TestRunSheetsSplitMatchesOneReader(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	for _, tc := range []struct {
		name    string
		seconds []float64
		encode  []string
		split   bool
	}{
		{"a.mkv", secondsFrom(2.5, 5, 36), []string{"-r", "10", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "80", "-sc_threshold", "0"}, true},
		{"a.mp4", secondsFrom(2.5, 5, 36), []string{"-r", "10", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "200", "-sc_threshold", "0"}, false},
		{"open-gop.mkv", secondsFrom(3, 6, 26), []string{
			"-t", "156", "-c:v", "libx265", "-preset", "ultrafast", "-x265-params",
			"log-level=error:keyint=128:min-keyint=128:scenecut=0:open-gop=1:bframes=3:b-adapt=0:pools=1:frame-threads=1",
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clip := filepath.Join(t.TempDir(), tc.name)
			if out, err := exec.Command(ffmpeg, slices.Concat([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=96x54:r=25:d=180"},
				tc.encode, []string{clip})...).CombinedOutput(); err != nil {
				t.Skipf("cannot make the clip: %v: %s", err, out)
			}
			read := func(readers int) (Result, int) {
				// longest is the most entries one ffmpeg read keyframes for.
				var longest atomic.Int32
				count := func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
					if stdin != nil {
						list, err := io.ReadAll(stdin)
						if err != nil {
							return err
						}
						stdin = bytes.NewReader(list)
						if slices.Contains(args, keyframeSkipFrame) {
							entries := int32(bytes.Count(list, []byte("\ninpoint ")))
							for old := longest.Load(); entries > old && !longest.CompareAndSwap(old, entries); old = longest.Load() {
							}
						}
					}
					state, err := execFFmpeg(ctx, false, name, args, stdin, stdout, stderr)
					if err == nil && !state.Success() {
						t.Errorf("ffmpeg %s", state)
					}
					return err
				}
				req := sheetsRequest(tc.seconds, 6, 6)
				req.Input, req.Threads, req.Readers = clip, readers, readers
				result, err := Runner{FFmpegPath: ffmpeg, Exec: count}.Run(t.Context(), req)
				if err != nil {
					t.Fatalf("%d readers: %v", readers, err)
				}
				return result, int(longest.Load())
			}
			one, whole := read(1)
			two, longest := read(2)
			if split := longest < whole; split != tc.split {
				t.Fatalf("read %d of %d entries at once, want split=%t", longest, whole, tc.split)
			}
			if two.SheetFrames != one.SheetFrames || !bytes.Equal(two.Sheets[0].JPEG, one.Sheets[0].JPEG) {
				t.Fatalf("two readers gave %+v, want the sheet one gave, %+v", two.SheetFrames, one.SheetFrames)
			}
		})
	}
}

// TestRunSheetsSplitFallsBackToOneReader gives every partial list a sample
// without a frame, more than a repair may be left with. The whole list must
// then be read by one ffmpeg, which finds them all, rather than the
// incomplete split being published with filled cells.
func TestRunSheetsSplitFallsBackToOneReader(t *testing.T) {
	seconds := secondsFrom(5, 10, 2*minReaderEntries)
	previous := lookupKeyframes
	lookupKeyframes = func(context.Context, string) []float64 { return seconds }
	t.Cleanup(func() { lookupKeyframes = previous })
	var partial atomic.Int32
	exec := func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		fake := &fakeSheets{format: "matroska,webm"}
		if slices.Contains(args, "concat") {
			list, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			for _, at := range seconds {
				if strings.Contains(string(list), "file_packet_meta sample "+formatSampleSeconds(at)+"\n") {
					fake.frames = append(fake.frames, tagged(100, at))
				}
			}
			if len(fake.frames) < len(seconds) {
				partial.Add(1)
				fake.frames = fake.frames[1:]
			}
		}
		return fake.exec(ctx, name, args, nil, stdout, stderr)
	}
	req := sheetsRequest(seconds, 4, 4)
	req.Threads, req.Readers = 2, 2
	result, err := Runner{Exec: exec}.Run(t.Context(), req)
	if err != nil || result.SheetFrames != (SheetFrames{Decoded: len(seconds)}) {
		t.Fatalf("frames %+v error %v, want every sample decoded", result.SheetFrames, err)
	}
	if partial.Load() == 0 {
		t.Fatal("the list was never split")
	}
}

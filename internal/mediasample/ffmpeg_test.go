package mediasample

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// realFFmpeg returns an ffmpeg from PATH and its capabilities, or skips.
func realFFmpeg(t *testing.T) (string, Capabilities) {
	t.Helper()
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	caps, err := LoadCapabilities(ctx, path)
	if err != nil {
		t.Skipf("ffmpeg capabilities unavailable: %v", err)
	}
	return path, caps
}

// TestRunSheetsRejectsPrematureEOFWithRealFFmpeg requests an eight-second
// timeline from a two-second MPEG-TS source. A complete source's final
// eight-second GOP must still provide every preview, including when the
// sample window and the container timestamps start after zero.
func TestRunSheetsRejectsPrematureEOFWithRealFFmpeg(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	for _, shift := range []int{0, 10} {
		for _, offset := range []float64{0, 11.4} {
			if shift > 0 && offset > 0 {
				continue // each start after zero is covered on its own
			}
			for _, duration := range []int{2, 8} {
				t.Run(fmt.Sprintf("sample-shift-%d/container-offset-%g/duration-%d", shift, offset, shift+duration), func(t *testing.T) {
					clip := filepath.Join(t.TempDir(), "clip.ts")
					args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i",
						fmt.Sprintf("color=c=gray:s=64x36:r=24:d=%d", shift+duration), "-c:v", "libx264",
						"-threads", "1", "-g", "240", "-keyint_min", "240", "-sc_threshold", "0", "-bf", "2",
						"-output_ts_offset", formatSeconds(offset), clip}
					if output, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
						t.Skipf("cannot generate the clip: %v: %s", err, output)
					}
					if offset > 0 {
						output, err := exec.Command(ffmpeg, probeArgs(clip)...).CombinedOutput()
						if err != nil {
							t.Fatalf("probe shifted clip: %v: %s", err, output)
						}
						header := &inputHeaderParser{}
						for line := range strings.SplitSeq(string(output), "\n") {
							header.line(line)
						}
						if header.info.StartSeconds < offset {
							t.Fatalf("container starts at %g, want at least %g", header.info.StartSeconds, offset)
						}
					}
					for _, readThrough := range []bool{false, true} {
						t.Run(fmt.Sprintf("read-through-%t", readThrough), func(t *testing.T) {
							req := Request{Input: clip, Samples: &Samples{Seconds: secondsFrom(float64(shift+1), 2, 4), ReadThrough: readThrough},
								Sheets: &SheetsOutput{TileWidth: 24, TileHeight: 16, Columns: 2, Rows: 2, Quality: 80}, Threads: 1}
							ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
							defer cancel()
							result, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req)
							if duration == 2 {
								failure, ok := errors.AsType[*Error](err)
								if !ok || failure.Reason != ReasonEmpty {
									t.Fatalf("frames %+v error %v, want sparse output rejected", result.SheetFrames, err)
								}
							} else if err != nil || result.SheetFrames != (SheetFrames{Decoded: 4}) {
								t.Fatalf("valid final GOP: frames %+v error %v", result.SheetFrames, err)
							}
						})
					}
				})
			}
		}
	}
}

// TestRunSheetsReadsPastDamagedH264PacketsInAnMP4 samples an H.264 MP4 in
// which two sampled stretches each hold a non-keyframe packet whose first NAL
// length runs past the packet. The concat demuxer's default conversion to
// Annex B fails on such a packet and ends the whole list, so every later
// sample went unread, and the repair, a list too, stopped at the second one
// (issue 5829). Each sample's keyframe is intact and must decode.
func TestRunSheetsReadsPastDamagedH264PacketsInAnMP4(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=100:size=128x72:rate=30",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-x264-params", "keyint=30:min-keyint=30:scenecut=0:bframes=0", "-an", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	output, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time,pos,flags", "-of", "csv=p=0", clip).Output()
	if err != nil {
		t.Fatalf("probe packets: %v", err)
	}
	file, err := os.OpenFile(clip, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The packets 0.1 s into the 25 s and 85 s samples' stretches.
	damage := map[string]bool{"25.100000": true, "85.100000": true}
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) < 3 || !damage[fields[0]] || strings.Contains(fields[2], "K") {
			continue
		}
		offset, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte{0x01, 0x4d, 0x00, 0x1f}, offset); err != nil {
			t.Fatal(err)
		}
		delete(damage, fields[0])
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if len(damage) > 0 {
		t.Fatalf("no non-keyframe packet to damage at %v", damage)
	}

	req := Request{Input: clip, Samples: &Samples{Seconds: secondsFrom(5, 10, 10)},
		Sheets: &SheetsOutput{TileWidth: 24, TileHeight: 16, Columns: 5, Rows: 2, Quality: 80}, Threads: 1}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req)
	if err != nil {
		t.Fatalf("sampling an MP4 with damaged packets in two sampled stretches: %v", err)
	}
	if result.SheetFrames.Decoded != 10 || result.SheetFrames.Filled != 0 {
		t.Fatalf("frames %+v, want all 10 samples decoded", result.SheetFrames)
	}
}

// TestRunKeyframesOnlyWindowToleratesDamagedNonKeyframes reads the keyframes
// of a window whose non-keyframe packets the H.264 decoder rejects. A
// keyframes-only read never counts the frames it skips, so ffmpeg 8.1 and
// later would put its decode error rate over the default limit and exit 69
// although every keyframe decodes (issue 5558).
func TestRunKeyframesOnlyWindowToleratesDamagedNonKeyframes(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=40:size=128x72:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=40",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-g", "120", "-keyint_min", "120", "-sc_threshold", "0",
		"-c:a", "aac", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	output, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pos,flags", "-of", "csv=p=0", clip).Output()
	if err != nil {
		t.Fatalf("probe packets: %v", err)
	}
	file, err := os.OpenFile(clip, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	damaged := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		pos, flags, _ := strings.Cut(line, ",")
		offset, err := strconv.ParseInt(pos, 10, 64)
		if err != nil || strings.Contains(flags, "K") {
			continue
		}
		// An MP4 packet starts with its first NAL unit's length; one past
		// the packet's size makes the decoder reject the packet.
		if _, err := file.WriteAt([]byte{0x60, 0x09, 0xfa, 0x02}, offset); err != nil {
			t.Fatal(err)
		}
		damaged++
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if damaged == 0 {
		t.Fatal("no non-keyframe packet to damage")
	}

	req := Request{Input: clip, Window: &Window{StartSeconds: 10, DurationSeconds: 30, KeyframesOnly: true},
		Stats: &StatsOutput{CropWidth: 1, CropHeight: 1, Width: 64, BlackThresholds: []int{32}},
		Audio: &AudioOutput{Silence: &SilenceParams{NoiseDB: -50, MinSeconds: 0.5}}, Threads: 1}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req)
	if err != nil {
		t.Fatalf("keyframes-only window over damaged non-keyframes: %v", err)
	}
	if len(result.Frames) != 6 {
		t.Fatalf("decoded %d keyframes, want the window's 6", len(result.Frames))
	}
}

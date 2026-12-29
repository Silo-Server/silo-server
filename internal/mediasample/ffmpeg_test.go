package mediasample

import (
	"context"
	"errors"
	"math"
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

// TestRunSheetsReadsPastDamagedH264PacketsInAnMP4 samples an H.264 MP4 in
// which two sampled stretches each hold a non-keyframe packet whose first NAL
// length runs past the packet. The concat demuxer's default conversion to
// Annex B fails on such a packet and ends the whole list, so every later
// sample went unread, and the repair, a list too, stopped at the second one
// (issue 5829). Each sample's keyframe is intact and must decode: the first
// read still stops after the 25 s sample, and the repair of the missing
// cells, which hands the packets over as stored, reads the rest.
func TestRunSheetsReadsPastDamagedH264PacketsInAnMP4(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=100:size=128x72:rate=30",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-x264-params", "keyint=30:min-keyint=30:scenecut=0:bframes=0", "-an", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	// The packets 0.1 s into the 25 s and 85 s samples' stretches.
	if damaged := damagePackets(t, clip, func(pts float64, _ bool) bool {
		return math.Abs(pts-25.1) < 0.005 || math.Abs(pts-85.1) < 0.005
	}); damaged != 2 {
		t.Fatalf("damaged %d packets, want the 2 at 25.1 s and 85.1 s", damaged)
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

// TestRunSheetsRereadsAnOpenGOPH264MP4 samples an open-GOP H.264 MP4 that a
// keyframes-only read decodes almost nothing of, then the same file with the
// keyframes of its second half damaged. Only ffmpeg shows that decoding the
// reference pictures recovers the first, and that its parser hides the lost
// keyframes of the second. Encoding and reading the clip takes seconds.
func TestRunSheetsRereadsAnOpenGOPH264MP4(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=100:size=128x72:rate=25",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-x264-params", "keyint=125:min-keyint=125:scenecut=0:open-gop=1:bframes=3:b-adapt=0", "-an", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	req := Request{Input: clip, Samples: &Samples{Seconds: secondsFrom(5, 10, 10)},
		Sheets: &SheetsOutput{TileWidth: 24, TileHeight: 16, Columns: 5, Rows: 2, Quality: 80}, Threads: 1}
	result, err := (Runner{FFmpegPath: ffmpeg}).Run(t.Context(), req)
	if err != nil || result.SheetFrames != (SheetFrames{Decoded: 10}) {
		t.Fatalf("frames %+v error %v, want all 10 samples decoded", result.SheetFrames, err)
	}

	damagePackets(t, clip, func(pts float64, key bool) bool { return key && pts > 50 })
	result, err = (Runner{FFmpegPath: ffmpeg}).Run(t.Context(), req)
	if failure, ok := errors.AsType[*Error](err); !ok || failure.Reason != ReasonEmpty {
		t.Fatalf("frames %+v error %v, want the damaged file refused", result.SheetFrames, err)
	}
}

// damagePackets overwrites the first NAL unit length of each video packet of
// the MP4 at clip whose presentation time and keyframe flag pick accepts, and
// returns how many it damaged. An MP4 packet starts with that length; one far
// past the packet's size makes the packet malformed.
func damagePackets(t *testing.T, clip string, pick func(pts float64, key bool) bool) int {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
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
	damaged := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) < 3 {
			continue
		}
		pts, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || !pick(pts, strings.Contains(fields[2], "K")) {
			continue
		}
		offset, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte{0x01, 0x4d, 0x00, 0x1f}, offset); err != nil {
			t.Fatal(err)
		}
		damaged++
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return damaged
}

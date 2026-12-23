package playback

import (
	"context"
	"encoding/json"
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

// Exercise the production argument builder with cheap, synthetic variable-GOP
// media. A source timestamp offset catches confusion between raw PTS and the
// source-relative currentTime exposed to clients.
func TestCompatCopySeekSourceTimelineRealFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe := ffprobePathFromFFmpeg(ffmpeg)
	if _, err := exec.LookPath(ffprobe); err != nil {
		t.Skip("ffprobe is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	run := func(binary string, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", filepath.Base(binary), err, out)
		}
		return out
	}
	encoders := run(ffmpeg, "-hide_banner", "-encoders")
	if !strings.Contains(string(encoders), "libx264") {
		t.Skip("libx264 is unavailable")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "variable-gop.mkv")
	run(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24", "-t", "60",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "2000", "-bf", "2",
		"-sc_threshold", "0", "-force_key_frames", "0,11,29,41,53",
		"-an", source)
	// Shifted copies only: a zero offset is the same path with nothing to
	// confuse, and Matroska and MP4 differ in how copy seeks land.
	shifted := filepath.Join(dir, "shifted.mkv")
	run(ffmpeg, "-v", "error", "-i", source, "-c", "copy", "-output_ts_offset", "7", shifted)
	shiftedMP4 := filepath.Join(dir, "shifted.mp4")
	run(ffmpeg, "-v", "error", "-i", source, "-c", "copy", "-output_ts_offset", "7", shiftedMP4)
	for _, tc := range []struct {
		input             string
		requested, anchor float64
	}{
		{shifted, 47, 41},
		// An exact keyframe seek is the recovery boundary that regressed in
		// #839: Matroska emits the preceding keyframe while MP4 starts at the
		// requested one.
		{shifted, 29, 11},
		{shiftedMP4, 29, 29},
	} {
		input, requested := tc.input, tc.requested
		t.Run(fmt.Sprintf("%s/seek-%g", filepath.Base(input), requested), func(t *testing.T) {
			anchor, segment, err := ResolveCopySeekAnchor(ctx, ffmpeg, input, requested, 2)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(anchor-tc.anchor) > 0.001 || segment != int(tc.anchor/2) {
				t.Fatalf("resolved anchor = %v, segment = %d; want %v, %d", anchor, segment, tc.anchor, int(tc.anchor/2))
			}
			output := t.TempDir()
			opts := TranscodeOpts{InputPath: input, OutputDir: output, SessionID: "compat-seek-test",
				SourceVideoCodec: "h264", SeekSeconds: requested, StreamOriginSeconds: anchor,
				CopySeekAnchorResolved: true, TargetCodecVideo: "copy", TargetCodecAudio: "copy",
				SegmentDuration: 2, StartSegmentNumber: segment, FFmpegPath: ffmpeg}
			run(ffmpeg, buildFFmpegArgs(opts)...)
			manifest, err := os.ReadFile(filepath.Join(output, "stream.m3u8"))
			if err != nil {
				t.Fatal(err)
			}
			aligned, err := AlignRealManifestToSourceTimeline(manifest, opts, "gap.m4s")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(manifest), fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", segment)) {
				t.Fatalf("FFmpeg media sequence does not match anchor segment %d: %s", segment, manifest)
			}
			if !strings.Contains(string(aligned), "#EXT-X-MEDIA-SEQUENCE:0\n") {
				t.Fatalf("source-aligned sequence does not include the omitted prefix: %s", aligned)
			}
			// Resolve a surviving fragment without an observed prefix, as after
			// playlist eviction or reconstruction on another server instance.
			timeline, err := parseManifestTimeline(manifest)
			if err != nil || len(timeline.entries) < 2 {
				t.Fatalf("fixture timeline: %v", err)
			}
			session := &TranscodeSession{opts: opts, outputDir: output}
			evicted := timeline
			evicted.entries = timeline.entries[1:]
			origin, err := session.copyManifestOrigin(opts, 0, evicted)
			if err != nil || math.Abs(origin-(anchor+timeline.entries[0].duration)) > 0.002 {
				t.Fatalf("evicted fragment origin=%g want=%g: %v", origin, anchor+timeline.entries[0].duration, err)
			}
			var prefix float64
			gap := false
			for line := range strings.SplitSeq(string(aligned), "\n") {
				if line == "#EXT-X-GAP" {
					gap = true
				}
				if strings.HasPrefix(line, "#EXTINF:") {
					if !gap {
						break
					}
					duration, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), 64)
					if err != nil {
						t.Fatal(err)
					}
					prefix += duration
					gap = false
				}
			}
			var packets struct {
				Packets []struct {
					PTS string `json:"pts_time"`
				} `json:"packets"`
			}
			raw := run(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_packets",
				"-show_entries", "packet=pts_time", "-of", "json", filepath.Join(output, "stream.m3u8"))
			if err := json.Unmarshal(raw, &packets); err != nil {
				t.Fatal(err)
			}
			if len(packets.Packets) == 0 {
				t.Fatal("no video packets")
			}
			first, err := strconv.ParseFloat(packets.Packets[0].PTS, 64)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(first-prefix) > 0.002 {
				t.Fatalf("source origin mismatch: requested=%g anchor=%g gap-prefix=%g first-fragment-PTS=%g", requested, anchor, prefix, first)
			}
			closest := math.Inf(1)
			for _, packet := range packets.Packets {
				pts, err := strconv.ParseFloat(packet.PTS, 64)
				if err != nil {
					t.Fatal(err)
				}
				closest = min(closest, math.Abs(pts-requested))
			}
			if closest > 0.5 {
				t.Fatalf("requested source time %g absent from fragments: nearest distance=%g", requested, closest)
			}
			t.Logf("requested=%g anchor=%g firstPTS=%g prefix=%g segment=%d nearest-target=%g", requested, anchor, first, prefix, segment, closest)
		})
	}
}

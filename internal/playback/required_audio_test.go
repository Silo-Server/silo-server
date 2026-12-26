package playback

import (
	"context"
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hlsAudioTools(t *testing.T) (string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe := ffprobePathFromFFmpeg(ffmpeg)
	if _, err := exec.LookPath(ffprobe); err != nil {
		t.Skip("ffprobe is not installed beside ffmpeg")
	}
	return ffmpeg, ffprobe
}

func TestHLSRequiresNegotiatedAudioTrack(t *testing.T) {
	ffmpeg, ffprobe := hlsAudioTools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mkv")
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=10:duration=1", "-f", "lavfi", "-i", "sine=frequency=1000:duration=1", "-c:v", "mpeg4", "-c:a", "ac3", "-shortest", source)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	for _, tc := range []struct {
		name                           string
		index                          int
		required, wantError, wantAudio bool
	}{
		{name: "missing negotiated ordinal", index: 1, required: true, wantError: true},
		{name: "present negotiated AC3", required: true, wantAudio: true},
		{name: "legacy missing ordinal", index: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := TranscodeOpts{InputPath: source, OutputDir: t.TempDir(), TargetCodecVideo: "copy", TargetCodecAudio: "copy", SourceVideoCodec: "mpeg4", AudioTrackIndex: tc.index, RequireAudioTrack: tc.required, SegmentDuration: 1}
			output, err := exec.CommandContext(ctx, ffmpeg, buildFFmpegArgs(opts)...).CombinedOutput()
			if tc.wantError {
				if err == nil {
					t.Fatal("missing negotiated audio produced successful video-only HLS")
				}
				return
			}
			if err != nil {
				t.Fatalf("HLS: %v: %s", err, output)
			}
			probe, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", filepath.Join(opts.OutputDir, "init.mp4")).CombinedOutput()
			if err != nil {
				t.Fatalf("probe: %v: %s", err, probe)
			}
			if got := strings.Contains(string(probe), "ac3"); got != tc.wantAudio {
				t.Fatalf("AC3 present=%v, want %v: %s", got, tc.wantAudio, probe)
			}
		})
	}
}

// Only the muxed packets tell us whether the last segments still carry both
// tracks and whether a restart in the silent tail kept the source clock.
func TestHLSTranscodeShortAudio(t *testing.T) {
	ffmpeg, ffprobe := hlsAudioTools(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := func(tool string, args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", filepath.Base(tool), err, out)
		}
		return out
	}
	if !strings.Contains(string(run(ffmpeg, "-hide_banner", "-encoders")), "libx264") {
		t.Skip("libx264 is unavailable")
	}
	source := filepath.Join(t.TempDir(), "short-audio.mkv")
	run(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=24:duration=9",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:v", "ffv1", "-c:a", "pcm_s16le", source)
	for _, seek := range []float64{0, 6} {
		opts := TranscodeOpts{
			InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone,
			SourceVideoCodec: "ffv1", TargetCodecVideo: transcodeCodecH264, TargetCodecAudio: "aac",
			SeekSeconds: seek, SegmentDuration: 2, StartSegmentNumber: int(seek) / 2,
		}
		run(ffmpeg, buildFFmpegArgs(opts)...)
		data := run(ffprobe, "-v", "error", "-show_entries", "packet=codec_type,pts_time",
			"-of", "json", filepath.Join(opts.OutputDir, "stream.m3u8"))
		var report struct {
			Packets []struct {
				Type string  `json:"codec_type"`
				PTS  float64 `json:"pts_time,string"`
			} `json:"packets"`
		}
		if err := json.Unmarshal(data, &report); err != nil {
			t.Fatal(err)
		}
		for _, track := range []string{"video", "audio"} {
			first, last := math.Inf(1), math.Inf(-1)
			for _, packet := range report.Packets {
				if packet.Type == track {
					pts := packet.PTS - float64(HLSMPEGTSTimestampOffset90k)/90_000
					first, last = min(first, pts), max(last, pts)
				}
			}
			if math.Abs(first-seek) > 0.1 || math.Abs(last-9) > 0.1 {
				t.Errorf("%s spans %.3f to %.3f, want %.3f to 9 seconds", track, first, last, seek)
			}
		}
	}
}

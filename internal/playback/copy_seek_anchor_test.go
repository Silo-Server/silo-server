package playback

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A file whose stored duration outlasts its video and audio (#5127) starts an
// encoded transcode inside that tail at the segment that holds its last video
// keyframe, and anywhere else where it was asked to. Matroska seeks back to
// the last keyframe; MPEG-TS seeks forward, past it, so its probe looks again
// from earlier, and its transcode would write no video from a segment after
// that keyframe (here at 16 s of 19 s of video, on timestamps that start at
// 1000 s).
func TestResolveTranscodeStartMovesATailStartToTheLastVideoSegment(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath(ffprobePathFromFFmpeg(ffmpegPath)); err != nil {
		t.Skip("ffprobe is not installed beside ffmpeg")
	}
	dir := t.TempDir()
	subtitlePath := filepath.Join(dir, "tail.srt")
	if err := os.WriteFile(subtitlePath, []byte("1\n00:00:28,000 --> 00:00:30,000\nend credits\n"), 0o644); err != nil {
		t.Fatalf("write subtitle: %v", err)
	}
	encodeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	encode := func(path, seconds string, extra ...string) {
		args := append([]string{
			"-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24:duration=" + seconds,
			"-f", "lavfi", "-i", "sine=frequency=440:duration=" + seconds,
		}, extra...)
		args = append(args, "-c:v", "mpeg2video", "-c:a", "mp2", "-y", path)
		if output, err := exec.CommandContext(encodeCtx, ffmpegPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v\n%s", path, err, output)
		}
	}
	mkvPath := filepath.Join(dir, "tail.mkv")
	encode(mkvPath, "20", "-i", subtitlePath, "-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:s", "srt")
	tsPath := filepath.Join(dir, "tail.ts")
	// Broadcast captures rarely start at zero.
	encode(tsPath, "19", "-g", "96", "-output_ts_offset", "1000")

	for _, tc := range []struct {
		name      string
		path      string
		requested float64
		duration  float64
		want      float64
		keyframe  float64 // the last one at or before requested
		reaches   bool    // whether the video still has a picture there
	}{
		{name: "mkv inside the tail", path: mkvPath, requested: 24, duration: 30, want: 18},
		{name: "mkv inside the last video segment", path: mkvPath, requested: 19, duration: 30, want: 19, reaches: true},
		// Outside the window the file is not read: the path does not exist.
		{name: "start before the probe window", path: filepath.Join(dir, "missing.mkv"), requested: 10, duration: 120, want: 10, keyframe: 9, reaches: true},
		// A tail longer than the probe window (61 s past 19 s of video).
		{name: "mpegts inside a long tail", path: tsPath, requested: 75, duration: 80, want: 16},
		// With no stored end to probe from, nothing is read either.
		{name: "no stored duration", path: filepath.Join(dir, "missing.mkv"), requested: 60, want: 60},
		// Too far before the stored end for a transcode's probe.
		{name: "mkv far past its last keyframe", path: mkvPath, requested: 60, duration: 180, want: 60, keyframe: 19.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTranscodeStart(context.Background(), ffmpegPath, tc.path, tc.requested, tc.duration, 2)
			if err != nil {
				t.Fatalf("ResolveTranscodeStart: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ResolveTranscodeStart(%v) = %v, want %v", tc.requested, got, tc.want)
			}
			// An exact remux start past the video would show no picture.
			if reaches, err := VideoReaches(context.Background(), ffmpegPath, tc.path, tc.requested, tc.keyframe, tc.duration); err != nil || reaches != tc.reaches {
				t.Fatalf("VideoReaches(%v) = %v, %v, want %v", tc.requested, reaches, err, tc.reaches)
			}
		})
	}
}

// writeSeekProbeStub writes a fake FFmpeg that prints its input, which carries
// the framecrc output for that version. The input's next numbered version, if
// there is one, then takes its place.
func writeSeekProbeStub(t *testing.T, path string) {
	t.Helper()
	script := `#!/bin/sh
while [ "$#" -gt 1 ] && [ "$1" != -i ]; do shift; done
cat "$2"
for next in "$2".*; do
	[ -e "$next" ] && mv "$next" "$2"
	break
done
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// writeSeekSource writes a source whose first packet is at the given second.
// Every version has the same size and modification time.
func writeSeekSource(t *testing.T, path string, second int) {
	t.Helper()
	data := fmt.Sprintf("#tb 0: 1/1000\n0, %d000, %d000, 100, 53, 0\n", second, second)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1770000000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

// A network mount can report a wrong change time for a moment (#6788), which
// looks like a replacement. The seek probes again, so it succeeds on a file
// that settles, reports the origin of the file it ends on, and still refuses
// one that keeps changing.
func TestResolveCopySeekAnchorProbesAgainWhenTheInputChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes int
		wantErr bool
	}{
		{name: "settles", changes: 2},
		{name: "keeps changing", changes: 3, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "episode.mkv")
			ffmpeg := filepath.Join(dir, "ffmpeg")
			writeSeekProbeStub(t, ffmpeg)
			for version := range tc.changes + 1 {
				path := input
				if version > 0 {
					path = fmt.Sprintf("%s.%d", input, version)
				}
				writeSeekSource(t, path, version+1)
			}
			origin, _, err := ResolveCopySeekAnchor(t.Context(), ffmpeg, input, 5.37, 2)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error %v, want an error: %v", err, tc.wantErr)
			}
			if err == nil && origin != float64(tc.changes+1) {
				t.Fatalf("origin %v, want %d from the last version", origin, tc.changes+1)
			}
		})
	}
}

package playback

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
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
	}{
		{name: "mkv inside the tail", path: mkvPath, requested: 24, duration: 30, want: 18},
		{name: "mkv inside the last video segment", path: mkvPath, requested: 19, duration: 30, want: 19},
		// Outside the window the file is not read: the path does not exist.
		{name: "start before the probe window", path: filepath.Join(dir, "missing.mkv"), requested: 10, duration: 120, want: 10},
		// A tail longer than the probe window (61 s past 19 s of video).
		{name: "mpegts inside a long tail", path: tsPath, requested: 75, duration: 80, want: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTranscodeStart(context.Background(), ffmpegPath, tc.path, tc.requested, tc.duration, 2)
			if err != nil {
				t.Fatalf("ResolveTranscodeStart: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ResolveTranscodeStart(%v) = %v, want %v", tc.requested, got, tc.want)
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

func stubWarmKeyframeCaches(t *testing.T, idx keyframes.Index, hasIndex bool, start float64, hasStart bool) {
	t.Helper()
	prevIdx := lookupCachedKeyframeIndex
	prevStart := lookupCachedCopyStart
	lookupCachedKeyframeIndex = func(path, revision string) (keyframes.Index, bool) {
		if !hasIndex || path != idx.File.Path || revision != idx.File.Revision {
			return keyframes.Index{}, false
		}
		return idx, true
	}
	lookupCachedCopyStart = func(_ TranscodeOpts, file keyframes.Version) (float64, bool) {
		if !hasStart || file != idx.File {
			return 0, false
		}
		return start, true
	}
	t.Cleanup(func() {
		lookupCachedKeyframeIndex = prevIdx
		lookupCachedCopyStart = prevStart
	})
}

func TestResolveCopySeekAnchorUsesWarmCacheOnlyAndTightFallbackArgs(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(input, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	ver := copyTestVersion(t, input)
	if ver.Revision == "" {
		t.Skip("filesystem exposes no revision")
	}
	idx := keyframes.Index{
		Keyframes: []float64{7, 18, 36, 48, 60},
		VideoEnd:  67,
		File:      ver,
	}

	// Never trigger cold loadKeyframeIndex or probeInputStart from ResolveCopySeekAnchor.
	prevLoad := loadKeyframeIndex
	prevProbe := probeInputStart
	loadKeyframeIndex = func(context.Context, string) (keyframes.Index, error) {
		t.Fatal("ResolveCopySeekAnchor must not trigger cold keyframes.Load")
		return keyframes.Index{}, nil
	}
	probeInputStart = func(context.Context, TranscodeOpts) (float64, error) {
		t.Fatal("ResolveCopySeekAnchor must not trigger cold probeInputStart")
		return 0, nil
	}
	t.Cleanup(func() {
		loadKeyframeIndex = prevLoad
		probeInputStart = prevProbe
	})

	badFFmpeg := filepath.Join(dir, "ffmpeg-fail")
	if err := os.WriteFile(badFFmpeg, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Warm index + warm start time resolves an interior seek without FFmpeg.
	stubWarmKeyframeCaches(t, idx, true, 7, true)
	anchor, seg, err := ResolveCopySeekAnchor(t.Context(), badFFmpeg, input, 47, 2)
	if err != nil {
		t.Fatalf("warm interior seek fell back to failing ffmpeg: %v", err)
	}
	if anchor != 41 || seg != 20 {
		t.Fatalf("warm interior seek = (%v, %d), want (41, 20)", anchor, seg)
	}

	// An exact keyframe boundary seek falls back to FFmpeg so Matroska's
	// preceding-keyframe behavior (#839) is preserved.
	if _, _, err := ResolveCopySeekAnchor(t.Context(), badFFmpeg, input, 29, 2); err == nil {
		t.Fatal("exact boundary seek did not fall back to FFmpeg")
	}

	// When either cache is cold, fall back directly to FFmpeg (zero cold load/ffprobe).
	stubWarmKeyframeCaches(t, idx, true, 7, false)
	if _, _, err := ResolveCopySeekAnchor(t.Context(), badFFmpeg, input, 45, 2); err == nil {
		t.Fatal("cold start-time cache did not fall back to FFmpeg")
	}
	stubWarmKeyframeCaches(t, idx, false, 7, true)
	if _, _, err := ResolveCopySeekAnchor(t.Context(), badFFmpeg, input, 43, 2); err == nil {
		t.Fatal("cold keyframe cache did not fall back to FFmpeg")
	}

	// Verify tight probe args for local non-TS containers vs wide budget for TS.
	mkvArgs := strings.Join(buildCopySeekAnchorArgs("/media/movie.mkv", 30), " ")
	if !strings.Contains(mkvArgs, "-analyzeduration 500000 -probesize 500000 -fpsprobesize 0") {
		t.Fatalf("mkv seek args = %q, want tight probe budget with -fpsprobesize 0", mkvArgs)
	}
	tsArgs := strings.Join(buildCopySeekAnchorArgs("/media/capture.ts", 30), " ")
	if !strings.Contains(tsArgs, "-analyzeduration 3000000 -probesize 5000000") || strings.Contains(tsArgs, "-fpsprobesize 0") {
		t.Fatalf("ts seek args = %q, want wide probe budget without -fpsprobesize 0", tsArgs)
	}
}

func TestResolveTranscodeStartUsesWarmKeyframeIndexAndCache(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "tail.mkv")
	if err := os.WriteFile(input, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	ver := copyTestVersion(t, input)
	if ver.Revision == "" {
		t.Skip("filesystem exposes no revision")
	}
	stubWarmKeyframeCaches(t, keyframes.Index{
		Keyframes: []float64{0, 6, 12, 18.5},
		VideoEnd:  20,
		File:      ver,
	}, true, 0, true)

	badFFmpeg := filepath.Join(dir, "ffmpeg-fail")
	if err := os.WriteFile(badFFmpeg, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveTranscodeStart(t.Context(), badFFmpeg, input, 24, 30, 2)
	if err != nil {
		t.Fatalf("ResolveTranscodeStart: %v", err)
	}
	if got != 18 {
		t.Fatalf("ResolveTranscodeStart = %v, want 18", got)
	}

	// Clear the warm keyframe stub to prove the second call hits the in-memory
	// lastVideoKeyframeCache without re-reading the index or calling ffprobe.
	stubWarmKeyframeCaches(t, keyframes.Index{}, false, 0, false)
	got, err = ResolveTranscodeStart(t.Context(), badFFmpeg, input, 26, 30, 2)
	if err != nil {
		t.Fatalf("cached ResolveTranscodeStart: %v", err)
	}
	if got != 18 {
		t.Fatalf("cached ResolveTranscodeStart = %v, want 18", got)
	}
}

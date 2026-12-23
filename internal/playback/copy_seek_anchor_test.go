package playback

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResolveCopySeekAnchorCoalescesMatchingConcurrentProbes(t *testing.T) {
	dir := t.TempDir()
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	countPath := filepath.Join(dir, "probe-count")
	probe := "#!/bin/sh\n" +
		"printf x >> \"" + countPath + "\"\n" +
		"sleep 0.1\n" +
		"printf '%s\\n' '#tb 0: 1/1000'\n" +
		"printf '%s\\n' '0,      15833,      16000,       41,   178989, 0xd16e41c4'\n"
	if err := os.WriteFile(ffmpegPath, []byte(probe), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			anchor, segment, err := ResolveCopySeekAnchor(context.Background(), ffmpegPath, "/media/movie.mkv", 18, 2)
			if err == nil && (anchor != 16 || segment != 8) {
				err = fmt.Errorf("resolved anchor = %v, segment = %d", anchor, segment)
			}
			errs <- err
		}()
	}
	ready.Wait()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	count, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatalf("read probe count: %v", err)
	}
	if string(count) != "x" {
		t.Fatalf("ffmpeg probe executions = %d, want 1", len(count))
	}
}

func TestResolveCopySeekAnchorMatchesRealLongGOPHEVC(t *testing.T) {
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
	encoders, err := exec.Command(ffmpegPath, "-hide_banner", "-encoders").CombinedOutput()
	if err != nil || !strings.Contains(string(encoders), "libx265") {
		t.Skip("ffmpeg does not provide libx265")
	}

	sourcePath := filepath.Join(t.TempDir(), "long-gop-hevc.mkv")
	encodeCtx, cancelEncode := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelEncode()
	encode := exec.CommandContext(encodeCtx, ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24",
		"-t", "22",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "keyint=240:min-keyint=240:scenecut=0:log-level=error:pools=1:frame-threads=1",
		"-an", "-y", sourcePath,
	)
	if output, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("generate long-GOP HEVC fixture: %v\n%s", err, output)
	}

	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelProbe()
	anchor, segment, err := ResolveCopySeekAnchor(probeCtx, ffmpegPath, sourcePath, 18.261, 2)
	if err != nil {
		t.Fatalf("ResolveCopySeekAnchor: %v", err)
	}
	if math.Abs(anchor-10) > 0.001 || segment != 5 {
		t.Fatalf("resolved anchor = %v, segment = %d; want 10, 5", anchor, segment)
	}

	// An exact keyframe seek is the recovery boundary that regressed in #839:
	// Matroska emits the preceding keyframe while MP4 starts at the requested
	// keyframe. The resolver must model FFmpeg's real copy path for both.
	exactMKVAnchor, exactMKVSegment, err := ResolveCopySeekAnchor(probeCtx, ffmpegPath, sourcePath, 10, 2)
	if err != nil {
		t.Fatalf("ResolveCopySeekAnchor exact MKV keyframe: %v", err)
	}
	if math.Abs(exactMKVAnchor) > 0.001 || exactMKVSegment != 0 {
		t.Fatalf("exact MKV anchor = %v, segment = %d; want 0, 0", exactMKVAnchor, exactMKVSegment)
	}

	mp4Path := filepath.Join(t.TempDir(), "long-gop-hevc.mp4")
	remux := exec.Command(ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-i", sourcePath,
		"-map", "0:V:0", "-c:v", "copy", "-an", "-y", mp4Path,
	)
	if output, err := remux.CombinedOutput(); err != nil {
		t.Fatalf("remux long-GOP HEVC fixture to MP4: %v\n%s", err, output)
	}
	exactMP4Anchor, exactMP4Segment, err := ResolveCopySeekAnchor(probeCtx, ffmpegPath, mp4Path, 10, 2)
	if err != nil {
		t.Fatalf("ResolveCopySeekAnchor exact MP4 keyframe: %v", err)
	}
	if math.Abs(exactMP4Anchor-10) > 0.001 || exactMP4Segment != 5 {
		t.Fatalf("exact MP4 anchor = %v, segment = %d; want 10, 5", exactMP4Anchor, exactMP4Segment)
	}

	outputDir := filepath.Join(t.TempDir(), "hls")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatalf("create HLS output: %v", err)
	}
	opts := TranscodeOpts{
		InputPath:              sourcePath,
		OutputDir:              outputDir,
		SessionID:              "copy-anchor-integration",
		SourceVideoCodec:       "hevc",
		VideoSampleEntry:       VideoSampleEntryHVC1,
		SeekSeconds:            18.261,
		StreamOriginSeconds:    anchor,
		CopySeekAnchorResolved: true,
		TargetCodecVideo:       "copy",
		TargetCodecAudio:       "copy",
		SegmentDuration:        2,
		StartSegmentNumber:     segment,
		FFmpegPath:             ffmpegPath,
	}
	packageCtx, cancelPackage := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelPackage()
	packageHLS := exec.CommandContext(packageCtx, ffmpegPath, buildFFmpegArgs(opts)...)
	if output, err := packageHLS.CombinedOutput(); err != nil {
		t.Fatalf("package copy HLS: %v\n%s", err, output)
	}

	manifestPath := filepath.Join(outputDir, "stream.m3u8")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read copy HLS manifest: %v", err)
	}
	if !strings.Contains(string(manifest), "#EXT-X-MEDIA-SEQUENCE:5") {
		t.Fatalf("copy HLS media sequence does not use resolved anchor:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), `#EXT-X-MAP:URI="init.mp4"`) {
		t.Fatalf("copy HLS manifest missing init map:\n%s", manifest)
	}
	initInfo, err := os.Stat(filepath.Join(outputDir, "init.mp4"))
	if err != nil || initInfo.Size() == 0 {
		t.Fatalf("copy HLS init segment: info=%v err=%v", initInfo, err)
	}
	segments, err := filepath.Glob(filepath.Join(outputDir, "seg_*.m4s"))
	if err != nil || len(segments) == 0 {
		t.Fatalf("copy HLS media segments = %v err=%v", segments, err)
	}
	firstFrame, err := exec.Command(ffprobePathFromFFmpeg(ffmpegPath),
		"-v", "error",
		"-select_streams", "v:0",
		"-read_intervals", "%+0.1",
		"-show_entries", "frame=best_effort_timestamp_time,key_frame",
		"-of", "csv=p=0",
		manifestPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("probe copy HLS first frame: %v\n%s", err, firstFrame)
	}
	if !strings.Contains(string(firstFrame), "10.000000") {
		t.Fatalf("copy HLS first frame = %q, want resolved 10-second keyframe", firstFrame)
	}
	tag, err := exec.Command(ffprobePathFromFFmpeg(ffmpegPath),
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_tag_string",
		"-of", "default=nw=1:nk=1",
		manifestPath,
	).CombinedOutput()
	tags := strings.Fields(string(tag))
	if err != nil || len(tags) == 0 {
		t.Fatalf("copy HLS sample entry = %q err=%v", tag, err)
	}
	for _, got := range tags {
		if got != VideoSampleEntryHVC1 {
			t.Fatalf("copy HLS sample entry = %q, want only %q", tag, VideoSampleEntryHVC1)
		}
	}
}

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
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=" + seconds,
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
	// AVI stores no presentation times, so with B-frames ffprobe reports a
	// keyframe's pts_time as N/A and only its dts_time.
	aviPath := filepath.Join(dir, "tail.avi")
	encode(aviPath, "20", "-bf", "2", "-g", "36")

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
		{name: "avi with B-frames inside the tail", path: aviPath, requested: 24, duration: 30, want: 18},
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

// A replacement can preserve both length and mtime but change the keyframe
// preceding a resume. Its first packet determines the reported stream origin.
func TestResolveCopySeekAnchorRefreshesReplacedInput(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "episode.mkv")
	ffmpeg := filepath.Join(dir, "ffmpeg")
	// The fixture files carry the framecrc output for that version.
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nwhile [ \"$#\" -gt 1 ] && [ \"$1\" != -i ]; do shift; done\nexec cat \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1770000000, 0)
	for _, want := range []int{4, 3} {
		next := input + ".new"
		data := fmt.Sprintf("#tb 0: 1/1000\n0, %d000, %d000, 100, 53, 0\n", want, want)
		if err := os.WriteFile(next, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, input); err != nil {
			t.Fatal(err)
		}
		origin, segment, err := ResolveCopySeekAnchor(t.Context(), ffmpeg, input, 5.37, 2)
		if err != nil || origin != float64(want) || segment != want/2 {
			t.Fatalf("origin %v, segment %d, error %v, want %d and %d", origin, segment, err, want, want/2)
		}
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
			// Each fixture file carries the framecrc output for that version.
			// The probe reads one, then the next version takes its place.
			script := `#!/bin/sh
while [ "$#" -gt 1 ] && [ "$1" != -i ]; do shift; done
cat "$2"
for next in "$2".*; do
	[ -e "$next" ] && mv "$next" "$2"
	break
done
`
			if err := os.WriteFile(ffmpeg, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1770000000, 0)
			for version := range tc.changes + 1 {
				path := input
				if version > 0 {
					path = fmt.Sprintf("%s.%d", input, version)
				}
				data := fmt.Sprintf("#tb 0: 1/1000\n0, %d000, %d000, 100, 53, 0\n", version+1, version+1)
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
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

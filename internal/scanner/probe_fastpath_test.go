package scanner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

func TestProbeContainerParity(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "clip.mkv")
	encodeProbeFixture(t, ffmpeg, base, "libx264", "aac", nil)

	t.Run("H264 AAC Matroska", func(t *testing.T) {
		assertContainerProbeParity(t, ffprobe, base, true)
	})
	t.Run("H264 AAC MP4 remux", func(t *testing.T) {
		path := filepath.Join(dir, "remux.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c", "copy", "-movflags", "+faststart", path)
		assertContainerProbeParity(t, ffprobe, path, true)
	})

	subtitle, chapter := filepath.Join(dir, "captions.srt"), filepath.Join(dir, "chapters.ffmeta")
	if err := os.WriteFile(subtitle, []byte("1\n00:00:00,500 --> 00:00:02,000\nTest caption\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chapter, []byte(";FFMETADATA1\ntitle=Probe fixture\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=2200\ntitle=Opening\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=2200\nEND=5000\ntitle=End\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".mkv", ".mp4"} {
		t.Run("subtitles and chapters "+ext, func(t *testing.T) {
			path := filepath.Join(dir, "chapters"+ext)
			subCodec := "srt"
			if ext == ".mp4" {
				subCodec = "mov_text"
			}
			runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-i", subtitle, "-f", "ffmetadata", "-i", chapter,
				"-map", "0", "-map", "1", "-map_metadata", "2", "-map_chapters", "2",
				"-c", "copy", "-c:s", subCodec, "-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=Captions",
				"-disposition:s:0", "default+forced+hearing_impaired", path)
			got := assertContainerProbeParity(t, ffprobe, path, true)
			if len(got.SubtitleTracks) != 1 || len(got.Chapters) != 2 {
				t.Fatalf("fixture produced %+v, want one subtitle and two chapters", got)
			}
		})
	}
	t.Run("alternate AC-3 syntax ending early", func(t *testing.T) {
		path := filepath.Join(dir, "short-ac3.mkv")
		// A headphone hint selects the alternate syntax (bitstream ID 6).
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-t", "3.5", "-i", base, "-map", "0:v", "-map", "1:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-c:a", "ac3", "-ac", "2", "-dheadphone_mode", "on", path)
		assertContainerProbeParity(t, ffprobe, path, true)
	})
	t.Run("Matroska chapters FFmpeg completes or drops", func(t *testing.T) {
		list := filepath.Join(dir, "open-chapters.ffmeta")
		if err := os.WriteFile(list, []byte(";FFMETADATA1\n"+
			"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=2200\ntitle=One\n"+
			"[CHAPTER]\nTIMEBASE=1/1000\nSTART=2200\nEND=4000\ntitle=Two\n"+
			"[CHAPTER]\nTIMEBASE=1/1000\nSTART=4000\nEND=5000\ntitle=Three\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "open-chapters.mkv")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-f", "ffmetadata", "-i", list, "-map", "0", "-map_chapters", "1",
			"-c", "copy", "-write_crc32", "0", path)
		// FFmpeg always writes ChapterTimeEnd (0x92). Turn each into a
		// ChapterFlagHidden (0x98) of 0 with the same length.
		editProbeFixture(t, path, "\x92\x84\x83\x21\x56\x00", "\x98\x84\x00\x00\x00\x00")
		editProbeFixture(t, path, "\x92\x84\xee\x6b\x28\x00", "\x98\x84\x00\x00\x00\x00")
		editProbeFixture(t, path, "\x92\x85\x01\x2a\x05\xf2\x00", "\x98\x85\x00\x00\x00\x00\x00")
		if got := assertContainerProbeParity(t, ffprobe, path, true); len(got.Chapters) != 3 {
			t.Fatalf("chapters without an end time = %+v, want three", got.Chapters)
		}
		// Move the third chapter's start (0x91) onto the second's.
		editProbeFixture(t, path, "\x91\x84\xee\x6b\x28\x00", "\x91\x84\x83\x21\x56\x00")
		if got := assertContainerProbeParity(t, ffprobe, path, false); len(got.Chapters) != 2 {
			t.Fatalf("chapters sharing a start = %+v, want the first two", got.Chapters)
		}
	})
	t.Run("HEVC EAC3 Matroska and MP4", func(t *testing.T) {
		requireProbeEncoder(t, ffmpeg, "libx265")
		path := filepath.Join(dir, "eac3.mkv")
		encodeProbeFixture(t, ffmpeg, path, "libx265", "eac3", []string{"-x265-params", "pools=1:bframes=0:log-level=error", "-b:a", "192k"})
		assertContainerProbeParity(t, ffprobe, path, true)
		mp4 := filepath.Join(dir, "eac3.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-c", "copy", "-tag:v", "hvc1", "-movflags", "+faststart", mp4)
		assertContainerProbeParity(t, ffprobe, mp4, true)

		// A dependent substream in dec3 needs FFprobe even when the
		// first syncframe looks like an ordinary independent stream.
		data, err := os.ReadFile(mp4)
		if err != nil {
			t.Fatal(err)
		}
		at := bytes.Index(data, []byte("dec3"))
		if at < 0 || at+9 > len(data) {
			t.Fatal("missing EAC3 configuration")
		}
		data[at+8] |= 2 // num_dep_sub = 1
		if err := os.WriteFile(mp4, data, 0o600); err != nil {
			t.Fatal(err)
		}
		assertContainerProbeParity(t, ffprobe, mp4, false)
		assertProbeProcesses(t, ffprobe, mp4, 1)
		if got := tryContainerProbe(t.Context(), ffprobe, mp4, true); got != nil {
			t.Fatal("the container probe returned metadata for an MP4 declaring a dependent EAC3 substream")
		}
		assertContainerTail(t, mp4, true)
	})
	for _, tc := range []struct {
		name, delay string
		args        []string
	}{
		{"five seconds", "6", nil},
		{"five seconds at the header's frame rate", "3.2", []string{"-bsf:v", "setts=pts=PTS/2:dts=DTS/2", "-filter:a:0", "atrim=end=5"}},
		{"five seconds of block durations", "1.5", []string{"-bsf:v", "setts=duration=6"}},
		// Noise on a second track fills 5 MB before the audio starts, then stops to keep the tail small.
		{"5 MB", "3.9", []string{"-map", "1:a", "-c:a:1", "flac", "-sample_fmt:a:1", "s32", "-force_key_frames", "5",
			"-filter:a:1", `aresample=288000,aeval=(random(0)*2-1)*lt(t\,4)|(random(0)+random(0)-1)*lt(t\,4):c=stereo`}},
	} {
		t.Run("Matroska audio that starts after "+tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "late-ac3.mkv")
			// FFprobe stops before the first audio packet, in one long first
			// cluster, and leaves out the layout and bitrate.
			args := []string{"-itsoffset", tc.delay, "-stream_loop", "1", "-i", base, "-stream_loop", "1", "-i", base, "-map", "1:v", "-map", "0:a"}
			args = append(append(args, tc.args...), "-c:v", "libx264", "-preset", "ultrafast", "-g", "999", "-sc_threshold", "0",
				"-c:a:0", "ac3", "-cluster_time_limit", "30000", "-cluster_size_limit", "100M", "-t", "10", path)
			runProbeFixtureFFmpeg(t, ffmpeg, args...)
			if got := assertContainerProbeParity(t, ffprobe, path, false); got.AudioTracks[0].Layout != "" {
				t.Fatalf("audio = %+v, want no layout", got.AudioTracks[0])
			}
		})
	}
	for _, tc := range []struct {
		name, delay string
		args        []string
	}{
		// Three fast seconds count for more at the average rate.
		{"five seconds at the average frame rate", "2", []string{"-filter:v", "select=lt(t\\,3)+not(mod(n\\,12))", "-fps_mode", "vfr"}},
		// Noise fills them in less than half a second.
		{"5 MB", "0.4", []string{"-filter:v", "scale=1280:720,noise=alls=100:allf=t:enable=lt(t\\,0.4)", "-qp", "6"}},
	} {
		t.Run("MP4 audio that starts after "+tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "late-aac.mp4")
			args := []string{"-itsoffset", tc.delay, "-stream_loop", "1", "-i", base, "-stream_loop", "1", "-i", base, "-map", "1:v", "-map", "0:a"}
			runProbeFixtureFFmpeg(t, ffmpeg, append(append(args, tc.args...),
				"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-t", "10", "-movflags", "+faststart", path)...)
			if got := assertContainerProbeParity(t, ffprobe, path, false); got.AudioTracks[0].Profile != "" {
				t.Fatalf("audio = %+v, want no profile", got.AudioTracks[0])
			}
		})
	}
	// FFprobe describes AC-3 from the last packet it reads before it knows how
	// the video is reordered, not from the first.
	type ac3Format struct{ channels, bitrate string }
	changingAC3 := func(t *testing.T, size int, from, to ac3Format) string {
		var audio []byte
		for _, format := range []ac3Format{from, to} {
			path := filepath.Join(dir, "part.ac3")
			runProbeFixtureFFmpeg(t, ffmpeg, "-stream_loop", "1", "-i", base, "-c:a", "ac3", "-ac", format.channels, "-b:a", format.bitrate, path)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if audio == nil {
				data = data[:size]
			}
			audio = append(audio, data...)
		}
		path := filepath.Join(dir, "changing.ac3")
		if err := os.WriteFile(path, audio, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name, bFrames string
		frames        int // at the first bitrate
		container     bool
		args          []string
	}{
		{"beside video with B-frames", "2", 1, false, nil},
		// Small keyframes keep both videos in the first cluster.
		{"beside two videos with B-frames", "2", 1, false, []string{"-map", "0:v", "-crf", "45"}},
		{"beside video without reordering", "0", 8, false, nil},
		// Those packets are in the first two clusters.
		{"after FFprobe stops reading", "0", 100, true, nil},
		{"while FFprobe reads on at 5 frames per second", "2", 100, false, []string{"-r", "5"}},
		{"while FFprobe reads on for a font", "0", 100, false, []string{"-attach", chapter, "-metadata:s:t", "mimetype=font/ttf"}},
	} {
		t.Run("AC-3 bitrate that changes "+tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "changing.mkv")
			audio := changingAC3(t, tc.frames*768, ac3Format{"2", "192k"}, ac3Format{"2", "384k"})
			args := append([]string{"-stream_loop", "1", "-i", base, "-i", audio, "-map", "0:v", "-map", "1:a"}, tc.args...)
			runProbeFixtureFFmpeg(t, ffmpeg, append(args, "-c:v", "libx264", "-preset", "ultrafast", "-bf", tc.bFrames,
				"-g", "24", "-c:a", "copy", "-t", "10", path)...)
			assertContainerProbeParity(t, ffprobe, path, tc.container)
		})
	}
	t.Run("AC-3 layout that changes before a late MP4 picture", func(t *testing.T) {
		path := filepath.Join(dir, "changing.mp4")
		audio := changingAC3(t, 50*1536, ac3Format{"2", "384k"}, ac3Format{"6", "384k"})
		runProbeFixtureFFmpeg(t, ffmpeg, "-itsoffset", "2", "-i", base, "-i", audio, "-map", "0:v", "-map", "1:a", "-c", "copy", "-t", "7", path)
		assertContainerProbeParity(t, ffprobe, path, false)
	})
}

func probeCapability(t *testing.T, ffprobe, field string) bool {
	t.Helper()
	capability, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error",
		"-show_entries", "program_version="+field, "-of", "default=nw=1:nk=1").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(capability)) == "1"
}

func TestLargeMatroskaKeepsOpeningMetadataAndChecksTail(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	want := 2
	if probeCapability(t, ffprobe, "silo_tail_packet") {
		want = 1
	}
	path := filepath.Join(t.TempDir(), "large.mkv")
	// PCM takes the indexed tail over the native read budget without a large encode.
	encodeProbeFixture(t, ffmpeg, path, "libx264", "pcm_s32le", []string{
		"-t", "8", "-ac", "2", "-ar", "192000",
	})
	assertContainerTail(t, path, false)
	assertContainerProbeParity(t, ffprobe, path, false)
	assertProbeProcesses(t, ffprobe, path, want)

	// Playback repair must be able to keep stream metadata even when
	// the tail read runs out of time.
	before := completedProbeProcesses(t)
	if _, err := probeFileStreamsOnly(t.Context(), ffprobe, path); err != nil {
		t.Fatal(err)
	}
	if calls := completedProbeProcesses(t) - before; calls != 2 {
		t.Fatalf("playback repair made %d calls, want separate metadata and tail reads", calls)
	}
}

func TestMatroskaSlowStorageKeepsSeek(t *testing.T) {
	ffmpeg, _ := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "clip.mkv")
	encodeProbeFixture(t, ffmpeg, path, "libx264", "ac3", []string{"-g", "48"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), containerProbeTimeout)
		defer cancel()
		slow := &slowProbeReader{ReaderAt: bytes.NewReader(data), delay: 150 * time.Millisecond, next: 150 * time.Millisecond}
		got := mediaprobe.ProbeContainer(ctx, slow, int64(len(data)), mediaprobe.MatroskaFormat, 4, nil)
		if took := time.Since(start); got.PacketSeek == 0 || took >= containerProbeTimeout {
			t.Fatalf("%+v after %v, want a seek for FFprobe before the scanner's limit", got, took)
		}
	})
}

// Between 6 and 12 MiB, Go reads the tail only when FFprobe then has nothing
// left to do, and gives it up early enough on slow storage.
func TestMatroskaTailAboveSharedLimit(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	requireProbeEncoder(t, ffmpeg, "libx265")
	dir := t.TempDir()
	noise := []string{"-t", "8", "-af", "aresample=288000,aeval=random(0)*2-1|random(0)+random(0)-1:c=stereo", "-sample_fmt", "s32"}
	path := filepath.Join(dir, "sdr.mkv")
	encodeProbeFixture(t, ffmpeg, path, "libx264", "flac", noise)
	assertContainerProbeParity(t, ffprobe, path, true)

	hdr := filepath.Join(dir, "hdr.mkv")
	encodeProbeFixture(t, ffmpeg, hdr, "libx265", "flac", append([]string{
		"-x265-params", "pools=1:bframes=3:log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc", "-pix_fmt", "yuv420p10le",
		"-color_trc", "smpte2084", "-color_primaries", "bt2020", "-colorspace", "bt2020nc",
	}, noise...))

	late := filepath.Join(dir, "late.mkv")
	runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-itsoffset", "3", "-i", path, "-map", "0", "-map", "1:a",
		"-c", "copy", "-c:a:1", "ac3", "-t", "8", late)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clear(data[len(data)-3<<20 : len(data)-2<<20]) // whole blocks near the end
	damaged := filepath.Join(dir, "damaged.mkv")
	if err := os.WriteFile(damaged, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{hdr, late, damaged} {
		// FFprobe has to read these, so it checks the tail in the same start.
		got, _, err := readProbeContainer(t.Context(), path, containerProbeFormat(path))
		if err != nil || got.Whole || got.PacketSeek == 0 {
			t.Fatalf("%s: %+v, %v, want a seek for FFprobe", filepath.Base(path), got, err)
		}
	}

	// One frame of noise makes the first keyframe large.
	keyframe := filepath.Join(dir, "keyframe.mkv")
	runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-map", "0", "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "copy",
		"-vf", "scale=1280:720,noise=alls=100:enable='eq(n,0)'", keyframe)
	assertContainerProbeParity(t, ffprobe, keyframe, true)

	for _, tc := range []struct {
		name, path  string
		first, next time.Duration // how long the first read and each later one take
	}{
		{"slow to open", path, 700 * time.Millisecond, 20 * time.Millisecond},
		{"slow throughout", keyframe, 80 * time.Millisecond, 80 * time.Millisecond},
	} {
		data, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), containerProbeTimeout)
			defer cancel()
			slow := &slowProbeReader{ReaderAt: bytes.NewReader(data), delay: tc.first, next: tc.next}
			got := mediaprobe.ProbeContainer(ctx, slow, int64(len(data)), mediaprobe.MatroskaFormat, truncatedTailSeconds, nil)
			if took := time.Since(start); got.PacketSeek == 0 || took > 1100*time.Millisecond {
				t.Fatalf("storage %s: %+v after %v, want a seek for FFprobe before the two second limit", tc.name, got, took)
			}
		})
	}
}

// slowProbeReader takes delay for its first read and next for each later one.
type slowProbeReader struct {
	io.ReaderAt
	delay, next time.Duration
}

func (r *slowProbeReader) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(r.delay) //nolint:forbidigo // Models slow storage on synctest's clock.
	r.delay = r.next
	return r.ReaderAt.ReadAt(p, off)
}

func TestProbeContainerPQKeepsFrameProbe(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	requireProbeEncoder(t, ffmpeg, "libx265")
	path := filepath.Join(t.TempDir(), "pq.mp4")
	encodeProbeFixture(t, ffmpeg, path, "libx265", "aac", []string{
		"-t", "8", "-x265-params", "pools=1:bframes=3:log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc", "-pix_fmt", "yuv420p10le",
		"-color_trc", "smpte2084", "-color_primaries", "bt2020", "-colorspace", "bt2020nc",
	})
	if streamOnly := tryContainerProbe(t.Context(), ffprobe, path, false); streamOnly == nil ||
		!streamOnly.VideoTracks[0].HDR10PlusUnchecked {
		t.Fatal("fixture must have PQ stream metadata and require a frame probe")
	}
	got := assertContainerProbeParity(t, ffprobe, path, false)
	if got.VideoTracks[0].HDR10PlusUnchecked {
		t.Fatal("PQ scan skipped FFprobe's first-frame check")
	}
	assertProbeProcesses(t, ffprobe, path, 1) // Only the first frame needs FFprobe.
}

func assertProbeProcesses(t *testing.T, ffprobe, path string, want int) {
	t.Helper()
	before := completedProbeProcesses(t)
	if _, err := ProbeFile(t.Context(), ffprobe, path); err != nil {
		t.Fatal(err)
	}
	if got := completedProbeProcesses(t) - before; got != want {
		t.Fatalf("ProbeFile completed %d subprocesses, want %d", got, want)
	}
}

func completedProbeProcesses(t *testing.T) int {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, f := range families {
		if f.GetName() != "silo_subprocess_exits_total" {
			continue
		}
		for _, sample := range f.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "workload" && label.GetValue() == "probe" {
					count += int(sample.GetCounter().GetValue())
				}
			}
		}
	}
	return count
}

func TestProbeContainerTruncatedParity(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	dir := t.TempDir()
	for _, ext := range []string{".mkv", ".mp4"} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(dir, "truncated"+ext)
			options := []string{"-t", "16"}
			if ext == ".mp4" {
				options = append(options, "-movflags", "+faststart")
			}
			encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", options)
			assertContainerTail(t, path, true)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, info.Size()/4); err != nil {
				t.Fatal(err)
			}
			assertContainerTail(t, path, false)
			if got := tryContainerProbe(t.Context(), ffprobe, path, true); got != nil {
				t.Fatal("the container probe returned metadata for a truncated file")
			}
			_, err = ProbeFile(t.Context(), ffprobe, path)
			if !errors.Is(err, errTruncatedMedia) || !IsProbeRejection(t.Context(), path, err) {
				t.Fatalf("ProbeFile error = %v, want a truncation rejection", err)
			}
		})
	}
}

func assertContainerTail(t *testing.T, path string, want bool) {
	t.Helper()
	result, _, err := readProbeContainer(t.Context(), path, containerProbeFormat(path))
	if err != nil || result.Whole != want {
		t.Fatalf("readProbeContainer(%s) confirmed the tail = %v, err = %v, want %v", filepath.Ext(path), result.Whole, err, want)
	}
}

func tryContainerProbe(ctx context.Context, ffprobePath, path string, readFrameSideData bool) *ProbeData {
	probe, tail, err := tryContainerProbeWithTail(ctx, ffprobePath, path, defaultProbeLimits, readFrameSideData)
	if err != nil || !tail.whole {
		return nil
	}
	return probe
}

func assertContainerProbeParity(t *testing.T, ffprobe, path string, requireContainer bool) *ProbeData {
	t.Helper()
	limits := defaultProbeLimits
	// A caller with extra input options uses FFprobe, including the tail
	// packet check. This option affects console output only.
	limits.inputOptions = []string{"-hide_banner"}
	want, err := probeFileWithin(t.Context(), ffprobe, path, limits)
	if err != nil {
		t.Fatalf("FFprobe reference: %v", err)
	}
	if requireContainer {
		if direct := tryContainerProbe(t.Context(), ffprobe, path, true); direct == nil {
			t.Fatal("healthy fixture missed the container path")
		}
	}
	got, err := ProbeFile(t.Context(), ffprobe, path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("scanner probe differs from FFprobe\nwant: %+v\n got: %+v", want, got)
	}
	if requireContainer {
		assertProbeProcesses(t, ffprobe, path, 0)
	}
	return got
}

func containerProbeTools(t *testing.T) (string, string) {
	t.Helper()
	ffmpeg, ffmpegErr := exec.LookPath("ffmpeg")
	ffprobe, ffprobeErr := exec.LookPath("ffprobe")
	if ffmpegErr != nil || ffprobeErr != nil {
		t.Skip("FFmpeg and FFprobe are required")
	}
	requireProbeEncoder(t, ffmpeg, "libx264")
	if _, ok := readFFprobeRevision(t.Context(), ffprobe); !ok {
		t.Skip("FFprobe binary version is outside the supported container probe versions")
	}
	return ffmpeg, ffprobe
}

func requireProbeEncoder(t *testing.T, ffmpeg, name string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatalf("list FFmpeg encoders: %v", err)
	}
	if !strings.Contains(string(out), " "+name+" ") {
		t.Skip("FFmpeg encoder unavailable: " + name)
	}
}

func encodeProbeFixture(t *testing.T, ffmpeg, path, video, audio string, extra []string) {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24000/1001",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "5", "-c:v", video, "-preset", "ultrafast", "-threads:v", "2", "-g", "24",
		"-c:a", audio, "-metadata", "comment=Parity fixture"}
	args = append(args, extra...)
	runProbeFixtureFFmpeg(t, ffmpeg, append(args, path)...)
}

func editProbeFixture(t *testing.T, path, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(data, []byte(old)); n != 1 || len(old) != len(replacement) {
		t.Fatalf("fixture holds % x %d times, want once", old, n)
	}
	if err := os.WriteFile(path, bytes.Replace(data, []byte(old), []byte(replacement), 1), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runProbeFixtureFFmpeg(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate media fixture: %v: %s", err, out)
	}
}

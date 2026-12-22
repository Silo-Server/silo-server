package scanner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestProbeContainerParity(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "clip.mkv")
	encodeProbeFixture(t, ffmpeg, base, "libx264", "aac", nil)

	t.Run("H264 AAC Matroska", func(t *testing.T) {
		assertContainerProbeParity(t, ffprobe, base, true)
	})
	t.Run("Matroska attachment needs FFprobe", func(t *testing.T) {
		attachment := filepath.Join(dir, "attachment.txt")
		if err := os.WriteFile(attachment, []byte("Probe fixture attachment"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "attachment.mkv")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c", "copy", "-attach", attachment,
			"-metadata:s:t:0", "mimetype=text/plain", path)
		assertContainerTail(t, path, true)
		assertProbeProcesses(t, ffprobe, path, 1)
	})
	t.Run("H264 AAC MP4 remux", func(t *testing.T) {
		path := filepath.Join(dir, "remux.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c", "copy", "-movflags", "+faststart", path)
		assertContainerProbeParity(t, ffprobe, path, true)
	})
	t.Run("MP4 with unspecified pixel aspect ratio", func(t *testing.T) {
		path := filepath.Join(dir, "unknown-sar.mp4")
		encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", []string{"-vf", "setsar=0"})
		assertContainerProbeParity(t, ffprobe, path, true)
	})
	t.Run("H264 AAC MP4 with composition offsets", func(t *testing.T) {
		path := filepath.Join(dir, "bframes.mp4")
		encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", []string{"-bf", "2", "-movflags", "+faststart"})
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
	t.Run("Matroska styled text and font bitrate", func(t *testing.T) {
		requireProbeEncoder(t, ffmpeg, "ass")
		requireProbeEncoder(t, ffmpeg, "webvtt")
		font := filepath.Join(dir, "sample.ttf")
		if err := os.WriteFile(font, bytes.Repeat([]byte("font"), 32<<10), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "styled.mkv")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-i", subtitle,
			"-map", "0", "-map", "1", "-map", "1", "-c", "copy", "-c:s:0", "ass", "-c:s:1", "webvtt",
			"-metadata:s:s:0", "language=fra", "-disposition:s:0", "default+forced",
			"-attach", font, "-metadata:s:t", "mimetype=font/ttf", path)
		got := assertContainerProbeParity(t, ffprobe, path, true)
		if len(got.SubtitleTracks) != 2 || got.SubtitleTracks[0].Codec != "ass" || got.SubtitleTracks[1].Codec != "webvtt" {
			t.Fatalf("embedded subtitles = %+v", got.SubtitleTracks)
		}
		// A stale duration on every track can shorten the title. FFprobe
		// supplies timing for the attachment that is absent in the index.
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte("00:00:05."), []byte("00:00:02."))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		assertContainerProbeParity(t, ffprobe, path, false)
		assertProbeProcesses(t, ffprobe, path, 1)
	})
	t.Run("HEVC AC3", func(t *testing.T) {
		requireProbeEncoder(t, ffmpeg, "libx265")
		path := filepath.Join(dir, "hevc.mkv")
		encodeProbeFixture(t, ffmpeg, path, "libx265", "ac3", []string{"-x265-params", "pools=1:bframes=0:level-idc=6.2:high-tier=0:log-level=error", "-b:a", "192k"})
		assertContainerProbeParity(t, ffprobe, path, true)
		mp4 := filepath.Join(dir, "hevc.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-c", "copy", "-tag:v", "hvc1", "-movflags", "+faststart", mp4)
		assertContainerProbeParity(t, ffprobe, mp4, true)

		// Replace the file after FFprobe reads the streams. The replacement
		// has the same dimensions and stream index but a different SPS.
		replacement := filepath.Join(dir, "replacement.mkv")
		encodeProbeFixture(t, ffmpeg, replacement, "libx265", "ac3", []string{"-x265-params", "pools=1:bframes=0:ref=6:level-idc=6.2:high-tier=0:log-level=error", "-b:a", "192k"})
		wrapper := filepath.Join(dir, "replace-after-header")
		t.Setenv("REAL_FFPROBE", ffprobe)
		t.Setenv("REPLACEMENT", replacement)
		t.Setenv("ORIGINAL", path)
		writeFakeTool(t, wrapper, `#!/bin/sh
set -e
"$REAL_FFPROBE" "$@"
case " $* " in *" -show_streams "*) mv "$REPLACEMENT" "$ORIGINAL" ;; esac
`)
		got, err := probeFileStreamsOnly(t.Context(), wrapper, path)
		if err == nil || got != nil || IsProbeRejection(t.Context(), path, err) {
			t.Fatalf("changed HEVC file: got %+v, %v, want a retryable probe error", got, err)
		}

		// A parameter set read that storage failed leaves the buffer unread for
		// a later repair. One FFprobe rejects over the content settles at 0.
		for failure, wantRead := range map[string]bool{
			"echo Input/output error >&2; exit 1": false,
			"exit 127":                            false,
			"echo Invalid data found >&2; exit 1": true,
		} {
			writeFakeTool(t, wrapper, `#!/bin/sh
case " $* " in *" -show_data "*) `+failure+` ;; esac
exec "$REAL_FFPROBE" "$@"
`)
			got, err := probeFileStreamsOnly(t.Context(), wrapper, path)
			if err != nil || len(got.VideoTracks) != 1 {
				t.Fatalf("%s: got %+v, %v, want the main probe's tracks", failure, got, err)
			}
			if pictures := got.VideoTracks[0].MaxDecPicBuffering; (pictures != nil) != wantRead || wantRead && *pictures != 0 {
				t.Errorf("%s: buffer = %v, want read = %v", failure, pictures, wantRead)
			}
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
}

func TestLargeMP4UsesFFprobeOnlyForTheTail(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "padded.mp4")
	encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", []string{"-movflags", "+faststart"})
	enlargeMP4Media(t, path)
	assertContainerTail(t, path, false)
	assertContainerProbeParity(t, ffprobe, path, false)
	assertProbeProcesses(t, ffprobe, path, 1)
}

func TestLargeMP4KeepsOpeningMetadataAndChecksTail(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "eac3.mp4")
	// Large EAC3 tracks need FFprobe even when the MP4 index gives a usable seek.
	// Subtracting five seconds from 5.28 leaves 0.28000000000000025
	// in a float. A packet at 0.280000 must still settle the check.
	requireProbeEncoder(t, ffmpeg, "eac3")
	runProbeFixtureFFmpeg(t, ffmpeg,
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=5.28",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=5.28",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-g", "250",
		"-c:a", "eac3", "-movflags", "+faststart", path)
	enlargeMP4Media(t, path)
	assertContainerTail(t, path, false)
	assertContainerProbeParity(t, ffprobe, path, false)
	want := 2
	if probeCapability(t, ffprobe, "silo_tail_packet") {
		want = 1
	}
	assertProbeProcesses(t, ffprobe, path, want)
}

func TestMP4WithVideoStartingInsideTheTail(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "late.mp4")
	// FFprobe seeks video first. At 0.28s it lands on the first
	// picture at 1.28s, exactly at the usual exclusive upper bound.
	runProbeFixtureFFmpeg(t, ffmpeg,
		"-itsoffset", "1.28", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=4",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=5.28",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-fps_mode", "passthrough",
		"-c:a", "aac", "-movflags", "+faststart", path)
	enlargeMP4Media(t, path)
	assertContainerProbeParity(t, ffprobe, path, false)
}

func TestMP4WithLateVideoKeepsPlaybackMetadata(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	for _, tc := range []struct{ audio, sar, aspect string }{
		{"aac", "1", "16:9"},
		{"eac3", "1", "16:9"},
		{"aac", "4/3", "64:27"},
	} {
		t.Run(tc.audio+" "+tc.aspect, func(t *testing.T) {
			requireProbeEncoder(t, ffmpeg, tc.audio)
			path := filepath.Join(t.TempDir(), "delayed.mp4")
			// Audio spans the whole file. FFprobe can stop analyzing it
			// before the first picture and leave the bit depth unknown.
			runProbeFixtureFFmpeg(t, ffmpeg,
				"-itsoffset", "7", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3",
				"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=10",
				"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-fps_mode", "passthrough",
				"-vf", "setsar="+tc.sar, "-c:a", tc.audio, "-movflags", "+faststart", path)
			for _, limits := range []probeLimits{defaultProbeLimits, markedProbeLimits(defaultProbeLimits)} {
				got, err := probeMediaFile(t.Context(), ffprobe, path, limits, false, false)
				if err != nil {
					t.Fatal(err)
				}
				if len(got.VideoTracks) != 1 || got.VideoTracks[0].BitDepth != 8 || got.VideoTracks[0].PixelFormat != "yuv420p" ||
					got.VideoTracks[0].AspectRatio != tc.aspect {
					t.Errorf("marked=%t: repaired video lacks playback metadata: %+v", limits.unsettledTailFails, got.VideoTracks)
				}
			}
			if tc.audio == "aac" && tc.sar == "1" {
				checkPaddedMP4SampleEntry(t, ffprobe, path)
			}
		})
	}
}

func checkPaddedMP4SampleEntry(t *testing.T, ffprobe, path string) {
	t.Helper()
	// A sample entry can include padding outside the decoded
	// picture. Recovery must not reject this unchanged movie.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stsd := bytes.Index(data, []byte("stsd"))
	if stsd < 0 || stsd+48 > len(data) || string(data[stsd+16:stsd+20]) != "avc1" {
		t.Fatal("missing AVC sample entry")
	}
	binary.BigEndian.PutUint16(data[stsd+46:], 184)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, limits := range []probeLimits{defaultProbeLimits, markedProbeLimits(defaultProbeLimits)} {
		plain := limits
		plain.inputOptions = []string{"-hide_banner"}
		want, err := probeMediaFile(t.Context(), ffprobe, path, plain, false, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := probeMediaFile(t.Context(), ffprobe, path, limits, false, false)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("marked=%t: expected opening metadata for the padded sample entry, got %+v, %v", limits.unsettledTailFails, got, err)
		}
	}
}

func TestMP4LateVideoSelectsTheRightTrack(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "angles.mp4")
	// The second angle starts first. It cannot establish that the
	// primary track decodes, even when both angles have valid headers.
	runProbeFixtureFFmpeg(t, ffmpeg,
		"-itsoffset", "7", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3",
		"-f", "lavfi", "-i", "color=size=160x90:rate=24:duration=10",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=10",
		"-map", "2:a", "-map", "0:v", "-map", "1:v", "-c:v", "libx264", "-threads:v", "1",
		"-preset", "ultrafast", "-fps_mode", "passthrough", "-c:a", "aac", "-movflags", "+faststart", path)
	check := func(wantDepth int) {
		t.Helper()
		for _, limits := range []probeLimits{defaultProbeLimits, markedProbeLimits(defaultProbeLimits)} {
			got, err := probeFileWithin(t.Context(), ffprobe, path, limits)
			if err != nil {
				t.Fatal(err)
			}
			v := got.VideoTracks
			if len(v) != 2 || v[0].Width != 320 || v[0].BitDepth != wantDepth || v[1].Width != 160 || v[1].BitDepth != 8 {
				t.Errorf("marked=%t: want depths [%d, 8] in track order, got %+v", limits.unsettledTailFails, wantDepth, v)
			}
		}
	}
	check(8)

	// Invalidate the first NAL length without changing any sample sizes.
	pos := firstMP4VideoOffset(t, ffprobe, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clear(data[pos : pos+4])
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func firstMP4VideoOffset(t *testing.T, ffprobe, path string) int64 {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pos", "-of", "csv=p=0", "-read_intervals", "%+#1", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	pos, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return pos
}

func TestMP4PartialFirstPictureCannotClearDamage(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "fragment.mp4")
	// Audio ends too early to reach the threshold. If the first
	// picture is also the last, FFprobe can flag the partial packet
	// without reporting a missing sample after it.
	requireProbeEncoder(t, ffmpeg, "eac3")
	runProbeFixtureFFmpeg(t, ffmpeg,
		"-itsoffset", "10", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=0.04",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=3.5",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-fps_mode", "passthrough",
		"-c:a", "eac3", "-movflags", "+faststart", path)
	if _, err := probeMarkedFileStreamsOnly(t.Context(), ffprobe, path); err != nil {
		t.Fatalf("complete file: %v", err)
	}
	pos := firstMP4VideoOffset(t, ffprobe, path)
	if err := os.Truncate(path, pos+4); err != nil {
		t.Fatal(err)
	}
	if _, err := probeFileStreamsOnly(t.Context(), ffprobe, path); !errors.Is(err, errTruncatedMedia) {
		t.Errorf("unmarked partial picture returned %v, want a truncation rejection", err)
	}
	if _, err := probeMarkedFileStreamsOnly(t.Context(), ffprobe, path); !errors.Is(err, errTruncatedMedia) {
		t.Fatalf("partial first picture returned %v, want a truncation rejection", err)
	}
}

func TestMP4BoundsTailRead(t *testing.T) {
	ffmpeg, _ := containerProbeTools(t)
	requireProbeEncoder(t, ffmpeg, "eac3")
	for _, duration := range []string{"4", "180"} {
		// The only sync sample is at zero. A seek reads both audio tracks
		// from the beginning even if the video ends early.
		path := filepath.Join(t.TempDir(), "movie.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "color=size=64x64:rate=1:duration="+duration,
			"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=180", "-map", "0:v", "-map", "1:a", "-map", "1:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "1", "-g", "1000",
			"-c:a:0", "eac3", "-c:a:1", "aac", "-b:a", "48k", "-movflags", "+faststart", path)
		enlargeMP4Media(t, path)
		result, _, err := readProbeContainer(t.Context(), path, containerProbeFormat(path))
		if err != nil || result.PacketSeek != 0 {
			t.Errorf("%ss of video: seek = %v, err = %v, want an independent tail read", duration, result.PacketSeek, err)
		}
	}
}

func enlargeMP4Media(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for at := 0; at+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[at:]))
		if size < 8 || size > len(data)-at {
			break
		}
		if string(data[at+4:at+8]) == "mdat" && at+size == len(data) {
			const padding = 17 << 20
			binary.BigEndian.PutUint32(data[at:], uint32(size)+padding)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, int64(len(data)+padding)); err != nil {
				t.Fatal(err)
			}
			return
		}
		at += size
	}
	t.Fatal("generated MP4 did not end with mdat")
}

func TestFFprobeVersionWithoutPatchNumber(t *testing.T) {
	if refs, ok := parseFFprobeDecoderRefs("8.1"); !ok || refs != 0 {
		t.Fatalf("8.1 returned refs=%d, supported=%v", refs, ok)
	}
	if refs, ok := parseFFprobeDecoderRefs("n6.1"); !ok || refs != 1 {
		t.Fatalf("n6.1 returned refs=%d, supported=%v", refs, ok)
	}
	if _, ok := parseFFprobeDecoderRefs("8.10"); ok {
		t.Fatal("8.10 mistaken for 8.1")
	}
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

func TestProbeMatroskaTailAfterLastCue(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	for _, tc := range []struct {
		name, duration string
	}{
		{"five seconds with one keyframe", "5"},
		{"final GOP longer than the tail window", "18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "clip.mkv")
			// At 24000/1001 fps the second keyframe is at about 10.4s.
			// For both durations the last cue precedes duration minus 5s.
			encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", []string{
				"-t", tc.duration, "-g", "250", "-sc_threshold", "0",
			})
			assertContainerProbeParity(t, ffprobe, path, true)
		})
	}
}

func TestProbeMatroskaStaleTagCRC(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	dir := t.TempDir()
	subtitle := filepath.Join(dir, "captions.srt")
	if err := os.WriteFile(subtitle, []byte("1\n00:00:00,500 --> 00:00:02,000\nTest caption\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "clip.mkv")
	const original, edited = "Probe comment A", "Probe comment B"
	runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24000/1001",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=5.1:sample_rate=48000", "-i", subtitle,
		"-t", "30", "-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "2", "-g", "24",
		"-c:a", "aac", "-c:s", "srt", "-write_crc32", "1", "-metadata", "comment="+original, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(data, []byte(original)) != 1 {
		t.Fatal("fixture must contain exactly one copy of its comment")
	}
	// Replace the tag value at the same offset without updating its CRC.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte(edited), int64(bytes.Index(data, []byte(original))))
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	got := assertContainerProbeParity(t, ffprobe, path, true)
	if got.FormatTags["comment"] != edited || len(got.AudioTracks) != 1 || got.AudioTracks[0].Channels != 6 || len(got.SubtitleTracks) != 1 {
		t.Fatalf("fixture returned tags %v, audio %v, subtitles %v", got.FormatTags, got.AudioTracks, got.SubtitleTracks)
	}
}

func TestProbeContainerOpusAndFLAC(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	for _, audio := range []string{"libopus", "flac"} {
		t.Run(audio, func(t *testing.T) {
			requireProbeEncoder(t, ffmpeg, audio)
			for _, ext := range []string{".mkv", ".mp4"} {
				t.Run(ext, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "clip"+ext)
					encodeProbeFixture(t, ffmpeg, path, "libx264", audio, []string{"-strict", "experimental"})
					assertContainerProbeParity(t, ffprobe, path, true)
				})
			}
		})
	}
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

	t.Run("Matroska with a large indexed tail", func(t *testing.T) {
		mkv := filepath.Join(t.TempDir(), "large.mkv")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-c:v", "copy", "-c:a", "pcm_s32le", "-ar", "192000", "-ac", "2", mkv)
		assertContainerTail(t, mkv, false)
		got := assertContainerProbeParity(t, ffprobe, mkv, false)
		if got.VideoTracks[0].FrameColorRange != "tv" || got.VideoTracks[0].HDR10PlusUnchecked {
			t.Fatalf("missing first frame facts: %+v", got.VideoTracks[0])
		}
		if probeCapability(t, ffprobe, "silo_tail_packet") && probeCapability(t, ffprobe, "silo_pq_frame") {
			assertProbeProcesses(t, ffprobe, mkv, 1)
		}
	})

	t.Run("MP4 with a large indexed tail", func(t *testing.T) {
		requireProbeEncoder(t, ffmpeg, "eac3")
		mp4 := filepath.Join(t.TempDir(), "large.mp4")
		// A large EAC3 track needs FFprobe for both the opening and the end.
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-c:v", "copy", "-c:a", "eac3", "-movflags", "+faststart", mp4)
		enlargeMP4Media(t, mp4)
		got := assertContainerProbeParity(t, ffprobe, mp4, false)
		if got.VideoTracks[0].FrameColorRange != "tv" || got.VideoTracks[0].HDR10PlusUnchecked {
			t.Fatalf("missing first frame facts: %+v", got.VideoTracks[0])
		}
		if probeCapability(t, ffprobe, "silo_tail_packet") && probeCapability(t, ffprobe, "silo_pq_frame") {
			assertProbeProcesses(t, ffprobe, mp4, 1)
		}
	})

	// Code point 22 has two names. The native path must return FFprobe's
	// spelling so a scan does not change the stream signature.
	ebu := filepath.Join(t.TempDir(), "ebu.mp4")
	runProbeFixtureFFmpeg(t, ffmpeg, "-i", path, "-c", "copy", "-bsf:v", "hevc_metadata=colour_primaries=22", //nolint:misspell // FFmpeg spells this bitstream filter option with a u.
		"-color_primaries", "22", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", ebu)
	assertContainerProbeParity(t, ffprobe, ebu, false)
}

func TestProbeContainerHEVCColorOnlyInMP4Tags(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	requireProbeEncoder(t, ffmpeg, "libx265")
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24",
		"-t", "2", "-c:v", "libx265", "-preset", "ultrafast", "-g", "24", "-pix_fmt", "yuv420p10le",
		"-x265-params", "pools=1:frame-threads=1:bframes=0:log-level=error", source)
	// FFprobe versions disagree when only the container declares colors.
	for _, tag := range []struct{ transfer, primaries, matrix string }{
		{"smpte2084", "bt2020", "bt2020nc"},
		{"arib-std-b67", "bt2020", "bt2020nc"},
		{"bt709", "bt709", "bt709"},
	} {
		t.Run(tag.transfer, func(t *testing.T) {
			tagged := filepath.Join(dir, tag.transfer+".mp4")
			runProbeFixtureFFmpeg(t, ffmpeg, "-i", source, "-c", "copy", "-color_trc", tag.transfer,
				"-color_primaries", tag.primaries, "-colorspace", tag.matrix, "-color_range", "tv", "-movflags", "+write_colr", tagged)
			assertContainerProbeParity(t, ffprobe, tagged, false)
			if tryContainerProbe(t.Context(), ffprobe, tagged, true) != nil {
				t.Fatal("used MP4 color tags without matching HEVC color information")
			}
		})
	}
}

func TestProbeContainerKeepsWrapper(t *testing.T) {
	ffmpeg, _ := containerProbeTools(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "real.mkv")
	encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", nil)
	ffprobe := filepath.Join(dir, "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
printf '%s
' '{"format":{"duration":"63","format_name":"mp3"},"streams":[{"codec_type":"audio","codec_name":"mp3"}]}'
`)
	got, err := ProbeFile(t.Context(), ffprobe, path)
	if err != nil || got.Duration != 63 || got.CodecAudio != "mp3" {
		t.Fatalf("ProbeFile = %+v, %v, want the wrapper's facts", got, err)
	}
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

func TestContainerProbeParityMP4CreationTime(t *testing.T) {
	ffmpeg, ffprobe := containerProbeTools(t)
	path := filepath.Join(t.TempDir(), "creation_time.mp4")
	encodeProbeFixture(t, ffmpeg, path, "libx264", "aac", []string{
		"-metadata", "creation_time=2010-04-05T06:07:08.000000Z",
		"-movflags", "+faststart",
	})
	got := assertContainerProbeParity(t, ffprobe, path, true)
	if got.FormatTags["creation_time"] != "2010-04-05T06:07:08.000000Z" {
		t.Fatalf("creation_time tag = %v, want 2010-04-05T06:07:08.000000Z", got.FormatTags)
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

func TestPreverifiedTailRequiresSameFileRevision(t *testing.T) {
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, "#!/bin/sh\nprintf '%s' '{\"packets\":[]}'\n")
	raw := &ffprobeOutput{
		Format:  ffprobeFormat{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", Duration: "20"},
		Streams: []ffprobeStream{{CodecType: "audio"}},
		Packets: []tailPacket{{StreamIndex: 0, PTS: "15.5"}},
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []string{"unchanged", "replacement", "size", "mtime", "earlier seek"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "clip.mp4")
			write(t, path, "original")
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			tail := preverifiedTail{info: info, format: raw.Format.FormatName, from: 14, end: 19, whole: true}
			switch change {
			case "replacement":
				replacement := path + ".new"
				write(t, replacement, "replaced")
				if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, path); err != nil {
					t.Fatal(err)
				}
			case "size":
				write(t, path, "short")
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "mtime":
				if err := os.Chtimes(path, info.ModTime(), info.ModTime().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			case "earlier seek":
				tail.from = 16
			}
			err = checkMediaReachesEnd(t.Context(), ffprobe, path, raw, defaultProbeLimits, tail)
			var want error
			if change != "unchanged" {
				want = errTruncatedMedia
			}
			if !errors.Is(err, want) {
				t.Fatalf("tail check after %s = %v, want %v", change, err, want)
			}
			tail.whole, tail.seek = false, 15
			if change == "earlier seek" {
				tail.seek = 16
			}
			err = checkMediaReachesEnd(t.Context(), ffprobe, path, raw, defaultProbeLimits, tail)
			if !errors.Is(err, want) {
				t.Fatalf("packet check after %s = %v, want %v", change, err, want)
			}
		})
	}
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

func runProbeFixtureFFmpeg(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate media fixture: %v: %s", err, out)
	}
}

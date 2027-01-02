package scanner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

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
	t.Run("H264 AAC MP4 remux", func(t *testing.T) {
		path := filepath.Join(dir, "remux.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c", "copy", "-movflags", "+faststart", path)
		assertContainerProbeParity(t, ffprobe, path, true)
	})
	t.Run("MP4 with an object descriptor", func(t *testing.T) {
		path := filepath.Join(dir, "iods.mp4")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c", "copy", path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// The movie box is the last one, so its children can grow at the end.
		const iods = "\x00\x00\x00\x18iods\x00\x00\x00\x00\x10\x80\x80\x80\x07\x00\x4f\xff\xff\xff\x15\xff"
		moov := bytes.LastIndex(data, []byte("moov")) - 4
		if moov < 0 || moov+int(binary.BigEndian.Uint32(data[moov:])) != len(data) {
			t.Fatal("fixture doesn't end with its movie box")
		}
		binary.BigEndian.PutUint32(data[moov:], uint32(len(data)-moov+len(iods)))
		if err := os.WriteFile(path, append(data, iods...), 0o600); err != nil {
			t.Fatal(err)
		}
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
	for _, layout := range []string{"FC+LFE", "FL+FR+LFE+BC"} {
		t.Run("AC-3 layout without a name "+layout, func(t *testing.T) {
			path := filepath.Join(dir, "layout.mkv")
			runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-c:v", "copy", "-af", "aformat=channel_layouts="+layout, "-c:a", "ac3", path)
			assertContainerProbeParity(t, ffprobe, path, true)
		})
	}
	t.Run("AC-3 that opens in stereo before 5.1", func(t *testing.T) {
		stereo, surround := filepath.Join(dir, "stereo.ac3"), filepath.Join(dir, "surround.ac3")
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-vn", "-ac", "2", "-c:a", "ac3", "-b:a", "192k", "-frames:a", "1", stereo)
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-vn", "-ac", "6", "-c:a", "ac3", "-b:a", "448k", surround)
		opening, err := os.ReadFile(stereo)
		if err != nil {
			t.Fatal(err)
		}
		rest, err := os.ReadFile(surround)
		if err != nil {
			t.Fatal(err)
		}
		mixed, path := filepath.Join(dir, "mixed.ac3"), filepath.Join(dir, "mixed.mkv")
		if err := os.WriteFile(mixed, append(opening, rest...), 0o600); err != nil {
			t.Fatal(err)
		}
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-i", mixed, "-map", "0:v", "-map", "1", "-c", "copy", "-t", "4.9", "-write_crc32", "0", path)
		// Let the track header say stereo, as a recorder that saw only the opening does.
		editProbeFixture(t, path, "\x9f\x81\x06\xb5\x88", "\x9f\x81\x02\xb5\x88")
		if got := assertContainerProbeParity(t, ffprobe, path, false); got.AudioChannels != 6 {
			t.Fatalf("stored %d channels, want 6", got.AudioChannels)
		}
	})
	t.Run("alternate AC-3 syntax ending early", func(t *testing.T) {
		path := filepath.Join(dir, "short-ac3.mkv")
		// A headphone hint selects the alternate syntax (bitstream ID 6).
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-t", "3.5", "-i", base, "-map", "0:v", "-map", "1:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-c:a", "ac3", "-ac", "2", "-dheadphone_mode", "on", path)
		assertContainerProbeParity(t, ffprobe, path, true)
	})
	t.Run("HE-AAC Matroska", func(t *testing.T) {
		// FFmpeg doesn't encode HE-AAC: 118 ADTS frames of silence make five seconds.
		frame := "\xff\xf1\x58\x80\x20\x1f\xfc\x21\x11\x45\x00\x14\x50\x01\x46\xdd\xf2\x41\x5d\x08\x00\x00\x00\x00\x70\x60\x00\xc0\x0d\xfa\x62\x14" +
			strings.Repeat("\xb4", 223) + "\xbc"
		adts, path := filepath.Join(dir, "he.aac"), filepath.Join(dir, "he.mkv")
		if err := os.WriteFile(adts, []byte(strings.Repeat(frame, 118)), 0o600); err != nil {
			t.Fatal(err)
		}
		runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-i", adts, "-map", "0:v", "-map", "1:a", "-c", "copy", path)
		if got := assertContainerProbeParity(t, ffprobe, path, true); got.AudioTracks[0].Profile != "HE-AAC" {
			t.Fatalf("stored audio %+v, want HE-AAC", got.AudioTracks[0])
		}
		// FFprobe gives up on sound five seconds in, and on sound behind 5 MB of
		// picture. Rare keyframes make the clusters long, so the first has both.
		for name, tc := range map[string]struct{ picture, start string }{
			"late":               {"testsrc2=size=320x180:rate=24", "5.6"},
			"behind 5 MB in 3 s": {"nullsrc=size=640x360:rate=24,geq='if(lt(T,3),random(1)*255,16)':128:128", "3.4"},
		} {
			path := filepath.Join(dir, "unread.mkv")
			runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", tc.picture, "-itsoffset", tc.start, "-stream_loop", "2", "-i", adts,
				"-t", "14", "-c:v", "libx264", "-preset", "ultrafast", "-g", "168", "-sc_threshold", "0", "-crf", "18", "-c:a", "copy",
				"-cluster_time_limit", "7000", "-cluster_size_limit", "60000000", path)
			if got := assertContainerProbeParity(t, ffprobe, path, false); got.AudioTracks[0].Profile != "" {
				t.Errorf("%s: FFprobe found the profile %q, so the fixture shows nothing", name, got.AudioTracks[0].Profile)
			}
		}
		// A file with HE-AAC or Atmos goes to FFprobe if it has AC-3 too, where
		// FFprobe reads on into another layout. Its track header gives the first
		// one.
		atmos, stereo, surround := filepath.Join(dir, "atmos.eac3"), filepath.Join(dir, "stereo.ac3"), filepath.Join(dir, "surround.ac3")
		writeAtmosFixture(t, ffmpeg, atmos)
		for file, sound := range map[string][2]string{stereo: {"2", "0.256"}, surround: {"6", "2.56"}} {
			runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "sine=sample_rate=48000", "-ac", sound[0], "-c:a", "ac3", "-b:a", "448k", "-t", sound[1], file)
		}
		for _, sound := range []string{adts, atmos} {
			alone, path := filepath.Join(dir, "alone.mkv"), filepath.Join(dir, "two-layouts.mkv")
			runProbeFixtureFFmpeg(t, ffmpeg, "-i", base, "-i", sound, "-map", "0:v", "-map", "1:a", "-c", "copy", alone)
			if got := assertContainerProbeParity(t, ffprobe, alone, true); got.AudioTracks[0].Profile == "" {
				t.Errorf("%s has no profile, so the next check shows nothing", filepath.Base(sound))
			}
			runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-probesize", "4096", "-i", "concat:"+stereo+"|"+surround+strings.Repeat("|"+stereo, 70),
				"-itsoffset", "0.1", "-stream_loop", "3", "-i", sound, "-map", "0", "-map", "1", "-map", "2:a", "-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-g", "120", "-c:a", "copy", path)
			if got := assertContainerProbeParity(t, ffprobe, path, false); got.AudioTracks[0].Channels != 6 {
				t.Errorf("FFprobe found %d channels beside %s, so the fixture shows nothing", got.AudioTracks[0].Channels, filepath.Base(sound))
			}
		}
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

// writeAtmosFixture writes five seconds of Dolby Atmos, which FFmpeg reads but
// doesn't encode. It is plain E-AC-3 with the two bytes added to each header
// that announce 16 objects.
func writeAtmosFixture(t *testing.T, ffmpeg, path string) {
	t.Helper()
	runProbeFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=channel_layout=5.1(side)", "-ar", "48000", "-t", "5", "-c:a", "eac3", "-b:a", "640k", path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const (
		size   = 2560 // Bytes of a frame at this bitrate, the last two its checksum
		body   = 8 * (size - 2)
		header = 53     // Bits before the flag for additional bytes
		added  = 6 + 16 // Bits for their number less one, and for two of them
	)
	for frame := range slices.Chunk(data, size) {
		all := new(big.Int).SetBytes(frame[:size-2])
		start := new(big.Int).Rsh(all, body-header)
		rest := new(big.Int).Sub(all, new(big.Int).Lsh(start, body-header))
		if rest.BitLen() == body-header || rest.TrailingZeroBits() < added {
			t.Fatal("FFmpeg's E-AC-3 has additional bytes already, or no padding to make room for them")
		}
		rest.Rsh(rest, added)
		start.Lsh(start, 1+added).Or(start, big.NewInt(1<<added|1<<16|0x0110))
		start.Lsh(start, body-header-1-added).Or(start, rest).FillBytes(frame[:size-2])
		var crc uint16
		for _, v := range frame[2 : size-2] {
			crc ^= uint16(v) << 8
			for range 8 {
				carry := crc >> 15
				crc = crc<<1 ^ carry*0x8005
			}
		}
		binary.BigEndian.PutUint16(frame[size-2:], crc)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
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

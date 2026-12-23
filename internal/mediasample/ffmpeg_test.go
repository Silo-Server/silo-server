package mediasample

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	if damaged := damageNonKeyframes(t, clip, func(pts float64) bool {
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

// TestRunSheetsRejectsAnH264MP4WithZeroedData samples an H.264 MP4 whose
// second half is zeroed, as an incomplete download leaves it. Its sample
// table still times every packet, so the only sign of the lost keyframes is
// that they do not decode. The read that replaces the empty list must not
// pass off the last intact keyframe as theirs. It takes a second or two to
// encode the clip and read it twice: only ffmpeg shows how its parser flags
// damaged packets.
func TestRunSheetsRejectsAnH264MP4WithZeroedData(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=100:size=128x72:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-x264-params", "keyint=10:min-keyint=10:scenecut=0:bframes=3", "-movflags", "+faststart", "-an", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	req := Request{Input: clip, Samples: &Samples{Seconds: secondsFrom(5, 10, 10)},
		Sheets: &SheetsOutput{TileWidth: 24, TileHeight: 16, Columns: 5, Rows: 2, Quality: 80}, Threads: 1}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req); err != nil {
		t.Fatalf("sampling the intact clip: %v", err)
	}

	data, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	// The index precedes the media data, so only pictures are lost.
	media := bytes.Index(data, []byte("mdat"))
	if media < 0 {
		t.Fatal("the clip has no mdat box")
	}
	clear(data[media+(len(data)-media)/2:])
	if err := os.WriteFile(clip, data, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req)
	if failure, ok := errors.AsType[*Error](err); !ok || failure.Reason != ReasonEmpty {
		t.Fatalf("frames %+v error %v, want the zeroed half rejected", result.SheetFrames, err)
	}
}

// TestRunSheetsReadsAnMP4ThatReturnsToItsFirstSampleDescription samples an
// H.264 MP4 whose track plays three sections under sample descriptions 1, 2
// and 1 again, each holding its parameter sets as libx264 writes them for
// MP4. Each list entry reopens the file, and the demuxer signals new
// parameter sets only for a description that differs from the first, so a
// list that hands the packets over as stored decodes the third section with
// the second's parameter sets. The first read keeps the concat demuxer's
// conversion, which puts each entry's own parameter sets in its packets, and
// every cell must show its own section.
func TestRunSheetsReadsAnMP4ThatReturnsToItsFirstSampleDescription(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	// FFmpeg 6.1 decodes the middle section with the first description's
	// parameter sets even with the conversion; 8.1 reads it.
	if major := ffmpegMajorVersion(t, ffmpeg); major < 8 {
		t.Skipf("ffmpeg %d reads the second sample description wrong", major)
	}
	dir := t.TempDir()
	// Dark, light and mid gray, the middle one larger, 20 s each.
	sections := []struct {
		color, size string
		luma        int
	}{{"0x303030", "128x72", 48}, {"0xd0d0d0", "192x108", 208}, {"0x808080", "128x72", 128}}
	var segments [3]string
	for i, section := range sections {
		segments[i] = filepath.Join(dir, fmt.Sprintf("section%d.mp4", i))
		if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "color=c="+section.color+":size="+section.size+":rate=30:duration=20",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
			"-x264-params", "keyint=30:min-keyint=30:scenecut=0:bframes=0", "-an", segments[i]).CombinedOutput(); err != nil {
			t.Skipf("cannot generate the sections: %v: %s", err, output)
		}
	}
	clip := filepath.Join(dir, "clip.mp4")
	joinSampleDescriptions(t, clip, segments)

	const cols, rows = 6, 2
	req := Request{Input: clip, Samples: &Samples{Seconds: secondsFrom(2.5, 5, cols*rows)},
		Sheets: &SheetsOutput{TileWidth: testTileW, TileHeight: testTileH, Columns: cols, Rows: rows, Quality: 90}, Threads: 1}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := (Runner{FFmpegPath: ffmpeg}).Run(ctx, req)
	if err != nil {
		t.Fatalf("sampling an MP4 with two sample descriptions: %v", err)
	}
	if result.SheetFrames.Decoded != cols*rows || result.SheetFrames.Filled != 0 {
		t.Fatalf("frames %+v, want all %d samples decoded", result.SheetFrames, cols*rows)
	}
	if len(result.Sheets) != 1 {
		t.Fatalf("got %d sheets, want 1", len(result.Sheets))
	}
	got := cellLuma(t, result.Sheets[0], cols, rows)
	var want []int
	for cell := range cols * rows {
		want = append(want, sections[cell/4].luma)
	}
	if !near(got, want) {
		t.Fatalf("cell luma %v, want %v (four cells per section)", got, want)
	}
}

// ffmpegMajorVersion returns the major version ffmpeg reports, or a large
// number for a development build, which names no release.
func ffmpegMajorVersion(t *testing.T, ffmpeg string) int {
	t.Helper()
	output, err := exec.Command(ffmpeg, "-hide_banner", "-version").Output()
	if err != nil {
		t.Fatalf("ffmpeg -version: %v", err)
	}
	_, version, _ := strings.Cut(string(output), "ffmpeg version ")
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err == nil {
		return n
	}
	return math.MaxInt
}

// joinSampleDescriptions writes to out an MP4 whose one video track plays the
// packets of the three H.264 MP4s in segments in turn, under sample
// description 1 for the first and the last and 2 for the middle one. The
// first and last must share their sample description, and the middle one
// must differ. Every segment runs at 30 fps without B-frames. ffmpeg's MP4
// muxer writes a single description, so the boxes are written here.
func joinSampleDescriptions(t *testing.T, out string, segments [3]string) {
	t.Helper()
	var samples []mp4Sample
	var entries [3][]byte
	for i, segment := range segments {
		var segmentSamples []mp4Sample
		entries[i], segmentSamples = readMP4Samples(t, segment, uint32(1+i%2))
		samples = append(samples, segmentSamples...)
	}
	// Only the parameter sets count: a bitrate box may differ.
	avcC := func(entry []byte) []byte {
		at := bytes.Index(entry, []byte("avcC")) - 4
		if at < 0 {
			t.Fatal("a segment's sample description has no avcC box")
		}
		return entry[at : at+int(binary.BigEndian.Uint32(entry[at:]))]
	}
	if !bytes.Equal(avcC(entries[0]), avcC(entries[2])) || bytes.Equal(avcC(entries[0]), avcC(entries[1])) {
		t.Fatal("the first and last segments must share their parameter sets, and the middle one must differ")
	}

	u32 := func(values ...uint32) []byte {
		var b []byte
		for _, v := range values {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return b
	}
	box := func(kind string, parts ...[]byte) []byte {
		payload := bytes.Join(parts, nil)
		return append(append(u32(uint32(8+len(payload))), kind...), payload...)
	}
	const timescale, delta = 30000, 1000
	n := uint32(len(samples))
	duration := n * delta
	ftyp := box("ftyp", []byte("isom"), u32(512), []byte("isomiso2avc1mp41"))
	var mdat, keys, chunks, sizes, offsets []byte
	keyCount, chunkCount, last := uint32(0), uint32(0), uint32(0)
	offset := uint32(len(ftyp) + 8)
	for i, s := range samples {
		mdat = append(mdat, s.data...)
		if s.key {
			keys, keyCount = append(keys, u32(uint32(i+1))...), keyCount+1
		}
		// A chunk per sample; a row each time the description changes.
		if s.description != last {
			chunks, chunkCount, last = append(chunks, u32(uint32(i+1), 1, s.description)...), chunkCount+1, s.description
		}
		sizes = append(sizes, u32(uint32(len(s.data)))...)
		offsets = append(offsets, u32(offset)...)
		offset += uint32(len(s.data))
	}
	stbl := box("stbl",
		box("stsd", u32(0, 2), entries[0], entries[1]),
		box("stts", u32(0, 1, n, delta)),
		box("stss", u32(0, keyCount), keys),
		box("stsc", u32(0, chunkCount), chunks),
		box("stsz", u32(0, 0, n), sizes),
		box("stco", u32(0, n), offsets))
	minf := box("minf",
		box("vmhd", u32(1, 0, 0)),
		box("dinf", box("dref", u32(0, 1), box("url ", u32(1)))),
		stbl)
	mdia := box("mdia",
		box("mdhd", u32(0, 0, 0, timescale, duration), []byte{0x55, 0xc4, 0, 0}),
		box("hdlr", u32(0, 0), []byte("vide"), make([]byte, 12), []byte("Video\x00")),
		minf)
	matrix := u32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)
	tkhd := box("tkhd", u32(3, 0, 0, 1, 0, duration, 0, 0, 0, 0), matrix, u32(128<<16, 72<<16))
	mvhd := box("mvhd", u32(0, 0, 0, timescale, duration, 0x10000), []byte{1, 0}, make([]byte, 10), matrix, make([]byte, 24), u32(2))
	file := bytes.Join([][]byte{ftyp, box("mdat", mdat), box("moov", mvhd, box("trak", tkhd, mdia))}, nil)
	if err := os.WriteFile(out, file, 0o600); err != nil {
		t.Fatal(err)
	}
}

// mp4Sample is one packet of a track joinSampleDescriptions writes.
type mp4Sample struct {
	data        []byte
	key         bool
	description uint32
}

// readMP4Samples returns the sample description of the MP4 at path's video
// track and its packets, each under description.
func readMP4Samples(t *testing.T, path string, description uint32) ([]byte, []mp4Sample) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stsd := findMP4Box(t, data, "moov", "trak", "mdia", "minf", "stbl", "stsd")
	// Version and flags, the entry count, then the first entry.
	entry := stsd[8 : 8+binary.BigEndian.Uint32(stsd[8:12])]
	output, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pos,size,flags", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("probe packets: %v", err)
	}
	var probe struct {
		Packets []struct {
			Pos, Size, Flags string
		}
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		t.Fatal(err)
	}
	var samples []mp4Sample
	for _, packet := range probe.Packets {
		pos, err1 := strconv.Atoi(packet.Pos)
		size, err2 := strconv.Atoi(packet.Size)
		if err := errors.Join(err1, err2); err != nil {
			t.Fatal(err)
		}
		samples = append(samples, mp4Sample{data[pos : pos+size], strings.Contains(packet.Flags, "K"), description})
	}
	return entry, samples
}

// findMP4Box returns the payload of the first box at path in data.
func findMP4Box(t *testing.T, data []byte, path ...string) []byte {
	t.Helper()
	for _, kind := range path {
		for {
			if len(data) < 8 {
				t.Fatalf("no %s box", kind)
			}
			size := binary.BigEndian.Uint32(data)
			if size < 8 || int(size) > len(data) {
				t.Fatalf("malformed box before %s", kind)
			}
			if string(data[4:8]) == kind {
				data = data[8:size]
				break
			}
			data = data[size:]
		}
	}
	return data
}

// TestRunKeyframesOnlyWindowToleratesDamagedNonKeyframes reads the keyframes
// of a window whose non-keyframe packets the H.264 decoder rejects. A
// keyframes-only read never counts the frames it skips, so ffmpeg 8.1 and
// later would put its decode error rate over the default limit and exit 69
// although every keyframe decodes (issue 5558).
func TestRunKeyframesOnlyWindowToleratesDamagedNonKeyframes(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if output, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=40:size=128x72:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=40",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-threads", "1",
		"-g", "120", "-keyint_min", "120", "-sc_threshold", "0",
		"-c:a", "aac", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot generate the clip: %v: %s", err, output)
	}
	if damageNonKeyframes(t, clip, func(float64) bool { return true }) == 0 {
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

// damageNonKeyframes overwrites the first NAL unit length of each video
// non-keyframe packet of the MP4 at clip whose presentation time pick
// accepts, and returns how many it damaged. An MP4 packet starts with that
// length; one far past the packet's size makes the packet malformed.
func damageNonKeyframes(t *testing.T, clip string, pick func(pts float64) bool) int {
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
		if len(fields) < 3 || strings.Contains(fields[2], "K") {
			continue
		}
		pts, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || !pick(pts) {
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

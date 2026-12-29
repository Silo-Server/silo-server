package mediasample

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The tile size the unit tests use: small, even, and not square.
const (
	testTileW = 24
	testTileH = 16
)

func sheetsRequest(seconds []float64, cols, rows int) Request {
	return Request{
		Input:   "/media/a.mkv",
		Samples: &Samples{Seconds: seconds},
		Sheets:  &SheetsOutput{TileWidth: testTileW, TileHeight: testTileH, Columns: cols, Rows: rows, Quality: 90},
	}
}

func secondsFrom(start, step float64, n int) []float64 {
	seconds := make([]float64, n)
	for i := range seconds {
		seconds[i] = start + step*float64(i)
	}
	return seconds
}

// fakeSheetFrame is one frame a fake Sheets run writes: its luma, the sample
// tag of its packet (nil for none), and its time.
type fakeSheetFrame struct {
	luma   byte
	sample *float64
	pts    string
}

func tagged(luma byte, sample float64) fakeSheetFrame {
	return fakeSheetFrame{luma: luma, sample: &sample, pts: "0"}
}

func timed(luma byte, pts string) fakeSheetFrame {
	return fakeSheetFrame{luma: luma, pts: pts}
}

func rawFrame(luma byte) []byte {
	frame := bytes.Repeat([]byte{luma}, testTileW*testTileH)
	return append(frame, bytes.Repeat([]byte{128}, testTileW*testTileH/2)...)
}

// fakeSheets stands in for ffmpeg: it answers the probe with a header naming
// format, then writes frames to stdout and their log lines to stderr, in the
// order the test chooses.
type fakeSheets struct {
	format      string
	frames      []fakeSheetFrame
	logFirst    bool
	extraStdout []byte
	editLog     func([]string) []string
	calls       [][]string
	packetEnd   float64
	// keyPackets are keyframe packet times the timing log reports before
	// its last packet, whether or not frames decoded them. NaN is a
	// keyframe packet without a time.
	keyPackets []float64
	// packets are the times of other video packets the timing log reports.
	packets []float64
	// listStart is the start time a list run's input header reports, and
	// lists the ffconcat lists the runs read.
	listStart float64
	lists     []string
}

func (f *fakeSheets) exec(_ context.Context, _ string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f.calls = append(f.calls, args)
	if slices.Contains(args, "copy") && !slices.Contains(args, "framecrc") {
		_, _ = fmt.Fprintf(stderr, "Input #0, %s, from '/media/a.mkv':\n  Duration: 00:02:00.00, start: 0.000000, bitrate: 900 kb/s\n", f.format)
		return nil
	}
	if slices.Contains(args, "concat") {
		if stdin != nil {
			list, _ := io.ReadAll(stdin)
			f.lists = append(f.lists, string(list))
		}
		_, _ = fmt.Fprintf(stderr, "Input #0, concat, from 'pipe:0':\n  Duration: N/A, start: %f, bitrate: N/A\n", f.listStart)
	}
	var log []string
	for i, frame := range f.frames {
		log = append(log, fmt.Sprintf("[metadata@sheets @ 0x55d0] frame:%-4d pts:%-7s pts_time:%s", i, frame.pts, frame.pts))
		sample := "-1"
		if frame.sample != nil {
			sample = formatSampleSeconds(*frame.sample)
		}
		log = append(log, "[metadata@sheets @ 0x55d0] sample="+sample)
	}
	if i := slices.Index(args, "framecrc"); i >= 0 {
		var timing string
		if f.packetEnd > 0 {
			end := int64(math.Round(f.packetEnd * 1000))
			timing = "#tb 0: 1/1000\n"
			for _, key := range f.keyPackets {
				if math.IsNaN(key) {
					timing += fmt.Sprintf("0, %d, %d, 1, 1, 0x00000000\n", int64(math.MinInt64), int64(math.MinInt64))
					continue
				}
				at := int64(math.Round(key * 1000))
				timing += fmt.Sprintf("0, %d, %d, 1, 1, 0x00000000\n0, %d, %d, 1, 1, 0x00000000, F=0x0\n", at, at, at+1, at+1)
			}
			for _, packet := range f.packets {
				timing += fmt.Sprintf("0, %d, %d, 1, 1, 0x00000000, F=0x0\n", int64(packet*1000), int64(packet*1000))
			}
			timing += fmt.Sprintf("0, %d, %d, 1, 1, 0x00000000\n", end-1, end-1)
		}
		if err := os.WriteFile(args[i+1], []byte(timing), 0o600); err != nil {
			return err
		}
	}
	if f.editLog != nil {
		log = f.editLog(log)
	}
	writeLog := func() {
		for _, line := range log {
			_, _ = io.WriteString(stderr, line+"\n")
		}
	}
	if f.logFirst {
		writeLog()
	}
	for _, frame := range f.frames {
		// Split each frame across writes, as a pipe may.
		raw := rawFrame(frame.luma)
		_, _ = stdout.Write(raw[:7])
		_, _ = stdout.Write(raw[7:])
	}
	_, _ = stdout.Write(f.extraStdout)
	if !f.logFirst {
		writeLog()
	}
	return nil
}

// cellLuma decodes a sheet and returns the luma at the center of each cell.
func cellLuma(t *testing.T, sheet Sheet, cols, rows int) []int {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(sheet.JPEG))
	if err != nil {
		t.Fatalf("sheet %d: %v", sheet.Index, err)
	}
	if got, want := img.Bounds().Size(), image.Pt(cols*testTileW, rows*testTileH); got != want {
		t.Fatalf("sheet %d is %v, want the full grid %v", sheet.Index, got, want)
	}
	ycc := img.(*image.YCbCr)
	var luma []int
	for cell := range cols * rows {
		x, y := (cell%cols)*testTileW+testTileW/2, (cell/cols)*testTileH+testTileH/2
		luma = append(luma, int(ycc.Y[ycc.YOffset(x, y)]))
	}
	return luma
}

func sheetLumas(t *testing.T, result Result, cols, rows int) [][]int {
	t.Helper()
	var all [][]int
	for i, sheet := range result.Sheets {
		if sheet.Index != i {
			t.Fatalf("sheet %d has index %d", i, sheet.Index)
		}
		all = append(all, cellLuma(t, sheet, cols, rows))
	}
	return all
}

// near reports whether each luma is within 3 of want (JPEG rounding).
func near(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if d := got[i] - want[i]; d < -3 || d > 3 {
			return false
		}
	}
	return true
}

func TestRunSheetsPlacesSampledFramesByTag(t *testing.T) {
	seconds := secondsFrom(5, 10, 6)
	for _, logFirst := range []bool{true, false} {
		fake := &fakeSheets{format: "matroska,webm", logFirst: logFirst, frames: []fakeSheetFrame{
			tagged(20, 5),
			tagged(40, 15),
			tagged(41, 15), // a second keyframe in the same span: the first wins
			{luma: 250, pts: "0"},
			tagged(60, 25),
			tagged(80, 35),
			tagged(100, 45),
			tagged(120, 55),
		}}
		result, err := Runner{Exec: fake.exec}.Run(t.Context(), sheetsRequest(seconds, 2, 2))
		if err != nil {
			t.Fatalf("logFirst=%t: %v", logFirst, err)
		}
		got := sheetLumas(t, result, 2, 2)
		if len(got) != 2 || !near(got[0], []int{20, 40, 60, 80}) || !near(got[1], []int{100, 120, 0, 0}) {
			t.Fatalf("logFirst=%t: cells %v", logFirst, got)
		}
		if result.Sheets[1].Thumbnails != 2 || result.SheetFrames != (SheetFrames{Decoded: 6}) {
			t.Fatalf("logFirst=%t: sheets %d/%d thumbnails, frames %+v", logFirst, result.Sheets[0].Thumbnails, result.Sheets[1].Thumbnails, result.SheetFrames)
		}
		if len(fake.calls) != 2 || !slices.Contains(fake.calls[1], "concat") {
			t.Fatalf("want a probe and a list run, got %q", fake.calls)
		}
	}
}

func TestRunSheetsRejectsPrematureWindowEOF(t *testing.T) {
	for _, readThrough := range []bool{false, true} {
		req := sheetsRequest([]float64{1, 3, 5, 7}, 2, 2)
		req.Samples.ReadThrough = readThrough
		fake := &fakeSheets{format: "mpegts", frames: []fakeSheetFrame{timed(10, "0")}, packetEnd: 2}
		_, err := (Runner{Exec: fake.exec}).Run(t.Context(), req)
		failure, ok := errors.AsType[*Error](err)
		if !ok || failure.Reason != ReasonEmpty {
			t.Errorf("readThrough=%t: error %v, want sparse output rejected", readThrough, err)
		}
	}
}

func TestRunSheetsRejectsBrokenOutput(t *testing.T) {
	seconds := secondsFrom(5, 10, 4)
	frames := func() []fakeSheetFrame {
		return []fakeSheetFrame{tagged(10, 5), tagged(20, 15), tagged(30, 25), tagged(40, 35)}
	}
	tests := map[string]struct {
		fake *fakeSheets
		want Reason
	}{
		"frame without log": {&fakeSheets{frames: frames(), extraStdout: rawFrame(1)}, ReasonOutput},
		"trailing bytes":    {&fakeSheets{frames: frames(), extraStdout: []byte{1, 2, 3}}, ReasonOutput},
		"log without frame": {&fakeSheets{frames: frames(), editLog: func(log []string) []string {
			return append(log, "[metadata@sheets @ 0x55d0] frame:4    pts:0       pts_time:0", "[metadata@sheets @ 0x55d0] sample=5")
		}}, ReasonOutput},
		"counter skips": {&fakeSheets{frames: frames(), editLog: func(log []string) []string {
			log[6] = strings.Replace(log[6], "frame:3", "frame:4", 1)
			return log
		}}, ReasonOutput},
		"counter restarts past zero": {&fakeSheets{frames: frames(), editLog: func(log []string) []string {
			log[6] = strings.Replace(log[6], "frame:3", "frame:1", 1)
			return log
		}}, ReasonOutput},
		"no sample line": {&fakeSheets{frames: frames(), editLog: func(log []string) []string {
			return slices.Delete(log, 3, 4)
		}}, ReasonOutput},
		"nothing decoded": {&fakeSheets{frames: []fakeSheetFrame{{luma: 9, pts: "0"}}}, ReasonEmpty},
		"too sparse":      {&fakeSheets{frames: frames()[:2]}, ReasonEmpty},
	}
	for name, tt := range tests {
		tt.fake.format = "matroska,webm"
		_, err := Runner{Exec: tt.fake.exec}.Run(t.Context(), sheetsRequest(seconds, 2, 2))
		var runErr *Error
		if !errors.As(err, &runErr) || runErr.Reason != tt.want {
			t.Errorf("%s: error %v, want reason %s", name, err, tt.want)
		}
	}
}

// TestRunSheetsRereadsAnEmptyH264List reads an H.264 file whose list decodes
// one sample in four again as a window. The window's previews count only if
// their own keyframes decoded, unless the list logged that it dropped some.
func TestRunSheetsRereadsAnEmptyH264List(t *testing.T) {
	const dropped = "[h264 @ 0x55d0] illegal short term buffer state detected\n"
	const invalid = "[in#0/concat @ 0x55d0] Error during demuxing: Invalid data found when processing input\n"
	keys, packets := []float64{0, 10, 20, 30}, secondsFrom(0, 1, 36)
	whole := []fakeSheetFrame{timed(10, "0"), timed(40, "10"), timed(70, "20"), timed(100, "30")}
	late := []fakeSheetFrame{timed(10, "0.1"), timed(40, "10.1"), timed(70, "20.1"), timed(100, "30.1")}
	for _, tc := range []struct {
		name          string
		listLog       string
		frames        []fakeSheetFrame
		keys, packets []float64
		want          []int // nil if the file is refused
	}{
		// The pause after 6 s hides no sample's keyframe.
		{"keyframes lost without a message", "", whole, keys, slices.Concat(packets[:7], packets[9:]), []int{10, 40, 70, 100}},
		// The demuxer skips a zeroed stretch and the keyframes in it.
		{"hole in the file", "", whole[:2], keys[:2], packets[:13], nil},
		{"damaged keyframes", invalid, []fakeSheetFrame{whole[0], whole[3]}, keys, packets, nil},
		// H.264 in AVI can time its frames after their packets.
		{"frames later than their packets", "", late, keys, packets, []int{10, 40, 70, 100}},
		// Ordinary pictures flagged as keyframes would fail the check.
		{"logged drop", dropped + invalid, whole, secondsFrom(0, 4, 9), packets, []int{10, 40, 70, 100}},
	} {
		list := &fakeSheets{format: "matroska,webm", frames: []fakeSheetFrame{tagged(10, 5)}}
		window := &fakeSheets{frames: tc.frames, keyPackets: tc.keys, packets: tc.packets, packetEnd: 36}
		result, err := (Runner{Exec: func(ctx context.Context, path string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			if slices.Contains(args, "framecrc") {
				return window.exec(ctx, path, args, stdin, stdout, stderr)
			}
			log := tc.listLog
			if slices.Contains(args, "copy") {
				log = "  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080\n"
			}
			err := list.exec(ctx, path, args, stdin, stdout, stderr)
			_, _ = io.WriteString(stderr, log)
			return err
		}}).Run(t.Context(), sheetsRequest(secondsFrom(5, 10, 4), 2, 2))
		if tc.want == nil {
			if failure, ok := errors.AsType[*Error](err); !ok || failure.Reason != ReasonEmpty {
				t.Errorf("%s: error %v, want the file refused", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if got := sheetLumas(t, result, 2, 2); !near(got[0], tc.want) {
			t.Errorf("%s: cells %v, want %v", tc.name, got, tc.want)
		}
	}
}

// mp4Box encodes an ISO BMFF box of kind around payload.
func mp4Box(kind string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	box := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(box, kind...), body...)
}

// mp4FullBox encodes a version 0 full box whose fields are 32-bit values.
func mp4FullBox(kind string, fields ...uint32) []byte {
	payload := make([]byte, 4)
	for _, field := range fields {
		payload = binary.BigEndian.AppendUint32(payload, field)
	}
	return mp4Box(kind, payload)
}

// mp4Track is a track of handler with samples in its sample table, stss
// as its sync sample table if not nil, and more boxes in that table.
func mp4Track(handler string, samples uint32, stss []byte, more ...[]byte) []byte {
	hdlr := mp4Box("hdlr", make([]byte, 8), []byte(handler), make([]byte, 13))
	stbl := [][]byte{mp4FullBox("stsz", 0, samples)}
	if stss != nil {
		stbl = append(stbl, stss)
	}
	stbl = append(stbl, more...)
	return mp4Box("trak", mp4Box("mdia", hdlr, mp4Box("minf", mp4Box("stbl", stbl...))))
}

// writeMP4 writes an MP4 file of moov's tracks, the movie data after it.
func writeMP4(t *testing.T, tracks ...[]byte) string {
	t.Helper()
	file := bytes.Join([][]byte{
		mp4Box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41")),
		mp4Box("moov", tracks...),
		mp4Box("mdat", make([]byte, 64)),
	}, nil)
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRunSheetsReadsAnMP4WithoutSyncSamplesAsAWindow reads an MP4 whose
// video sync sample table lists none of its samples as one window: ffmpeg
// then indexes only the first sample as a keyframe, so every list entry
// would decode from the start of the file. MP4s that list their sync
// samples, leave the table out (every sample is one), or keep their samples
// in fragments still read through a list.
func TestRunSheetsReadsAnMP4WithoutSyncSamplesAsAWindow(t *testing.T) {
	audio := mp4Track("soun", 500, mp4FullBox("stss", 0))
	for _, tc := range []struct {
		name   string
		tracks [][]byte
		window bool
	}{
		{"empty sync sample table", [][]byte{audio, mp4Track("vide", 1200, mp4FullBox("stss", 0))}, true},
		{"listed sync samples", [][]byte{mp4Track("vide", 1200, mp4FullBox("stss", 2, 1, 31))}, false},
		{"no sync sample table", [][]byte{mp4Track("vide", 1200, nil)}, false},
		{"fragmented", [][]byte{mp4Track("vide", 0, mp4FullBox("stss", 0)), mp4Box("mvex")}, false},
		{"empty table on an audio track only", [][]byte{audio, mp4Track("vide", 1200, nil)}, false},
		{"random access sample group", [][]byte{mp4Track("vide", 1200, mp4FullBox("stss", 0), mp4FullBox("sbgp", binary.BigEndian.Uint32([]byte("rap ")), 1, 1200, 1))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := sheetsRequest([]float64{5, 15, 25, 35}, 2, 2)
			req.Input = writeMP4(t, tc.tracks...)
			fake := &fakeSheets{format: "mov,mp4,m4a,3gp,3g2,mj2", frames: []fakeSheetFrame{tagged(10, 5), tagged(20, 15), tagged(30, 25), tagged(40, 35)}}
			if tc.window {
				fake.frames = []fakeSheetFrame{timed(10, "5"), timed(20, "15"), timed(30, "25"), timed(40, "35")}
				fake.packetEnd = 40
			}
			_, err := (Runner{Exec: fake.exec}).Run(t.Context(), req)
			if len(fake.calls) < 2 {
				t.Fatalf("want a probe and a read, got %q", fake.calls)
			}
			if list := slices.Contains(fake.calls[1], "concat"); list == tc.window {
				t.Fatalf("read %q, want window=%t", fake.calls[1], tc.window)
			}
			if err != nil || len(fake.calls) != 2 {
				t.Fatalf("error %v after %d runs, want one read", err, len(fake.calls))
			}
		})
	}
}

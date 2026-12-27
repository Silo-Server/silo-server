//go:build unix

package hls

import (
	"bytes"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/iotest"
)

// cutStream cuts a whole stream and answers the segments and the files' root.
func cutStream(t *testing.T, stream []byte, counts packetCounts) (*cutter, *os.Root) {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, counts)
	// A pipe gives what there is, never whole packets.
	if err := c.run(iotest.HalfReader(bytes.NewReader(stream))); err != nil {
		t.Fatal(err)
	}
	return c, root
}

func fileOf(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()
	b, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// payloads are what a PID carries, without the packets around it.
func payloads(ts []byte, pid uint16) (out []byte) {
	for off := 0; off+188 <= len(ts); off += 188 {
		pkt := ts[off : off+188]
		if uint16(pkt[1]&0x1F)<<8|uint16(pkt[2]) != pid || pkt[3]&0x10 == 0 {
			continue
		}
		from := 4
		if pkt[3]&0x20 != 0 {
			from = 5 + int(pkt[4])
		}
		out = append(out, pkt[from:]...)
	}
	return out
}

// Every player but those that take parts goes on with the segments FFmpeg's own
// HLS writer made. So the cutter makes the same ones: as many, as long, with the
// same picture in each.
func TestRealFFmpegStreamIsCutAsItsOwnWriterCutsIt(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	for name, encode := range map[string][]string{
		"even keyframes":              {"-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "3"},
		"keyframes under a second":    {"-g", "24", "-keyint_min", "24", "-sc_threshold", "0", "-bf", "0"},
		"uneven, and far apart too":   {"-force_key_frames", "0,0.4,1.9,2.1,5.0,8.2,8.5,10.1", "-g", "500", "-sc_threshold", "0"},
		"one right behind another":    {"-force_key_frames", "0,3.96,4.08,8.08", "-g", "500", "-sc_threshold", "0"},
		"two before one that is late": {"-force_key_frames", "0,0.4,3.88,3.96,4.24,10.48", "-g", "500", "-sc_threshold", "0"},
		"a picture before it is due":  {"-force_key_frames", "0,1.96,3.96,5.96,7.96,8.96,9.92,11.92", "-g", "500", "-sc_threshold", "0"},
		"that, and one that is due":   {"-force_key_frames", "0,2,4,6,7.96,8,10.48,12.48", "-g", "500", "-sc_threshold", "0"},
		"pictures ahead of keyframes": {"-g", "32", "-bf", "3", "-x264-params", "open-gop=1:scenecut=0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			run := func(args ...string) []byte {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
				out, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			source := filepath.Join(dir, "source.ts")
			run(slices.Concat([]string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "13",
				"-c:v", "libx264", "-preset", "ultrafast"}, encode, []string{"-c:a", "aac", "-f", "mpegts", source})...)
			run("-i", source, "-c", "copy", "-f", "hls", "-hls_time", strconv.Itoa(copyCut), "-hls_list_size", "0", "-hls_segment_type", "mpegts",
				"-start_number", "1", "-hls_segment_filename", filepath.Join(dir, segmentPattern+".ts"), filepath.Join(dir, ffmpegPlaylist))
			list, err := os.ReadFile(filepath.Join(dir, ffmpegPlaylist))
			if err != nil {
				t.Fatal(err)
			}
			want := parseFFmpegPlaylist(bytes.NewReader(list))
			c, root := cutStream(t, run("-i", source, "-c", "copy", "-f", "mpegts", "-pes_payload_size", "0", "pipe:1"), nil)
			got := c.after(0)
			// The last is never whole: a run ends when it is stopped.
			if len(got) != len(want)-1 || len(got) < 3 {
				t.Fatalf("%d segments, FFmpeg's writer makes %d", len(got), len(want))
			}
			for i, s := range got {
				if math.Abs(s.duration-want[i].duration) > 0.001 {
					t.Errorf("segment %d lasts %.3f s, FFmpeg's %.3f", s.seq, s.duration, want[i].duration)
				}
				theirs, err := os.ReadFile(filepath.Join(dir, want[i].name))
				if err != nil {
					t.Fatal(err)
				}
				ours := fileOf(t, root, s.name)
				if !bytes.Equal(payloads(ours[s.lead.bytes:], testVideoPID), payloads(theirs, testVideoPID)) {
					t.Errorf("segment %d has another picture than FFmpeg's", s.seq)
				}
				requireParts(t, s, int64(len(ours)))
				requirePlayableParts(t, s)
			}
		})
	}
}

// requireParts holds a segment's parts to what a playlist says of them: they are
// the segment's file, one after the other, and none is longer than is said. One without
// parts is too short for any.
func requireParts(t *testing.T, s segment, size int64) {
	t.Helper()
	lasts := s.duration + s.lead.seconds
	if len(s.parts) == 0 {
		if lasts >= shortestPiece {
			t.Errorf("segment %d has no parts, and lasts %.3f s", s.seq, lasts)
		}
		return
	}
	var at int64
	var total float64
	for i, p := range s.parts {
		if p.from != at || p.to <= p.from {
			t.Fatalf("part %d of segment %d is bytes %d to %d, and the one before ends at %d", i, s.seq, p.from, p.to, at)
		}
		if p.seconds > partTarget+0.001 {
			t.Errorf("part %d of segment %d lasts %.3f s, more than the %.1f that are said", i, s.seq, p.seconds, partTarget)
		}
		if p.keyed != (i == 0) && i == 0 {
			t.Errorf("segment %d does not begin with a keyframe", s.seq)
		}
		at, total = p.to, total+p.seconds
	}
	if at != size || math.Abs(total-lasts) > 0.001 {
		t.Errorf("the parts of segment %d are %d bytes and %.3f s, the segment %d and %.3f", s.seq, at, total, size, lasts)
	}
}

// stampedPictures is a stream of pictures, one every fortieth of a second, with a
// keyframe every so many, from a time stamp on.
func stampedPictures(n, every int, from int64) []byte {
	return picturesKeyed(n, from, func(i int) bool { return i%every == 0 })
}

func picturesKeyed(n int, from int64, keyed func(i int) bool) []byte {
	return picturesApart(stampHz/40, n, from, keyed)
}

func picturesApart(ticks int64, n int, from int64, keyed func(i int) bool) []byte {
	return picturesAt(n, func(i int) int64 { return from + int64(i)*ticks }, keyed)
}

func picturesAt(n int, shown func(i int) int64, keyed func(i int) bool) []byte {
	return reorderedPictures(n, func(i int) (int64, int64, bool) { return shown(i), shown(i), keyed(i) })
}

// reorderedPictures are n pictures in the order they are decoded in.
func reorderedPictures(n int, picture func(i int) (shown, decoded int64, keyed bool)) []byte {
	var b bytes.Buffer
	b.Write(patPacket())
	b.Write(pmtPacket(h264Program()))
	for i := range n {
		shown, decoded, keyed := picture(i)
		af := []byte{0}
		if keyed {
			af[0] = 0x40
		}
		b.Write(tsPacket(testVideoPID, true, af, pesHeader(shown&(stampWrap-1), decoded&(stampWrap-1))))
		b.Write(tsPacket(testVideoPID, false, nil, []byte{byte(i)}))
	}
	return b.Bytes()
}

// A player that reads the segments as one stream takes a counter that jumps for
// packets that were lost, and drops a picture. The next run's packets go on from
// the last that players were given, whatever the run before wrote after it.
func TestPacketsAreCountedOnFromRunToRun(t *testing.T) {
	first, root := cutStream(t, stampedPictures(250, 80, 0), nil)
	segments := first.after(0)
	served := segments[1] // the second; the rest was never listed
	second, after := cutStream(t, stampedPictures(90, 80, 0), served.counts)
	joined := slices.Concat(fileOf(t, root, segments[0].name), fileOf(t, root, served.name), fileOf(t, after, second.after(0)[0].name))
	next := map[uint16]byte{}
	for off := 0; off < len(joined); off += 188 {
		pkt := joined[off : off+188]
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		if want, seen := next[pid]; seen && pkt[3]&0x0F != want {
			t.Fatalf("packet %d of PID %#x is counted %d, want %d", off/188, pid, pkt[3]&0x0F, want)
		}
		next[pid] = (pkt[3] + 1) & 0x0F
	}
}

// hls.js loads no more once a part is shorter than its sound is behind its
// picture, and the last of a segment is what is left of it. No segment is longer
// than the first either, by which the epoch's target duration is told.
func TestNoPartIsTooShort(t *testing.T) {
	for every := 20; every < 100; every++ { // a keyframe after half a second to 2.5 s
		c, root := cutStream(t, stampedPictures(600, every, 0), nil)
		cut := c.after(0)
		if len(cut) < 3 {
			t.Fatalf("a keyframe every %d pictures: %d segments of 15 seconds", every, len(cut))
		}
		for _, s := range cut {
			requireParts(t, s, int64(len(fileOf(t, root, s.name))))
			requirePlayableParts(t, s)
			if s.duration > cut[0].duration+0.001 {
				t.Errorf("a keyframe every %d pictures: segment %d lasts %.3f s, and the first %.3f", every, s.seq, s.duration, cut[0].duration)
			}
		}
	}
	for name, stream := range map[string][]byte{
		"two seconds but for a picture": picturesApart(stampHz/50, 1200, 0, func(i int) bool { return i%99 == 0 }),
		"two seconds but for a tick":    picturesAt(800, func(i int) int64 { return int64(i)*stampHz/40 - int64(i/80) }, func(i int) bool { return i%80 == 0 }),
	} {
		c, _ := cutStream(t, stream, nil)
		for _, s := range c.after(0) {
			if s.duration > c.after(0)[0].duration+0.001 {
				t.Errorf("%s: segment %d lasts %.3f s, and the first %.3f", name, s.seq, s.duration, c.after(0)[0].duration)
			}
		}
	}
}

// Pictures that are predicted from later ones are decoded in another order than they
// are shown. How much of a segment is left is told by when they are decoded, as its
// parts are counted. Where such pictures come right before a keyframe too, that is
// decoded earlier, by as many as they are.
func TestNoPartIsTooShortWhereThePicturesAreReordered(t *testing.T) {
	for _, open := range []bool{false, true} {
		for _, rate := range []int64{10, 15, 24, 25, 30, 50, 60} {
			for group := 12; group <= 125; group++ {
				n := max(int(rate)*15, 4*group)
				order := codingOrder(n, group, open)
				c, root := cutStream(t, reorderedPictures(n, func(i int) (shown, decoded int64, keyed bool) {
					return int64(order[i]) * stampHz / rate, (int64(i) - 2) * stampHz / rate, order[i]%group == 0
				}), nil)
				cut := c.after(0)
				if len(cut) < 2 {
					t.Fatalf("%d a second, a keyframe every %d: %d segments", rate, group, len(cut))
				}
				for _, s := range cut {
					requireParts(t, s, int64(len(fileOf(t, root, s.name))))
					requirePlayableParts(t, s)
				}
				if t.Failed() {
					t.Fatalf("%d a second, a keyframe every %d, open %v", rate, group, open)
				}
			}
		}
	}
}

// codingOrder is the order x264 codes n pictures in with -bf 3: up to three of them
// after the one they are predicted from, the middle one first. The keyframe of an open
// group is such a one too, and a closed group ends with one.
func codingOrder(n, group int, open bool) []int {
	order := []int{0}
	for last := 0; len(order) < n; {
		next := (last/group + 1) * group
		if !open && last < next-1 {
			next--
		}
		next = min(next, last+4)
		order = append(order, next)
		switch between := next - last - 1; between {
		case 3:
			order = append(order, last+2, last+1, last+3)
		default:
			for i := range between {
				order = append(order, last+1+i)
			}
		}
		last = next
	}
	return order[:n]
}

func requirePlayableParts(t *testing.T, s segment) {
	t.Helper()
	for i, p := range s.parts {
		if p.seconds < shortestPiece-0.001 {
			t.Errorf("part %d of %d of segment %d, which lasts %.3f s, lasts %.3f s", i, len(s.parts), s.seq, s.duration, p.seconds)
		}
	}
}

// Nor where a keyframe comes right behind the one a segment was cut at, as at a change of
// scene. The segment is cut there all the same, for those who go by whole ones. It has no
// parts, and the next begins with it for those who take them.
func TestAKeyframeRightBehindAnotherLeavesNoShortPart(t *testing.T) {
	keyframes := []int{0, 160, 163, 243, 323, 330, 1200, 1203, 1206, 1209, 1300}
	stream := picturesKeyed(1400, 0, func(i int) bool { return slices.Contains(keyframes, i) })
	c, root := cutStream(t, stream, nil)
	cut := c.after(0)
	var lasting, leads []float64
	var before []byte // what the next segment's file begins with
	for _, s := range cut {
		lasting, leads = append(lasting, s.duration*40), append(leads, s.lead.seconds*40)
		requireParts(t, s, int64(len(fileOf(t, root, s.name))))
		requirePlayableParts(t, s)
		file := fileOf(t, root, s.name)
		if !bytes.Equal(file[:s.lead.bytes], before) {
			t.Errorf("segment %d begins with %d bytes that are not the %d of what was too short", s.seq, s.lead.bytes, len(before))
		}
		if before = nil; len(s.parts) == 0 {
			before = file
		}
	}
	// Those that are due by then are cut at each keyframe, after a gap of twenty seconds too.
	same := func(a, b float64) bool { return math.Abs(a-b) < 0.001 }
	if want := []float64{160, 3, 80, 80, 877, 3, 3, 3, 91}; !slices.EqualFunc(lasting, want, same) {
		t.Errorf("segments of %v pictures, want %v", lasting, want)
	}
	if want := []float64{0, 0, 3, 0, 0, 0, 3, 6, 0}; !slices.EqualFunc(leads, want, same) {
		t.Errorf("that begin with %v pictures, want %v", leads, want)
	}
}

// FFmpeg's writer counts from the first packet it is given, which is mostly of sound: of the
// frame that goes on when the first picture is shown. A keyframe that comes sooner than it
// is due by less than that still ends its segment.
func TestCutsAreCountedFromTheFirstSound(t *testing.T) {
	const picture, tick = stampHz / 50, stampHz / 1000
	for name, tc := range map[string]struct {
		keyframes []int // pictures, 50 a second
		sound     int64 // when the first is heard, from the first picture
		late      bool  // its packets come after that picture
		want      []float64
	}{
		"a picture early":               {[]int{0, 100, 200, 302, 399, 499}, -24 * tick, false, []float64{2, 2, 2.04, 1.94, 2}},
		"in a packet after the picture": {[]int{0, 100, 200, 302, 399, 499}, -24 * tick, true, []float64{2, 2, 2.04, 1.94, 2}},
		"by less than it is early":      {[]int{0, 100, 200, 302, 399, 499}, -19 * tick, false, []float64{2, 2, 2.04, 3.94}},
		"with the picture":              {[]int{0, 100, 200, 302, 399, 499}, 0, false, []float64{2, 2, 2.04, 3.94}},
		"after it":                      {[]int{0, 100, 200, 302, 399, 499}, 30 * tick, true, []float64{2, 2, 2.04, 3.94}},
		"long before it":                {[]int{0, 50, 100, 150, 200, 250, 300}, -1500 * tick, false, []float64{1, 2, 2}},
		// Each that is due counts once.
		"two times over": {[]int{0, 50, 100, 150, 200, 250, 300}, -4100 * tick, false, []float64{1, 1, 1, 1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			const from = 1000 // where time stamps begin again is between the two
			stream := picturesApart(picture, 520, from, func(i int) bool { return slices.Contains(tc.keyframes, i) })
			at := 2 * 188 // behind the tables
			if tc.late {
				at += 4 * 188
			}
			sound := tsPacket(testAudioPID, true, nil, pesHeader(from+tc.sound, from+tc.sound))
			later := tsPacket(testAudioPID, true, nil, pesHeader(from+tc.sound+stampHz, from+tc.sound+stampHz))
			c, _ := cutStream(t, slices.Concat(stream[:at], sound, later, stream[at:]), nil)
			var got []float64
			for _, s := range c.after(0) {
				got = append(got, math.Round(s.duration*1e3)/1e3)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("segments of %v seconds, want %v", got, tc.want)
			}
		})
	}
}

// A part ends in front of a picture, and one can come late: where pictures are left out,
// or are few. The part then ends in front of an earlier one, if it can.
func TestNoPartIsTooLongWhereAPictureComesLate(t *testing.T) {
	for name, shown := range map[string]func(i int) int64{
		"four of fifty left out": func(i int) int64 { return int64(i+4*((i+37)/46)) * stampHz / 25 },
		"three a second":         func(i int) int64 { return int64(i) * stampHz / 3 },
		"four a second":          func(i int) int64 { return int64(i) * stampHz / 4 },
	} {
		c, root := cutStream(t, picturesAt(400, shown, func(i int) bool { return i%46 == 0 }), nil)
		cut := c.after(0)
		if len(cut) < 3 {
			t.Fatalf("%s: %d segments", name, len(cut))
		}
		for _, s := range cut {
			requireParts(t, s, int64(len(fileOf(t, root, s.name))))
			requirePlayableParts(t, s)
		}
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

// A segment is finished a moment before the rendition takes it in. A player that
// asks for one of its parts then has it from a playlist.
func TestTheLastPartsAreThereUntilTheirSegmentIs(t *testing.T) {
	c, _ := cutStream(t, stampedPictures(120, 80, 0), nil)
	if got := c.grown(0); got.n != 1 || len(got.parts) < 7 {
		t.Errorf("of the segment that is whole there is %+v", got)
	}
	taken := c.after(0)[0]
	if got := c.grown(taken.seq); got.n != 2 || len(got.parts) == 0 {
		t.Errorf("of the next there is %+v", got)
	}
}

// Time stamps begin again at zero every 26 hours, and a channel runs longer.
func TestSegmentsGoOnWhereTimeStampsBeginAgain(t *testing.T) {
	c, _ := cutStream(t, stampedPictures(401, 80, stampWrap-3*stampHz), nil)
	got := c.after(0)
	if len(got) != 5 {
		t.Fatalf("%d segments of ten seconds, want 5", len(got))
	}
	for _, s := range got {
		if math.Abs(s.duration-2) > 0.001 {
			t.Errorf("segment %d lasts %.3f s, want 2", s.seq, s.duration)
		}
	}
}

// What comes ahead of a run's first keyframe can't be shown, and a segment that
// began with it would be refused.
func TestASegmentBeginsWithAKeyframe(t *testing.T) {
	late := stampedPictures(200, 80, 0)
	c, root := cutStream(t, slices.Concat(late[:2*188], late[(2+2*30)*188:]), nil)
	got := c.after(0)
	if len(got) == 0 {
		t.Fatal("no segment")
	}
	begins := fileOf(t, root, got[0].name)[2*188:]
	if begins[3]&0x20 == 0 || begins[5]&0x40 == 0 {
		t.Errorf("the first segment begins with packet % x", begins[:8])
	}
}

// Output that is not a transport stream, and a file that can't be written, end
// the run rather than fill a segment nobody can play.
func TestTheCutterStopsAtWhatItCannotCut(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
	if err := c.run(bytes.NewReader(bytes.Repeat([]byte("nonsense"), 188))); err == nil {
		t.Error("nonsense was cut")
	}
	_ = root.Close()
	c = newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
	if err := c.run(bytes.NewReader(stampedPictures(100, 80, 0))); err == nil {
		t.Error("segments were written into a directory that is gone")
	}
}

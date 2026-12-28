package hub

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// clocked is a packet of the video's PID that carries only the program clock.
func clocked(seconds float64) []byte {
	p := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
	pcr := int64(seconds*pcrHz) % pcrWrap
	copy(p, []byte{tsSync, byte(videoPID >> 8), byte(videoPID & 0xff), 0x20, 183, 0x10,
		byte(pcr >> 25), byte(pcr >> 17), byte(pcr >> 9), byte(pcr >> 1), byte(pcr<<7) | 0x7e, 0})
	return p
}

// groups writes a group of pictures for each second from..to, a block each.
func groups(t *testing.T, r *Ring, from, to int) [][]byte {
	t.Helper()
	var out [][]byte
	for s := from; s < to; s++ {
		out = append(out, writeAll(t, r, cat(tables(streamTypeH264), clocked(float64(s)), idrUnit(), clocked(float64(s)+0.5), pUnit(), pUnit()))...)
	}
	return out
}

func drain(t *testing.T, rr livetv.RingReader) (all []byte, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for {
		block, err := rr.Next(ctx)
		if err != nil {
			return all, err
		}
		all = append(all, block...)
	}
}

func direct(r *Ring, behind time.Duration) livetv.RingReader {
	return r.DirectReader(behind, time.Hour, true, func(mpegts.Program, pictureFormat) bool { return true })
}

// pictures counts the keyframes given.
func pictures(b []byte) int { return bytes.Count(b, idrSlice) }

// A viewer who joins a running channel begins some seconds back, however soon
// the source sent them: they are its buffer.
func TestADirectReaderBeginsSomeSecondsBack(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 20)
	got, err := drain(t, direct(r, 8*time.Second))
	if n := pictures(got); !errors.Is(err, context.DeadlineExceeded) || n != 9 {
		t.Errorf("8 s back: %d groups, %v", n, err)
	}
	if !bytes.HasPrefix(got, cat(tables(streamTypeH264), idrUnit())) {
		t.Error("it does not begin with the program's tables and a picture")
	}
	if got, _ := drain(t, direct(r, time.Hour)); pictures(got) != 20 {
		t.Errorf("further back than there is: %d groups, want all", pictures(got))
	}
	// The clock counts across its wrap.
	r = NewRingOf(livetv.RingBytes)
	wrap := int(pcrWrap / pcrHz)
	groups(t, r, wrap-10, wrap+10)
	if got, _ := drain(t, direct(r, 8*time.Second)); pictures(got) != 9 {
		t.Errorf("across the wrap: %d groups", pictures(got))
	}
}

// It leaves the writer half the ring to go before it is lapped.
func TestADirectReaderKeepsClearOfTheWriter(t *testing.T) {
	size := len(cat(tables(streamTypeH264), clocked(0), idrUnit(), clocked(0), pUnit(), pUnit()))
	r := NewRingOf(20 * size)
	groups(t, r, 0, 40)
	rr := direct(r, time.Hour)
	first, err := rr.Next(t.Context())
	if err != nil || pictures(first) != 1 {
		t.Fatal(err)
	}
	if got, _ := drain(t, rr); pictures(got) > 10 {
		t.Errorf("it began %d groups back in a ring of 20", pictures(got)+1)
	}
	groups(t, r, 40, 80)
	if got, err := drain(t, rr); !errors.Is(err, io.EOF) || len(got) > 0 {
		t.Errorf("lapped: %d bytes, %v", len(got), err)
	}
}

// The stream ends for a direct player where it breaks, and begins anew behind
// the break.
func TestADirectReaderEndsWhereTheStreamBreaks(t *testing.T) {
	other := func(r *Ring) {
		writeAll(t, r, tables(streamTypeMPEG2), mpeg2Unit(1, true), mpeg2Unit(2, false))
	}
	for name, tc := range map[string]struct {
		breaks func(*Ring)
		after  int
	}{
		"redial":          {func(r *Ring) { r.resetStart(); groups(t, r, 5, 8) }, 3},
		"clock ahead":     {func(r *Ring) { groups(t, r, 60, 63) }, 3},
		"clock back":      {func(r *Ring) { groups(t, r, 0, 3) }, 3},
		"another program": {other, 0},
	} {
		r := NewRingOf(livetv.RingBytes)
		groups(t, r, 0, 5)
		rr := direct(r, time.Hour)
		if _, err := rr.Next(t.Context()); err != nil {
			t.Fatal(name, err)
		}
		tc.breaks(r)
		if got, err := drain(t, rr); !errors.Is(err, io.EOF) || pictures(got) != 4 {
			t.Errorf("%s: %d groups after the first, %v; want the 4 before it", name, pictures(got), err)
		}
		if got, _ := drain(t, direct(r, time.Hour)); pictures(got) != tc.after || (len(got) > 0) == r.reformed() {
			t.Errorf("%s: %d groups in %d bytes for a new reader, want %d", name, pictures(got), len(got), tc.after)
		}
	}
}

// A reader that opens before the source has sent a picture waits for one, and
// ends when it is closed.
func TestADirectReaderWaitsForAPicture(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	rr := direct(r, 8*time.Second)
	if got, err := drain(t, rr); len(got) > 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an empty ring: %d bytes, %v", len(got), err)
	}
	groups(t, r, 0, 2)
	if got, _ := drain(t, rr); pictures(got) != 2 {
		t.Errorf("%d groups, want both", pictures(got))
	}
	rr.Close()
	if _, err := rr.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Errorf("closed: %v", err)
	}
}

// Tiny pictures, a start each, do not fill the memory with starts.
func TestDirectStartsStayBounded(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	tiny := pes(videoPID, cat(aud, sps, pps, idrSlice), false)
	writeAll(t, r, tables(streamTypeH264))
	for range 2 * livetv.RingBytes / (500 * len(tiny)) {
		writeAll(t, r, bytes.Repeat(tiny, 500))
	}
	if n := len(r.direct.starts); n == 0 || n > maxDirectStarts {
		t.Errorf("%d starts kept", n)
	}
}

// A profile that may only watch live is never given an older picture, however few
// there are, and a reader far behind is let go.
func TestADirectReaderKeepsToItsLimit(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	all := func(mpegts.Program, pictureFormat) bool { return true }
	groups(t, r, 0, 2)
	for s := 2; s < 33; s++ { // no picture to begin with for half a minute
		writeAll(t, r, cat(clocked(float64(s)), pUnit()))
	}
	rr := r.DirectReader(8*time.Second, 20*time.Second, true, all)
	if got, err := drain(t, rr); len(got) > 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("given %d bytes of an old picture, %v", len(got), err)
	}
	groups(t, r, 33, 35)
	if got, _ := drain(t, rr); pictures(got) != 2 {
		t.Errorf("%d groups once there are new ones", pictures(got))
	}
	slow := r.DirectReader(time.Second, 500*time.Millisecond, true, all)
	if _, err := slow.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	groups(t, r, 35, 36)
	time.Sleep(600 * time.Millisecond) //nolint:forbidigo // the blocks have to age
	if _, err := slow.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Errorf("a reader past its limit: %v", err)
	}
}

// What the source turns into while it is open may not be what its viewers' players
// take, nor theirs to see.
func TestADirectReaderEndsWithTheStreamThatWasFound(t *testing.T) {
	twoPrograms := []byte{0x00, 0xb0, 17, 0, 1, 0xc1, 0, 0, 0, 1, 0xe0 | pmtPIDTest>>8, 0, 0, 2, 0xe0 | 0x1f, 0, 0, 0, 0, 0}
	larger := bytes.Replace(mpeg2Unit(1, true), []byte{0x78, 0x04, 0x38}, []byte{0xf0, 0x08, 0x70}, 1)
	for name, change := range map[string]func(r *Ring){
		"another program joins": func(r *Ring) {
			writeAll(t, r, cat(psi(patPID, twoPrograms), clocked(5.5), mpeg2Unit(1, true)))
		},
		"another chroma": func(r *Ring) {
			writeAll(t, r, pes(videoPID, cat(mpeg2Header(2), mpeg2Picture), false), mpeg2Unit(2, false))
		},
		"a larger picture": func(r *Ring) { writeAll(t, r, larger, mpeg2Unit(2, false)) },
	} {
		r := NewRingOf(livetv.RingBytes)
		writeAll(t, r, cat(tables(streamTypeMPEG2), clocked(5)), mpeg2Unit(1, true), pes(videoPID, cat(mpeg2Header(1), mpeg2Picture), false), mpeg2Unit(2, false))
		rr := direct(r, time.Hour)
		if _, err := rr.Next(t.Context()); err != nil || r.reformed() {
			t.Fatal(name, err, r.reformed())
		}
		change(r)
		if _, err := drain(t, rr); !errors.Is(err, io.EOF) || !r.reformed() {
			t.Errorf("%s: %v, noticed %v", name, err, r.reformed())
		}
		r.resetStart()
		if r.reformed() {
			t.Errorf("%s: still after a redial, whose probe finds it", name)
		}
	}
	// The first map is not what the probe found.
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 2)
	rr := r.DirectReader(0, time.Hour, true, func(p mpegts.Program, _ pictureFormat) bool { return p.Video.Codec == livetv.VideoHEVC })
	if _, err := rr.Next(t.Context()); !errors.Is(err, io.EOF) || !r.reformed() {
		t.Errorf("another stream than was found: %v, noticed %v", err, r.reformed())
	}
}

// watchedContext tells when who holds it begins to wait on it.
type watchedContext struct {
	context.Context //nolint:containedctx // it is one
	asked           chan struct{}
	once            sync.Once
}

func (c *watchedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.asked) })
	return c.Context.Done()
}

// A redial ends a reader that waits, not only one that reads on.
func TestARedialWakesADirectReader(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 1)
	rr := direct(r, 0)
	if _, err := rr.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	waiting := &watchedContext{Context: t.Context(), asked: make(chan struct{})}
	go func() { _, err := rr.Next(waiting); ended <- err }()
	<-waiting.asked
	r.resetStart()
	select {
	case err := <-ended:
		if !errors.Is(err, io.EOF) {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("it still waits")
	}
}

// What a player is given at once, less what it can have played, is its buffer.
func TestADirectReaderTellsHowFarAheadItsPlayerGot(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 20)
	rr := direct(r, 8*time.Second).(*directReader)
	if rr.Lead() != 0 {
		t.Fatalf("a lead of %v before anything was read", rr.Lead())
	}
	_, _ = drain(t, rr)
	if lead := rr.Lead(); lead < 7500*time.Millisecond || lead > 9*time.Second {
		t.Errorf("a lead of %v, want about the 8 s it began back", lead)
	}
	// A source still sending what it had adds to it; time alone does not.
	groups(t, r, 20, 23)
	_, _ = drain(t, rr)
	if lead := rr.Lead(); lead < 10500*time.Millisecond || lead > 12*time.Second {
		t.Errorf("a lead of %v after three seconds more", lead)
	}
}

var mpeg2Picture = []byte{0, 0, 1, 0x00, 0x00, 1 << 3, 0xff, 0xf8, 0, 0, 1, 0x01, 0x22}

// mpeg2Header is a sequence header with its extension, which names the chroma.
func mpeg2Header(chroma byte) []byte {
	return []byte{0, 0, 1, 0xb3, 0x78, 0x04, 0x38, 0x35, 0, 0, 1, 0xb5, 0x14, 0x80 | chroma<<1, 0, 1, 0}
}

// h264Sets are the sequence parameter set id (0 or 1), of 1920x1088 or 1280x720
// pictures of frames or fields, and the picture parameter set of the same id that
// names it.
func h264Sets(id int, small, interlaced bool) []byte {
	name := []string{"1", "010"}[id]
	rest := name + "1" + "011" + "010" + "0" // order, references
	switch {
	case small:
		rest += "0000001010000" + "00000101101" + "1" // 80 blocks wide, 45 high
	case interlaced:
		rest += "0000001111000" + "00000100010" + "0" + "0" // 120 wide, 34 pairs high
	default:
		rest += "0000001111000" + "0000001000100" + "1" // 120 wide, 68 high
	}
	return cat([]byte{0, 0, 0, 1, 0x67, 77, 0, 40}, packed(rest+"1"+"0"+"0"+"1"), []byte{0, 0, 0, 1, 0x68}, packed(name+name+"0011"))
}

// h264Picture is the only slice of a keyframe, which uses the sets of that id.
func h264Picture(id int) []byte {
	return cat([]byte{0, 0, 1, 0x65}, packed("1"+"0001000"+[]string{"1", "010"}[id]+"1"), bytes.Repeat([]byte{0x5a}, 40))
}

func packed(bits string) []byte {
	var out []byte
	for ; len(bits) > 0; bits = bits[min(8, len(bits)):] {
		var b byte
		for i := range 8 {
			if b <<= 1; i < len(bits) && bits[i] == '1' {
				b |= 1
			}
		}
		out = append(out, b)
	}
	return out
}

// A channel that goes to interlaced pictures and back plays on for a player that
// takes both, and ends for one that takes whole pictures alone, before it is given
// one. Sets that no picture uses change nothing, and a picture may use sets that
// came before.
func TestAnotherScanEndsADirectStreamForWhoDoesNotTakeIt(t *testing.T) {
	unit := func(parts ...[]byte) []byte { return pes(videoPID, cat(aud, cat(parts...)), false) }
	frames, fields, small := h264Sets(0, false, false), h264Sets(1, false, true), h264Sets(1, true, false)
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeH264), unit(frames, h264Picture(0)), unit(frames, small, h264Picture(0)), unit(frames, fields, h264Picture(0)))
	if now := r.scanner.format; now.width != 1920 || now.height != 1088 || !r.fits(false) {
		t.Fatalf("read as %+v, fits %t", now, r.fits(false))
	}
	both := direct(r, time.Hour)
	framesOnly := r.DirectReader(time.Hour, time.Hour, false, func(mpegts.Program, pictureFormat) bool { return true })
	key := []byte{0, 0, 1, 0x65}
	for _, rr := range []livetv.RingReader{both, framesOnly} {
		if got, err := drain(t, rr); bytes.Count(got, key) != 3 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%d pictures, %v", bytes.Count(got, key), err)
		}
	}
	writeAll(t, r, unit(h264Picture(1)))
	if got, err := drain(t, framesOnly); !errors.Is(err, io.EOF) || len(got) > 0 || r.fits(false) {
		t.Errorf("who takes frames alone: %d bytes, %v", len(got), err)
	}
	writeAll(t, r, unit(frames, h264Picture(0)))
	if got, err := drain(t, both); bytes.Count(got, key) != 2 || !errors.Is(err, context.DeadlineExceeded) || !r.fits(true) {
		t.Errorf("who takes both: %d pictures, %v", bytes.Count(got, key), err)
	}
	// Another size that is used ends it, before the first picture of it.
	writeAll(t, r, unit(small, h264Picture(1)))
	if got, err := drain(t, both); !errors.Is(err, io.EOF) || len(got) > 0 || r.fits(true) {
		t.Errorf("another size: %d bytes, %v", len(got), err)
	}
}

// A packet that a tuner marks as damaged changes nothing.
func TestADamagedPacketEndsNoDirectStream(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, cat(tables(streamTypeMPEG2), clocked(5)), mpeg2Unit(1, true), mpeg2Unit(1, true))
	damaged := bytes.Replace(mpeg2Unit(1, true), []byte{0x78, 0x04, 0x38}, []byte{0xf0, 0x08, 0x70}, 1)
	clock := clocked(5000)
	damaged[1] |= transportError
	damaged[3], damaged[4] = damaged[3]|0x30, 0xff // its lengths are wrong as well
	// A header whose middle is lost: its two ends together name another size.
	begun, rest := pes(videoPID, []byte{0, 0, 1, 0xb3, 0xf0}, false), bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
	copy(rest, []byte{tsSync, byte(videoPID >> 8), byte(videoPID & 0xff), 0x30, 173, 0})
	copy(rest[178:], []byte{0x08, 0x70, 0x35, 0, 0, 1, 0xb8, 0, 0, 0})
	middle := bytes.Clone(rest)
	middle[1], middle[4] = middle[1]|transportError, 0xff
	clock[1] |= transportError
	rr := direct(r, time.Hour)
	if _, err := rr.Next(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeAll(t, r, damaged, clock, begun, middle, rest, mpeg2Unit(1, true), mpeg2Unit(2, false))
	if _, err := drain(t, rr); !errors.Is(err, context.DeadlineExceeded) || r.reformed() {
		t.Errorf("%v, reformed %t", err, r.reformed())
	}
	if got, _ := drain(t, r.Reader()); bytes.Contains(got, damaged) {
		t.Error("a new reader begins with the damaged packet")
	}
}

// Without a clock in the stream, a picture is as old as its arrival.
func TestADirectReaderKeepsToItsLimitWithoutAClock(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	null := append([]byte{tsSync, 0x1f, 0xff, 0x10}, make([]byte, livetv.TSPacketBytes-4)...)
	padding := bytes.Repeat(null, 1+livetv.RingBytes/maxDirectStarts/livetv.TSPacketBytes) // a start is kept every so many bytes
	unclocked := func() { writeAll(t, r, cat(tables(streamTypeH264), idrUnit(), pUnit(), padding)) }
	for range 5 {
		unclocked()
	}
	time.Sleep(600 * time.Millisecond) //nolint:forbidigo // the blocks have to age
	rr := r.DirectReader(0, 500*time.Millisecond, true, func(mpegts.Program, pictureFormat) bool { return true })
	if got, err := drain(t, rr); len(got) > 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%d old bytes, %v", len(got), err)
	}
	unclocked()
	unclocked()
	if got, _ := drain(t, rr); pictures(got) == 0 {
		t.Error("nothing once there is a new picture")
	}
}

// The probe can have read sets that no picture uses: what the pictures are decides.
func TestThePicturesDecideNotTheSetsTheProbeRead(t *testing.T) {
	found := livetv.StreamInfo{Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420, Interlaced: true}
	same := pictureFormat{width: 1920, height: 1080, depth: 8, chroma: livetv.Chroma420}
	deeper, other, unknown := same, same, pictureFormat{}
	deeper.depth, other.width = 10, 1280
	if !same.is(found) || !unknown.is(found) || deeper.is(found) || other.is(found) {
		t.Error("the format does not decide")
	}
	// MPEG-2 whose first header has no extension is 4:2:0 until one says otherwise.
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeMPEG2), mpeg2Unit(1, true), mpeg2Unit(2, false))
	if !r.scanner.format.is(livetv.StreamInfo{BitDepth: 8, Chroma: livetv.Chroma420}) || r.scanner.format.depth != 8 {
		t.Errorf("read as %+v", r.scanner.format)
	}
	writeAll(t, r, pes(videoPID, cat(mpeg2Header(2), mpeg2Picture), false))
	if !r.reformed() {
		t.Error("another chroma was not noticed")
	}
}

// The map of the program moves to another PID and names the same tracks. What
// comes then may be another picture, which is judged anew.
func TestAMovedProgramMapEndsADirectReader(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 3)
	rr := direct(r, time.Hour)
	if got, _ := drain(t, rr); pictures(got) != 3 {
		t.Fatalf("%d pictures", pictures(got))
	}
	const moved = 0x1001
	writeAll(t, r, psi(patPID, patSectionFor(moved)), psi(moved, pmtSection([2]int{streamTypeH264, videoPID}, [2]int{0x0f, audioPIDTest})), idrUnit(), pUnit())
	if _, err := drain(t, rr); !errors.Is(err, io.EOF) || r.reformed() {
		t.Errorf("%v, reformed %t", err, r.reformed())
	}
}

// A stream can go on for days without a break.
func TestADirectReaderBeginsRightAfterDays(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 10)
	r.direct.passed += 102_475 * pcrHz // more nanosecond ticks than an int64 holds, soon
	for i := range r.direct.starts {
		r.direct.starts[i].at += 102_475 * time.Second
	}
	groups(t, r, 10, 20)
	if got, _ := drain(t, direct(r, 8*time.Second)); pictures(got) != 9 {
		t.Errorf("%d groups, want 9", pictures(got))
	}
}

// Without a clock in the stream it begins by when the pictures came.
func TestADirectReaderBeginsByArrivalWithoutAClock(t *testing.T) {
	d := newDirectIndex()
	for ago := 20; ago > 0; ago-- {
		d.starts = append(d.starts, directStart{came: time.Now().Add(-time.Duration(ago) * time.Second), pos: int64(20 - ago)})
	}
	if at, ok := d.pick(8*time.Second, time.Hour, livetv.RingBytes); !ok || at.pos != 12 {
		t.Errorf("begins at the start %d of 20, want the one 8 s old", at.pos)
	}
}

// An H.265 stream can ask for another dynamic range in a message, with the same
// parameter sets.
func TestAnotherDynamicRangeEndsADirectReader(t *testing.T) {
	asks := func(transfer byte) []byte {
		return pes(videoPID, cat(hevcVPS, hevcSPS, hevcPPS, []byte{0, 0, 1, 39 << 1, 1, 147, 1, transfer, 0x80}, hevcCRA), false)
	}
	next := pes(videoPID, hevcP, false)
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeHEVC), asks(16), next, asks(16), next)
	hdr10 := livetv.StreamInfo{DynamicRange: livetv.DynamicRangeHDR10}
	if r.reformed() || !r.scanner.format.is(hdr10) || r.scanner.format.is(livetv.StreamInfo{}) {
		t.Fatalf("read as %+v, reformed %t", r.scanner.format, r.reformed())
	}
	rr := direct(r, time.Hour)
	if _, err := drain(t, rr); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	writeAll(t, r, asks(18), next)
	if got, err := drain(t, rr); !errors.Is(err, io.EOF) || len(got) > 0 || !r.reformed() {
		t.Errorf("%d bytes, %v, reformed %t", len(got), err, r.reformed())
	}

	// The first that asks for one can come after keyframes that did not. An
	// encoder's notes, however long, come before what it asks for.
	notes := slices.Concat([]byte{5}, bytes.Repeat([]byte{255}, 20), []byte{0}, bytes.Repeat([]byte{0x41}, 20*255))
	late := pes(videoPID, cat(hevcVPS, hevcSPS, hevcPPS, []byte{0, 0, 1, 39 << 1, 1}, notes, []byte{147, 1, 18, 0x80}, hevcCRA), false)
	r = NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeHEVC), hevcStart(), next, hevcStart(), next)
	rr = direct(r, time.Hour)
	if _, err := drain(t, rr); !errors.Is(err, context.DeadlineExceeded) || r.reformed() {
		t.Fatal(err, r.reformed())
	}
	writeAll(t, r, late, next)
	if _, err := drain(t, rr); !errors.Is(err, io.EOF) || !r.reformed() {
		t.Errorf("the first message: %v, reformed %t", err, r.reformed())
	}
}

// What a source sends in a burst is as old as the program's clock says, however
// lately it came.
func TestADirectReaderKeepsToItsLimitThroughABurst(t *testing.T) {
	for _, tc := range []struct{ until, want int }{{40, 0}, {15, 13}} { // it has given one of the 14 since 1 s
		for _, redialed := range []bool{false, true} {
			r := NewRingOf(livetv.RingBytes)
			groups(t, r, 0, 10)
			rr := r.DirectReader(8*time.Second, 20*time.Second, true, func(mpegts.Program, pictureFormat) bool { return true })
			if _, err := rr.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
			groups(t, r, 10, tc.until)
			if redialed {
				r.resetStart()
			}
			got, err := drain(t, rr)
			if pictures(got) != tc.want || errors.Is(err, io.EOF) != (redialed || tc.want == 0) {
				t.Errorf("a burst until %d s, redialed %t: %d pictures, %v", tc.until, redialed, pictures(got), err)
			}
		}
	}
}

// A reader that is given nothing asks for nothing: what it accepts is recorded as
// what its player had.
func TestARefusedReaderAcceptsNothing(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	groups(t, r, 0, 2)
	r.direct.reformed = true
	asked := false
	rr := r.DirectReader(0, time.Hour, true, func(mpegts.Program, pictureFormat) bool { asked = true; return true })
	if _, err := rr.Next(t.Context()); !errors.Is(err, io.EOF) || asked {
		t.Errorf("%v, asked %t", err, asked)
	}
}

// A picture is as old as its beginning, however late the next one shows it whole.
func TestADirectStartIsAsOldAsItsBeginning(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, cat(tables(streamTypeH264), clocked(0), idrUnit()))
	for s := 1; s <= 30; s++ {
		writeAll(t, r, clocked(float64(s)))
	}
	writeAll(t, r, pUnit(), pUnit())
	rr := r.DirectReader(0, 20*time.Second, true, func(mpegts.Program, pictureFormat) bool { return true })
	if got, err := drain(t, rr); len(got) > 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("given a picture 30 s old: %d bytes, %v", len(got), err)
	}
}

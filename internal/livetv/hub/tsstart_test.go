package hub

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// A synthetic transport stream: program tables, one video stream and one
// audio stream, written as a broadcast mux writes them, one access unit a
// PES packet.
const (
	patPID       = 0
	pmtPIDTest   = 0x1000
	audioPIDTest = 0x101
)

// psi is one packet carrying a whole table section on pid.
func psi(pid int, section []byte) []byte {
	p := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
	p[0], p[1], p[2], p[3] = tsSync, 0x40|byte(pid>>8&0x1f), byte(pid), 0x10
	p[4] = 0 // pointer field
	copy(p[5:], section)
	return p
}

func patSection() []byte { return patSectionFor(pmtPIDTest) }

// patSectionFor names pmt as program 1's map.
func patSectionFor(pmt int) []byte {
	// table 0, length, ts id, version, section, last, program 1 -> PMT PID, CRC
	return []byte{0x00, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe0 | byte(pmt>>8), byte(pmt), 0, 0, 0, 0}
}

// tsPacket is one packet of payload on pid, an adaptation field filling
// what the payload leaves.
func tsPacket(pid int, pusi bool, payload []byte) []byte {
	p := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
	p[0], p[1], p[2], p[3] = tsSync, byte(pid>>8&0x1f), byte(pid), 0x10
	if pusi {
		p[1] |= 0x40
	}
	if len(payload) < len(p)-4 {
		return stuffed(p, 4, payload)
	}
	copy(p[4:], payload)
	return p
}

// psiPackets is a table section over as many packets as it takes.
func psiPackets(pid int, section []byte) []byte {
	payload := append([]byte{0}, section...) // pointer field
	var out []byte
	for first := true; len(payload) > 0; first = false {
		n := min(len(payload), livetv.TSPacketBytes-4)
		chunk := append(payload[:n:n], bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes-4-n)...)
		out = append(out, tsPacket(pid, first, chunk)...)
		payload = payload[n:]
	}
	return out
}

// pmtSection lists streams as (type, pid) pairs.
func pmtSection(streams ...[2]int) []byte {
	body := []byte{0x02, 0xb0, 0, 0, 1, 0xc1, 0, 0, 0xe0 | videoPID>>8, videoPID & 0xff, 0xf0, 0}
	for _, s := range streams {
		body = append(body, byte(s[0]), 0xe0|byte(s[1]>>8), byte(s[1]), 0xf0, 0)
	}
	body = append(body, 0, 0, 0, 0) // CRC, not checked
	body[1], body[2] = 0xb0|byte((len(body)-3)>>8&0x0f), byte(len(body)-3)
	return body
}

func tables(video int) []byte {
	streams := [][2]int{{0x0f, audioPIDTest}}
	if video != 0 {
		streams = append([][2]int{{video, videoPID}}, streams...)
	}
	return append(psi(patPID, patSection()), psi(pmtPIDTest, pmtSection(streams...))...)
}

// pes is the packets of one PES packet of es on pid, the first with the
// payload unit start; randomAccess sets the transport layer's flag on it.
func pes(pid int, es []byte, randomAccess bool) []byte {
	payload := append([]byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0, 0}, es...)
	var out []byte
	for first := true; len(payload) > 0; first = false {
		p := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
		p[0], p[1], p[2], p[3] = tsSync, byte(pid>>8&0x1f), byte(pid), 0x10
		at := 4
		if first {
			p[1] |= 0x40
			if randomAccess {
				p[3], p[4], p[5], at = 0x30, 1, 0x40, 6
			}
		}
		n := copy(p[at:], payload)
		if n < len(p)-at {
			p = stuffed(p, at, payload[:n])
		}
		out = append(out, p...)
		payload = payload[n:]
	}
	return out
}

// pesSplit is pes with only the first `first` bytes of the PES packet in
// its first transport packet: the rest of its header comes in the next.
func pesSplit(pid int, es []byte, first int) []byte {
	payload := append([]byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0, 0}, es...)
	var out []byte
	for start := true; len(payload) > 0; start = false {
		p := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
		p[0], p[1], p[2], p[3] = tsSync, byte(pid>>8&0x1f), byte(pid), 0x10
		room := len(p) - 4
		if start {
			p[1] |= 0x40
			room = first
		}
		n := min(room, len(payload))
		if n < len(p)-4 {
			p = stuffed(p, 4, payload[:n])
		} else {
			copy(p[4:], payload[:n])
		}
		out = append(out, p...)
		payload = payload[n:]
	}
	return out
}

// stuffed is packet p with its payload moved to the end and the space
// before it an adaptation field, so no stuffing byte reads as stream data.
func stuffed(p []byte, at int, payload []byte) []byte {
	short := len(p) - at - len(payload)
	out := bytes.Repeat([]byte{0xff}, livetv.TSPacketBytes)
	copy(out, p[:4])
	out[3] |= 0x20
	switch {
	case at == 6:
		out[4], out[5] = byte(1+short), 0x40
	case short > 1:
		out[4], out[5] = byte(short-1), 0
	default:
		out[4] = 0
	}
	copy(out[livetv.TSPacketBytes-len(payload):], payload)
	return out
}

var (
	aud      = []byte{0, 0, 0, 1, 0x09, 0xf0}
	sps      = append([]byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x28}, bytes.Repeat([]byte{0xac}, 200)...)
	pps      = []byte{0, 0, 0, 1, 0x68, 0xee, 0x3c, 0x80}
	sei      = []byte{0, 0, 1, 0x06, 0x06, 0x01, 0xc4, 0x80} // a recovery point
	idrSlice = []byte{0, 0, 1, 0x65, 0x88, 0x84, 0x21}
	pSlice   = []byte{0, 0, 1, 0x41, 0x9a, 0x02, 0x11}
)

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func idrUnit() []byte      { return pes(videoPID, cat(aud, sps, pps, idrSlice), false) }
func recoveryUnit() []byte { return pes(videoPID, cat(aud, sps, pps, sei, pSlice), false) }
func pUnit() []byte        { return pes(videoPID, cat(aud, pSlice), false) }

// audioFlagged is an audio packet whose random access flag is set, as an
// FFmpeg mux sets it on every audio frame.
func audioFlagged() []byte { return pes(audioPIDTest, []byte{0xff, 0xf1, 0x50}, true) }

func mpeg2Unit(picture byte, sequence bool) []byte {
	es := []byte{}
	if sequence {
		es = append(es, 0, 0, 1, 0xb3, 0x78, 0x04, 0x38, 0x35, 0, 0, 1, 0xb8, 0, 8, 0, 0)
	}
	es = append(es, 0, 0, 1, 0x00, 0x00, picture<<3, 0xff, 0xf8, 0, 0, 1, 0x01, 0x22)
	return pes(videoPID, es, false)
}

// writeAll writes each block and answers them, for a test to compare with
// what a reader returns.
func writeAll(t *testing.T, r *Ring, blocks ...[]byte) [][]byte {
	t.Helper()
	for _, b := range blocks {
		if err := r.WriteBlocks(b); err != nil {
			t.Fatal(err)
		}
	}
	return blocks
}

// firstTwo is a reader's first two blocks: a table block alone does not say
// where the reader is, since every table block is the same.
func firstTwo(t *testing.T, rr livetv.RingReader) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out []byte
	for range 2 {
		block, err := rr.Next(ctx)
		if err != nil {
			t.Error(err)
			return nil
		}
		out = append(out, block...)
	}
	return out
}

// TestAReaderBeginsAtAPictureADecoderCanStartFrom: a new reader begins at
// the program tables before the newest IDR picture or recovery point,
// however many audio packets carry the random access flag since; and a
// recovery point without its parameter sets is not a start.
func TestAReaderBeginsAtAPictureADecoderCanStartFrom(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	b := writeAll(t, r,
		tables(streamTypeH264), recoveryUnit(), pUnit(),
		tables(streamTypeH264), idrUnit(), pUnit(), audioFlagged(),
		tables(streamTypeH264), pUnit(), audioFlagged(), pUnit(), audioFlagged())
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[3:6]...)) {
		t.Fatal("the reader did not begin at the tables and the IDR picture")
	}
	writeAll(t, r, tables(streamTypeH264), pes(videoPID, cat(aud, sei, pSlice), false), pUnit())
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[3:6]...)) {
		t.Fatal("a recovery point without parameter sets was taken as a start")
	}
	more := writeAll(t, r, tables(streamTypeH264), recoveryUnit(), pUnit(), audioFlagged())
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(more[0:3]...)) {
		t.Fatal("the reader did not begin at the newer recovery point")
	}
}

// TestAStartReadsAllTheSourceGave: a source sends what it had at once when it
// is opened. A start begins at the first picture of that, for as long as it is
// held, and not at one from before a redial or another program.
func TestAStartReadsAllTheSourceGave(t *testing.T) {
	r := NewRingOf(16 * livetv.TSPacketBytes)
	opened := func() []byte { return firstTwo(t, r.OpeningReader()) }
	b := writeAll(t, r, tables(streamTypeH264), idrUnit(), pUnit(), tables(streamTypeH264), idrUnit(), pUnit())
	if got := opened(); !bytes.Equal(got, cat(b[0:3]...)) {
		t.Fatal("the start did not begin at the first picture")
	}
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[3:6]...)) {
		t.Fatal("a later reader did not begin at the newest picture")
	}
	r.resetStart()
	redialed := r.OpeningReader()
	b = writeAll(t, r, tables(streamTypeH264), recoveryUnit(), pUnit())
	if got := firstTwo(t, redialed); !bytes.Equal(got, cat(b...)) {
		t.Fatal("after a redial, the start began before it")
	}
	writeAll(t, r, tables(streamTypeH264), idrUnit(), pUnit())
	if got := opened(); !bytes.Equal(got, cat(b...)) {
		t.Fatal("after a redial, the start did not begin at its first picture")
	}
	b = writeAll(t, r, tables(streamTypeMPEG2), mpeg2Unit(1, true), mpeg2Unit(2, false))
	if got := opened(); !bytes.Equal(got, cat(b...)) {
		t.Fatal("in another program, the start did not begin at its first picture")
	}
	for range 12 {
		b = writeAll(t, r, tables(streamTypeMPEG2), mpeg2Unit(1, true), mpeg2Unit(2, false))
	}
	if got := opened(); !bytes.Equal(got, cat(b...)) {
		t.Fatal("with the first picture gone, the start did not begin at the newest")
	}
}

// TestAStartThatIsThereFirstReadsAllTheSourceGave: the packager can ask for its
// reader before the feed has written anything. What the source had then comes in
// one go, and all of it is still what the channel starts with.
func TestAStartThatIsThereFirstReadsAllTheSourceGave(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	early := r.OpeningReader()
	// The two starts are of different kinds, to tell them apart.
	b := writeAll(t, r, tables(streamTypeH264), recoveryUnit(), pUnit(), tables(streamTypeH264), idrUnit(), pUnit())
	if got := firstTwo(t, early); !bytes.Equal(got, cat(b[0:3]...)) {
		t.Fatal("the start began at the newest picture, and what came before it was never shown")
	}
}

// TestAnMPEG2ReaderBeginsAtASequenceWithAnIPicture: a sequence header with
// an I picture is a start; an I picture without one, or a sequence with a P
// picture, is not.
func TestAnMPEG2ReaderBeginsAtASequenceWithAnIPicture(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	b := writeAll(t, r,
		tables(streamTypeMPEG2), mpeg2Unit(1, true), mpeg2Unit(2, false),
		tables(streamTypeMPEG2), mpeg2Unit(1, false), mpeg2Unit(2, true), mpeg2Unit(3, false), audioFlagged())
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[0:3]...)) {
		t.Fatal("the reader did not begin at the sequence with an I picture")
	}
}

// TestAReaderWaitsForAStartPoint: a reader made when the ring holds no start
// waits for the next one, and begins there; with none in its wait, it begins
// at the newest block.
func TestAReaderWaitsForAStartPoint(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeH264), pUnit(), audioFlagged())
	reader := r.Reader()
	got := make(chan []byte, 1)
	go func() { got <- firstTwo(t, reader) }()
	time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the reader is waiting when the start arrives.
	b := writeAll(t, r, pUnit(), tables(streamTypeH264), idrUnit(), pUnit())
	if block := <-got; !bytes.Equal(block, cat(b[1:4]...)) {
		t.Fatal("the waiting reader did not begin at the start that came")
	}

	none := NewRingOf(livetv.RingBytes)
	none.startWait = 30 * time.Millisecond
	n := writeAll(t, none, tables(streamTypeH264), pUnit(), audioFlagged())
	reader = none.Reader()
	began := time.Now()
	go func() { time.Sleep(60 * time.Millisecond); writeAll(t, none, pUnit()) }() //nolint:forbidigo // a block after the wait.
	if block := firstTwo(t, reader); !bytes.Equal(block, cat(n[2], pUnit())) || time.Since(began) < 30*time.Millisecond {
		t.Fatal("with no start in its wait, the reader did not begin at the newest block after the wait")
	}
}

// TestAnAudioOnlyReaderBeginsAtOnce: a program with no video has no picture
// to wait for.
func TestAnAudioOnlyReaderBeginsAtOnce(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(0), audioFlagged())
	reader := r.Reader()
	b := writeAll(t, r, audioFlagged())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if block, err := reader.Next(ctx); err != nil || !bytes.Equal(block, b[0]) {
		t.Fatalf("an audio-only reader: %v", err)
	}
}

// TestARecoveryPointSplitAcrossPackets: an SEI that a packet boundary cuts
// is still read whole.
func TestARecoveryPointSplitAcrossPackets(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	long := append([]byte{0, 0, 0, 1, 0x67}, bytes.Repeat([]byte{0xac}, 150)...)
	// The PES header, the AUD, the SPS and the PPS take 178 of the first
	// packet's 184 bytes: the SEI's payload type and size are in it, the
	// rest of its payload in the next.
	if at := 9 + len(aud) + len(long) + len(pps); at >= livetv.TSPacketBytes-4 || at+len(sei) <= livetv.TSPacketBytes-4 {
		t.Fatalf("the SEI at %d is not cut by the packet boundary", at)
	}
	b := writeAll(t, r, tables(streamTypeH264), pUnit(), tables(streamTypeH264), pes(videoPID, cat(aud, long, pps, sei, pSlice), false), pUnit())
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[2:5]...)) {
		t.Fatal("a recovery point across two packets was not found")
	}
}

// TestAReaderIsGivenTheTablesAndTheUnitFromItsFirstPacket: a start in the
// middle of a block gives the reader the newest program tables and then the
// access unit from its first packet, without the packets before it.
func TestAReaderIsGivenTheTablesAndTheUnitFromItsFirstPacket(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	before := cat(pUnit(), audioFlagged())
	writeAll(t, r, tables(streamTypeH264), cat(before, idrUnit()), pUnit())
	block := firstTwo(t, r.Reader())
	if !bytes.HasPrefix(block, cat(tables(streamTypeH264), idrUnit(), pUnit())) {
		t.Fatal("the reader was not given the tables and the access unit from its first packet")
	}
}

// TestAStartKeepsTheParameterSetsSentAheadOfIt: a muxer that sends the
// parameter sets in a PES of their own, before the IDR picture's, has the
// access unit begin at the first of them; a reader given only the
// picture's PES could not decode it.
func TestAStartKeepsTheParameterSetsSentAheadOfIt(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	sets := cat(pes(videoPID, cat(aud, sps), false), pes(videoPID, pps, false))
	picture := pes(videoPID, idrSlice, false)
	writeAll(t, r, tables(streamTypeH264), cat(pUnit(), audioFlagged(), sets, picture), pUnit())
	block := firstTwo(t, r.Reader())
	if !bytes.HasPrefix(block, cat(tables(streamTypeH264), sets, picture, pUnit())) {
		t.Fatal("the reader was not given the parameter sets sent ahead of its picture")
	}
}

// TestAPESHeaderSplitAcrossPackets: a PES whose first transport packet is
// mostly adaptation field, its header finished in the next packet, is read,
// and the start is at its first packet.
func TestAPESHeaderSplitAcrossPackets(t *testing.T) {
	for _, first := range []int{1, 4, 8} {
		r := NewRingOf(livetv.RingBytes)
		unit := pesSplit(videoPID, cat(aud, sps, pps, idrSlice), first)
		writeAll(t, r, tables(streamTypeH264), cat(pUnit(), unit), pUnit())
		block := firstTwo(t, r.Reader())
		if !bytes.HasPrefix(block, cat(tables(streamTypeH264), unit, pUnit())) {
			t.Fatalf("a PES with %d header bytes in its first packet was not a start", first)
		}
	}
}

// TestAProgramChangeDropsTheOldProgramsStarts: once the program map names
// another video stream, the starts held belong to a program that is gone; a
// new reader (the rendition planned again for the change) begins in the new
// program, not in the old one.
func TestAProgramChangeDropsTheOldProgramsStarts(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeH264), cat(idrUnit(), pUnit()), tables(streamTypeMPEG2), mpeg2Unit(2, false))
	if heldStart(r) {
		t.Fatal("a start of the old program held after the change")
	}
	b := writeAll(t, r, mpeg2Unit(1, true), mpeg2Unit(2, false))
	block := firstTwo(t, r.Reader())
	if !bytes.HasPrefix(block, cat(tables(streamTypeMPEG2), b[0], b[1])) {
		t.Fatal("the reader did not begin at the new program's first start")
	}
	// The video goes: a new reader begins at once, at the write position.
	writeAll(t, r, tables(0))
	if heldStart(r) {
		t.Fatal("a video start held for a program with no video")
	}
	reader := r.Reader()
	after := writeAll(t, r, audioFlagged())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if block, err := reader.Next(ctx); err != nil || !bytes.Equal(block, after[0]) {
		t.Fatalf("a reader of the program without video: %v", err)
	}
}

func heldStart(r *Ring) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

// TestAStartNeedsTheParameterSetsItsPictureNames: the PPS the picture
// names, and the SPS that PPS names, must be in the unit; other sets are not
// enough.
func TestAStartNeedsTheParameterSetsItsPictureNames(t *testing.T) {
	pps1 := []byte{0, 0, 0, 1, 0x68, 0x58, 0x3c, 0x80} // PPS 1, of SPS 0
	ppsOfSPS1 := []byte{0, 0, 0, 1, 0x68, 0xa0, 0x80}  // PPS 0, of SPS 1
	for _, c := range []struct {
		name  string
		unit  []byte
		start bool
	}{
		{"the named sets", cat(aud, sps, pps, idrSlice), true},
		{"the named sets among others", cat(aud, sps, pps1, pps, idrSlice), true},
		{"another PPS", cat(aud, sps, pps1, idrSlice), false},
		{"a PPS of another SPS", cat(aud, sps, ppsOfSPS1, idrSlice), false},
		{"a recovery point with another PPS", cat(aud, sps, pps1, sei, pSlice), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewRingOf(livetv.RingBytes)
			writeAll(t, r, tables(streamTypeH264), pes(videoPID, c.unit, false), pUnit())
			if heldStart(r) != c.start {
				t.Fatalf("held a start: %t; want %t", heldStart(r), c.start)
			}
		})
	}
}

// TestLargeTablesAreGivenWhole: a program map over five packets (a mux with
// many streams) is still given to a reader ahead of its start.
func TestLargeTablesAreGivenWhole(t *testing.T) {
	streams := [][2]int{{streamTypeH264, videoPID}}
	for i := range 160 {
		streams = append(streams, [2]int{0x0f, 0x200 + i})
	}
	big := cat(psi(patPID, patSection()), psiPackets(pmtPIDTest, pmtSection(streams...)))
	if n := len(big) / livetv.TSPacketBytes; n < 6 {
		t.Fatalf("the tables take %d packets", n)
	}
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, big, cat(pUnit(), idrUnit()), pUnit())
	if block := firstTwo(t, r.Reader()); !bytes.HasPrefix(block, cat(big, idrUnit(), pUnit())) {
		t.Fatal("the reader was not given the whole tables and then its start")
	}
}

// TestASectionEndingInTheNextSectionsPacket: a mux that ends each program
// map in the packet that starts the next (ahead of its pointer's target)
// still has its map read.
func TestASectionEndingInTheNextSectionsPacket(t *testing.T) {
	section := pmtSection([2]int{streamTypeH264, videoPID}, [2]int{0x0f, audioPIDTest})
	cut := 10
	first := tsPacket(pmtPIDTest, true, append([]byte{0}, section[:cut]...))
	// The tail of one section, then the head of the next.
	joint := tsPacket(pmtPIDTest, true, cat([]byte{byte(len(section) - cut)}, section[cut:], section[:cut]))
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, psi(patPID, patSection()), cat(first, joint, joint, joint), cat(idrUnit(), pUnit()))
	if !heldStart(r) {
		t.Fatal("no start: the program map was never read whole")
	}
}

// TestAMovedProgramMapDropsTheOldOne: a PAT that names another PID for the
// program map drops the map and the video it named; starts come again once
// the new map is read.
func TestAMovedProgramMapDropsTheOldOne(t *testing.T) {
	const moved = 0x1001
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeH264), cat(idrUnit(), pUnit()))
	if !heldStart(r) {
		t.Fatal("no start before the move")
	}
	future := patSectionFor(moved)
	future[5] &^= 1
	writeAll(t, r, psi(patPID, future), cat(idrUnit(), pUnit()))
	if !heldStart(r) {
		t.Fatal("an announcement for a later program invalidated the current start")
	}
	writeAll(t, r, psi(patPID, patSectionFor(moved)), cat(idrUnit(), pUnit()))
	if heldStart(r) {
		t.Fatal("a start held under a map the program no longer has")
	}
	newTables := cat(psi(patPID, patSectionFor(moved)), psi(moved, pmtSection([2]int{streamTypeH264, videoPID})))
	writeAll(t, r, newTables, cat(idrUnit(), pUnit()), pUnit())
	if block := firstTwo(t, r.Reader()); !bytes.HasPrefix(block, cat(newTables, idrUnit(), pUnit())) {
		t.Fatal("the reader did not begin with the new tables")
	}
}

// H.265 units, with a two-byte header: the parameter sets, a random access
// picture whose group of pictures is open (CRA) and one that refers back.
var (
	hevcVPS = []byte{0, 0, 0, 1, 32 << 1, 1, 0x0c, 0x01}
	hevcSPS = []byte{0, 0, 0, 1, 33 << 1, 1, 0x01, 0x01, 0x60}
	hevcPPS = []byte{0, 0, 0, 1, 34 << 1, 1, 0xc1, 0x72}
	hevcCRA = []byte{0, 0, 1, 21 << 1, 1, 0xaf, 0x15}
	hevcP   = []byte{0, 0, 1, 1 << 1, 1, 0xd0, 0x22}
)

func hevcStart() []byte { return pes(videoPID, cat(hevcVPS, hevcSPS, hevcPPS, hevcCRA), false) }

// TestAnHEVCReaderBeginsAtARandomAccessPicture: with its parameter sets, open
// group of pictures or not; one without them is no start.
func TestAnHEVCReaderBeginsAtARandomAccessPicture(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	next := pes(videoPID, hevcP, false)
	b := writeAll(t, r,
		tables(streamTypeHEVC), hevcStart(), next,
		tables(streamTypeHEVC), hevcStart(), next, audioFlagged(),
		tables(streamTypeHEVC), pes(videoPID, hevcCRA, false), next)
	if got := firstTwo(t, r.Reader()); !bytes.Equal(got, cat(b[3:6]...)) {
		t.Fatal("the reader did not begin at the newest picture that brings its parameter sets")
	}
}

// TestAChangedHEVCParameterSetDropsTheOldStart: the packager begins again as
// soon as it sees the set, before the picture that brings it is complete. An
// older start would lead it to the same change again, for ever.
func TestAChangedHEVCParameterSetDropsTheOldStart(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeHEVC), hevcStart(), hevcStart())
	if !heldStart(r) {
		t.Fatal("a repeated parameter set dropped the start")
	}
	changed := pes(videoPID, cat(hevcVPS, hevcSPS, hevcPPS, []byte{0x55}, hevcCRA), false)
	writeAll(t, r, changed)
	if heldStart(r) {
		t.Fatal("the start from before the change is still held")
	}
	writeAll(t, r, pes(videoPID, hevcP, false))
	if !heldStart(r) {
		t.Fatal("the picture that brought the change is no start")
	}
}

// TestHEVCParameterSetsStayBounded: a stream that sends parameter sets and
// never a picture is one long access unit. What is kept of it does not grow.
func TestHEVCParameterSetsStayBounded(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	writeAll(t, r, tables(streamTypeHEVC))
	for i := range 5000 {
		set := append(bytes.Clone(hevcPPS), byte(i>>8)|1, byte(i)|1, 0x80)
		writeAll(t, r, pes(videoPID, set, false))
	}
	held := 0
	for _, set := range r.scanner.sets {
		held += len(set)
	}
	if most := (maxHEVCSets + 1) * maxHEVCSetBytes; held > most || len(r.scanner.sets) > maxHEVCSets+1 {
		t.Fatalf("holds %d sets, %d bytes", len(r.scanner.sets), held)
	}
}

// TestVideoNotReadIsNotAudioOnly: a program whose video is of a codec the
// scanner does not read has no start, and a reader waits for one as for
// any video, rather than beginning at once as for audio.
func TestVideoNotReadIsNotAudioOnly(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	r.startWait = time.Hour
	writeAll(t, r, tables(0x33), pes(videoPID, idrSlice, false)) // H.266
	reader, ok := r.Reader().(*ringReader)
	if !ok || !reader.pending {
		t.Fatal("a reader of video it cannot read began at once")
	}
	reader.Close()
}

// TestARecoveryPointMessageMustBeWhole: an SEI whose recovery point message
// says it is longer than what follows is not a recovery point.
func TestARecoveryPointMessageMustBeWhole(t *testing.T) {
	if !mpegts.SEIHasRecoveryPoint([]byte{0x06, 0x01, 0xc4, 0x80}) {
		t.Fatal("a whole recovery point message")
	}
	if mpegts.SEIHasRecoveryPoint([]byte{0x06, 0x05, 0xc4}) {
		t.Fatal("a recovery point message cut short")
	}
}

// TestAnIDRWithoutParameterSetsIsNoStart: an IDR picture whose access unit
// carries no parameter sets is not where a fresh decoder can begin.
func TestAnIDRWithoutParameterSetsIsNoStart(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	r.startWait = 0
	writeAll(t, r, tables(streamTypeH264), pes(videoPID, cat(aud, idrSlice), false), pUnit())
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held {
		t.Fatal("a start at a picture with no parameter sets")
	}
}

// TestStartsStayBoundedWhateverTheStream: whatever a stream's pictures and
// tables are like (here tiny pictures, many to a block, and tables that
// change in every block), the ring holds one start, the newest, with the
// newest tables; and tables that repeat unchanged are copied once.
func TestStartsStayBoundedWhateverTheStream(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	tiny := pes(videoPID, cat(aud, sps, pps, idrSlice), false) // one packet each
	var last []byte
	for i := range 2000 {
		last = cat(psi(patPID, patSection()), psi(pmtPIDTest, pmtSection([2]int{streamTypeH264, videoPID}, [2]int{0x0f, 0x200 + i%2})))
		writeAll(t, r, cat(last, tiny, tiny, tiny, tiny, tiny))
	}
	r.mu.Lock()
	if !r.held || r.newest.seq != r.first+uint64(len(r.blocks))-1 || !bytes.Equal(r.newest.head, last) {
		t.Fatalf("the start held is not the newest, with the newest tables: %+v", r.newest.seq)
	}
	r.mu.Unlock()

	r = NewRingOf(livetv.RingBytes)
	writeAll(t, r, cat(tables(streamTypeH264), tiny, tiny))
	r.mu.Lock()
	first := &r.newest.head[0]
	r.mu.Unlock()
	writeAll(t, r, cat(tables(streamTypeH264), tiny, tiny))
	r.mu.Lock()
	defer r.mu.Unlock()
	if &r.newest.head[0] != first {
		t.Fatal("tables that repeat unchanged were copied again")
	}
}

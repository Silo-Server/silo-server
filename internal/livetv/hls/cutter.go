package hls

import (
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// A cutter makes a run's segments out of the transport stream FFmpeg writes to
// its standard output.
//
// FFmpeg's own HLS writer keeps a segment to itself until it is whole. On a
// channel sent at the pace it is watched, that is two seconds or more. The
// cutter writes each packet to the segment's file as it comes, and notes parts
// of it on the way, which a player that takes parts begins on (quick.go).
//
// It cuts where FFmpeg's writer did, whoever watches: at the first keyframe at or
// after each multiple of every seconds, counted from what that writer counted from
// (counted). The program tables go in front of every part, and the packets are counted
// on from one run to the next, so that a player that reads the segments as one stream
// misses none.
type cutter struct {
	root  *os.Root
	name  func(n int64) string
	every float64
	// news holds a token when a part or a segment was added.
	news chan struct{}

	// The reading goroutine's alone.
	rest    []byte
	tables  mpegts.Tables
	counts  packetCounts
	clock   stampClock
	file    *os.File
	written int64
	// shown and decoded are when the run's first picture is, and sound when its first
	// sound is heard, once heard is set.
	shown, decoded, sound int64
	heard                 bool
	at                    span

	mu       sync.Mutex
	finished []segment
	growing  growing
	came     arrivals // when its parts did
}

// part is a piece of a segment that a player can be given by itself: the bytes
// of its file from from to to.
type part struct {
	seconds  float64
	from, to int64
	// keyed is a part that begins with a keyframe.
	keyed bool
}

// growing is what there is of the segment being written, whose number in the run
// is n, 0 before there is one.
type growing struct {
	n     int64
	parts []part
	// counts are where the packets of the parts leave off.
	counts packetCounts
	lead   lead
	// ended is one that is whole, and was not taken in yet.
	ended bool
}

// lead is what a segment's file begins with that is not of the segment: the one before
// it, when that is too short for a part, as with a keyframe right behind another. Its
// first part begins with it. Only players that take parts are given it, who get no other
// sign of the short one; the rest have that as a segment of its own.
type lead struct {
	bytes   int64
	seconds float64
}

func (g growing) seconds() (total float64) {
	for _, p := range g.parts {
		total += p.seconds
	}
	// Added up, fifteen parts of 0.3 seconds are a hair less than the 4.5 a playlist lists.
	return float64(inTicks(total)) / stampHz
}

// span is where the segment being written stands, its times in ticks.
type span struct {
	n int64
	// begins is when its first picture is shown, and from when the first picture
	// of the part being written is decoded.
	begins, from int64
	// ahead is how long before begins that picture is decoded. The parts are counted
	// as they are decoded, and with it from when each is shown.
	ahead int64
	bytes int64 // where the part begins in the file
	keyed bool
	first bool // it is the run's first part
	// marks are the pictures it, and the parts after it, can end in front of. marked is
	// when the newest that is not early is decoded, or the part's first without one.
	marks  []mark
	marked int64
}

// ending is the mark the part ends at, or -1: the first that is not early, or the early
// one before it when the part would otherwise be longer than any should.
func (s *span) ending() int {
	i := slices.IndexFunc(s.marks, func(m mark) bool { return !m.early })
	if i > 0 && s.marks[i].decoded-s.from > inTicks(partTarget) {
		i--
	}
	return i
}

// mark is a picture a part can end in front of.
type mark struct {
	decoded, bytes int64
	keyed          bool
	counts         packetCounts
	// early is sooner than a part usually ends. It is for a part that would get too long
	// until the next mark, or until its segment ends.
	early bool
}

const (
	// firstPartSeconds is the least a run's first part lasts: a browser shows a
	// picture once a fifth of a second of sound is there too.
	firstPartSeconds = 0.35
	// partSeconds is the least any other part lasts, but for the last of a segment
	// (shortestPiece).
	partSeconds = 0.25
	// shortestPiece is the least any part lasts, the last of a segment too. hls.js
	// looks for what to load next by where its sound ends. When that is before all
	// of a part it has, it finds two that it has, and loads no more.
	shortestPiece = 0.2
	// frameSlack is what is allowed for pictures that do not come evenly.
	frameSlack = 0.02

	stampHz   = 90000
	stampWrap = int64(1) << 33
)

// newCutter makes a cutter whose packets are counted on from what players were
// last given.
func newCutter(root *os.Root, name func(int64) string, every float64, counts packetCounts) *cutter {
	if counts = maps.Clone(counts); counts == nil {
		counts = packetCounts{}
	}
	return &cutter{root: root, name: name, every: every, news: make(chan struct{}, 1), counts: counts}
}

// packetCounts are the next continuity counter of each PID.
type packetCounts map[uint16]byte

// number gives packets their counters.
func (c packetCounts) number(packets []byte) {
	for off := 0; off+188 <= len(packets); off += 188 {
		pkt := packets[off : off+188]
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		next := c[pid]
		if pkt[3]&0x10 == 0 {
			// One without a payload has the counter of the one before.
			pkt[3] = pkt[3]&0xF0 | (next-1)&0x0F
			continue
		}
		pkt[3] = pkt[3]&0xF0 | next
		c[pid] = (next + 1) & 0x0F
	}
}

// stampClock makes time stamps run on, which begin again every 26 hours.
type stampClock struct {
	set  bool
	last int64
}

func (c *stampClock) read(stamp int64) int64 {
	if !c.set {
		c.set, c.last = true, stamp
		return stamp
	}
	step := (stamp - c.last) & (stampWrap - 1)
	if step >= stampWrap/2 {
		step -= stampWrap
	}
	c.last += step
	return c.last
}

// errNotCuttable is output of the packager that is no transport stream.
var errNotCuttable = errors.New("the packager wrote no transport stream")

// run cuts what FFmpeg writes until that ends, nil, or a segment cannot be
// written. The last segment is left as it is: what comes last can be half a
// picture, from a process that was killed.
func (c *cutter) run(from io.Reader) error {
	defer func() {
		if c.file != nil {
			_ = c.file.Close()
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := from.Read(buf)
		if werr := c.write(buf[:n]); werr != nil {
			return werr
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, os.ErrClosed):
			return nil
		default:
			return err
		}
	}
}

func (c *cutter) write(b []byte) error {
	b = append(c.rest, b...)
	whole := len(b) - len(b)%188
	defer func(left []byte) { c.rest = slices.Clone(left) }(b[whole:])
	passed := 0
	for off := 0; off < whole; off += 188 {
		pkt := b[off : off+188]
		if pkt[0] != tsSync {
			return errNotCuttable
		}
		keyed, unit := c.packet(pkt)
		if unit == nil {
			continue
		}
		shown, decoded, ok := c.stamps(unit)
		if !ok {
			continue
		}
		// A picture begins with this packet: what is cut is cut in front of it.
		opens := keyed && (c.at.n == 0 || shown >= c.due())
		ends, early := c.canEnd(decoded)
		if opens || ends {
			if err := c.pass(b[passed:off]); err != nil {
				return err
			}
			passed = off
			if opens {
				if err := c.nextSegment(shown, decoded); err != nil {
					return err
				}
			} else {
				c.mark(mark{decoded: decoded, bytes: c.written, keyed: keyed, counts: maps.Clone(c.counts), early: early})
			}
			if err := c.pass(slices.Clone(c.tables.Head())); err != nil {
				return err
			}
		}
		c.endParts(decoded)
	}
	return c.pass(b[passed:whole])
}

// packet takes one packet. When a picture begins with it, it answers the
// picture's packet unit, and whether a decoder can begin there.
func (c *cutter) packet(pkt []byte) (keyed bool, unit []byte) {
	pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	begins := pkt[1]&0x40 != 0
	payload := 4
	if pkt[3]&0x20 != 0 {
		payload = 5 + int(pkt[4])
		keyed = pkt[4] > 0 && pkt[5]&0x40 != 0
	}
	if pkt[3]&0x10 == 0 || payload >= 188 {
		return false, nil
	}
	if c.tables.Read(pid, begins, pkt, pkt[payload:]) || !begins || c.tables.Current.Number == 0 {
		return false, nil
	}
	switch pid {
	case c.tables.Current.Video.PID:
		return keyed, pkt[payload:]
	case c.tables.Current.Audio.PID:
		if !c.heard {
			c.sound, _, c.heard = c.stamps(pkt[payload:])
		}
	}
	return false, nil
}

// stamps are when the picture, or the sound, that begins with a packet unit is shown and
// when it is decoded.
func (c *cutter) stamps(unit []byte) (shown, decoded int64, ok bool) {
	if len(unit) < 14 || unit[0] != 0 || unit[1] != 0 || unit[2] != 1 || unit[7]&0x80 == 0 {
		return 0, 0, false
	}
	read := func(b []byte) int64 {
		return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
	}
	pts := read(unit[9:])
	dts := pts
	if unit[7]&0x40 != 0 && len(unit) >= 19 {
		dts = read(unit[14:])
	}
	decoded = c.clock.read(dts)
	return decoded + (pts-dts)&(stampWrap-1), decoded, true
}

// canEnd reports whether a part can end in front of a picture decoded at decoded, and
// whether that is early.
func (c *cutter) canEnd(decoded int64) (ends, early bool) {
	if c.at.n == 0 {
		return false, false
	}
	least := partSeconds
	if c.at.first {
		least = firstPartSeconds
	}
	since := decoded - c.at.marked
	if since >= inTicks(least-frameSlack/2) {
		return true, false
	}
	if since < inTicks(shortestPiece) {
		return false, false
	}
	n := len(c.at.marks)
	return n == 0 || !c.at.marks[n-1].early, true
}

func (c *cutter) mark(m mark) {
	c.at.marks = append(c.at.marks, m)
	if !m.early {
		c.at.marked = m.decoded
	}
}

// endParts ends the parts that can end by a picture decoded at decoded. The next
// keyframe ends the segment, and may leave too little after a part. So where one can
// come soon, a part ends only once enough follows. When the segment's end is shown is
// not known until then. No picture is shown before it is decoded, but the keyframe the
// segment began with was shown by ahead later, from which its parts are counted.
func (c *cutter) endParts(decoded int64) {
	for {
		i := c.at.ending()
		if i < 0 {
			return
		}
		m := c.at.marks[i]
		if enough := m.decoded + c.at.ahead + inTicks(shortestPiece); enough > c.due() && decoded < enough {
			return
		}
		c.endPart(m)
	}
}

// counted is from when on the multiples of every are. FFmpeg's writer took what it was given
// first: the run's first sound, if that is sent before its first picture. Mostly it is, by
// less than a frame of sound, so keyframes that come unevenly by so much are not missed.
func (c *cutter) counted() int64 {
	if c.heard && c.sound < c.decoded {
		return c.sound
	}
	return c.shown
}

// due is from when on a keyframe ends the segment.
func (c *cutter) due() int64 { return c.counted() + inTicks(c.every)*c.at.n }

func inTicks(seconds float64) int64 { return int64(math.Round(seconds * stampHz)) }

// nextSegment ends the segment, if there is one, at a keyframe, and begins the next.
func (c *cutter) nextSegment(shown, decoded int64) error {
	if c.at.n == 0 {
		c.shown, c.decoded = shown, decoded
		return c.openSegment(shown, decoded)
	}
	lasts := shown - c.at.begins
	if len(c.growing.parts) == 0 && lasts+inTicks(c.growing.lead.seconds) < inTicks(shortestPiece) {
		return c.passOn(shown, decoded, lasts)
	}
	if err := c.endSegment(decoded, lasts); err != nil {
		return err
	}
	return c.openSegment(shown, decoded)
}

// passOn is nextSegment for one that is too short for a part. It ends without any, and
// the next begins with what it had, where its first part would have.
func (c *cutter) passOn(shown, decoded, lasts int64) error {
	short, led := c.at, c.growing.lead.seconds
	err := c.file.Close()
	c.file = nil
	c.mu.Lock()
	c.growing.counts = maps.Clone(c.counts)
	c.finishLocked(lasts)
	c.mu.Unlock()
	c.tell()
	if err := errors.Join(err, c.openSegment(shown, decoded)); err != nil {
		return err
	}
	from, err := c.root.Open(c.name(short.n))
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	if c.written, err = io.Copy(c.file, from); err != nil {
		return err
	}
	c.at.from, c.at.marked, c.at.ahead = short.from, short.from, short.ahead
	c.mu.Lock()
	c.growing.lead = lead{bytes: c.written, seconds: led + float64(lasts)/stampHz}
	c.mu.Unlock()
	return nil
}

// pass writes packets to the segment's file. With none open they came before
// the run's first keyframe, and nobody can show them.
func (c *cutter) pass(packets []byte) error {
	if c.file == nil || len(packets) == 0 {
		return nil
	}
	c.counts.number(packets)
	n, err := c.file.Write(packets)
	c.written += int64(n)
	return err
}

func (c *cutter) openSegment(shown, decoded int64) error {
	n := c.at.n + 1
	file, err := c.root.OpenFile(c.name(n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	c.file, c.written = file, 0
	c.at = span{n: n, begins: shown, from: decoded, marked: decoded, ahead: shown - decoded, keyed: true, first: n == 1}
	c.mu.Lock()
	c.growing = growing{n: n}
	c.mu.Unlock()
	return nil
}

// endPart ends the part being written at a mark, where the next one begins.
func (c *cutter) endPart(m mark) {
	c.mu.Lock()
	c.endPartLocked(m)
	c.mu.Unlock()
	c.tell()
}

func (c *cutter) endPartLocked(m mark) {
	p := part{seconds: float64(m.decoded-c.at.from) / stampHz, from: c.at.bytes, to: m.bytes, keyed: c.at.keyed}
	c.at.from, c.at.bytes, c.at.keyed, c.at.first = m.decoded, m.bytes, m.keyed, false
	c.at.marks = slices.DeleteFunc(c.at.marks, func(next mark) bool { return next.decoded < m.decoded+inTicks(shortestPiece) })
	c.at.marked = m.decoded
	for _, next := range c.at.marks {
		if !next.early {
			c.at.marked = next.decoded
		}
	}
	// A reader may hold the slice as it was.
	c.growing.parts, c.growing.counts = append(slices.Clip(c.growing.parts), p), m.counts
	c.came.took(p.seconds, time.Now())
}

// endSegment finishes the segment, with its last part, at a picture decoded at decoded.
// It lasts for lasts, from when its first picture is shown until the next one's is. Its
// parts, counted as they are decoded, can differ from that by a little: the last makes
// up for it.
func (c *cutter) endSegment(decoded, lasts int64) error {
	left := func() int64 { return c.at.begins + lasts - (c.at.from + c.at.ahead) }
	for i := c.splits(left()); i >= 0; i = c.splits(left()) {
		c.endPart(c.at.marks[i])
	}
	err := c.file.Close()
	c.file = nil
	c.mu.Lock()
	c.endPartLocked(mark{decoded: decoded, bytes: c.written, counts: maps.Clone(c.counts)})
	last := &c.growing.parts[len(c.growing.parts)-1]
	last.seconds = max(last.seconds+c.growing.lead.seconds+float64(lasts)/stampHz-c.growing.seconds(), 0.001)
	c.finishLocked(lasts)
	c.mu.Unlock()
	c.tell()
	return err
}

// finishLocked has the segment taken in, with the parts it has.
func (c *cutter) finishLocked(lasts int64) {
	g := c.growing
	c.finished = append(c.finished, segment{seq: g.n, name: c.name(g.n), duration: float64(lasts) / stampHz, parts: g.parts, counts: g.counts, lead: g.lead})
	c.growing = growing{}
}

// splits is the mark at which to end a part first when too much of the segment is left
// for one, and -1 when it is not, or no mark leaves enough for the last.
func (c *cutter) splits(left int64) int {
	if left <= inTicks(partTarget) {
		return -1
	}
	last := c.at.ending()
	if last < 0 {
		last = len(c.at.marks) - 1
	}
	for i := last; i >= 0; i-- {
		if left-(c.at.marks[i].decoded-c.at.from) >= inTicks(shortestPiece) {
			return i
		}
	}
	return -1
}

func (c *cutter) tell() {
	select {
	case c.news <- struct{}{}:
	default:
	}
}

// after are the finished segments past n, which it forgets.
func (c *cutter) after(n int64) []segment {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished = slices.DeleteFunc(c.finished, func(s segment) bool { return s.seq <= n })
	return slices.Clone(c.finished)
}

// grown is what there is of the segment past n, the zero value when that is not
// begun. It can be finished already, and not taken in yet.
func (c *cutter) grown(n int64) growing {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.finished {
		if s.seq == n+1 {
			return growing{n: s.seq, parts: s.parts, counts: s.counts, lead: s.lead, ended: true}
		}
	}
	if c.growing.n != n+1 {
		return growing{}
	}
	return c.growing
}

// gap is the most the lead of the parts fell, in seconds, and falls how often it
// fell by more than a player lasts that keeps its usual distance (holdBack).
func (c *cutter) gap() (gap float64, falls int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.came.measured(), c.came.falls(copyCut + holdSlack)
}

// measureAnew forgets how the parts came until now.
func (c *cutter) measureAnew() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.came = arrivals{}
}

// cutting is a cutter at work on one process's output.
type cutting struct {
	c    *cutter
	from *os.File
	// to is the end of the pipe the process writes to.
	to   *os.File
	done chan struct{}
	err  error // read once done is closed
}

// begin opens the pipe a process writes to, and cuts what comes out of it.
func (c *cutter) begin() (*cutting, error) {
	from, to, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	w := &cutting{c: c, from: from, to: to, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		w.err = c.run(from)
	}()
	return w, nil
}

// started lets go of the process's end of the pipe, which it has now.
func (w *cutting) started() {
	if w != nil {
		_ = w.to.Close()
	}
}

// watched are the channels to follow the cutter by, nil without one.
func (w *cutting) watched() (news, done <-chan struct{}) {
	if w == nil {
		return nil, nil
	}
	return w.c.news, w.done
}

// wait waits for the last of the output of a process that has ended.
func (w *cutting) wait() {
	if w == nil {
		return
	}
	select {
	case <-w.done:
	case <-time.After(cutLast):
	}
}

// diskFull reports that the cutter ended because the disk was full. Read once it has
// stopped.
func (w *cutting) diskFull() bool {
	return w != nil && (errors.Is(w.err, syscall.ENOSPC) || errors.Is(w.err, syscall.EDQUOT))
}

// cutLast bounds that wait: a process that left a child behind keeps the pipe
// open.
const cutLast = 2 * time.Second

// stop ends the reading, and returns when nothing of the run is written any more.
func (w *cutting) stop() {
	if w == nil {
		return
	}
	_ = w.to.Close()
	_ = w.from.Close()
	<-w.done
}

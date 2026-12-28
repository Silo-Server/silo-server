package hub

import (
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// A viewer who is given the stream as it came reads the ring over its own
// connection. Its player shows the first picture it gets, and what lies between
// that and the newest is its buffer. So the ring keeps every start it still
// holds, and such a reader begins at one some seconds old.
//
// Nothing repairs the stream for that player. Its reader ends where the packager
// would begin a new run: at a redial, a jump of the program's clock, another
// program or another picture, and when the writer has lapped it. The player
// opens the stream again and is given a safe start.

const (
	pcrHz   = 90_000
	pcrWrap = int64(1) << 33
	// pcrAhead and pcrBack are how far the clock may move between two samples,
	// as the packager judges it.
	pcrAhead = pcrHz
	pcrBack  = pcrHz / 2
	// maxDirectStarts bounds the starts kept, whatever a stream sends, and
	// directSpacing is how close in time two may be.
	maxDirectStarts = 512
	directSpacing   = 250 * time.Millisecond
)

// stretch is a part of the stream that plays on without a break.
type stretch struct {
	// end is the first block that is no longer of it, once ended is set.
	end   uint64
	ended bool
	// counted is what the clock had counted when it ended.
	counted time.Duration
}

// directStart is a start in the present stretch.
type directStart struct {
	start
	// at is the program's clock there, counted from the stretch's beginning.
	at time.Duration
	// pos counts the bytes written before it.
	pos int64
	// came is when it arrived.
	came time.Time
}

// directIndex is what the ring keeps for direct readers. Ring.mu guards it.
type directIndex struct {
	starts  []directStart
	present *stretch
	// from is where the stretch began, in bytes written.
	from int64
	// written counts the bytes written so far, ahead of the block being read.
	written int64
	// clock is the last program clock sample, -1 before there is one, and
	// passed the time it has counted in this stretch.
	clock  int64
	passed int64
	// unitAt is the time counted where the picture being read began. It is known to
	// be a start only once the next one comes.
	unitAt time.Duration
	// program is the newest map's. reformed is set once the program, a track or
	// the picture has become another since the source was dialed: what was found of
	// the stream then no longer describes it.
	program  mpegts.Program
	reformed bool
}

func newDirectIndex() directIndex { return directIndex{present: &stretch{}, clock: -1} }

// cut begins a new stretch at pos, in block seq.
func (d *directIndex) cut(seq uint64, pos int64) {
	d.present.end, d.present.ended, d.present.counted = seq, true, d.counted()
	d.starts, d.present, d.from, d.clock, d.passed, d.unitAt = nil, &stretch{}, pos, -1, 0, 0
}

// sample counts the program clock on, and reports a jump.
func (d *directIndex) sample(p []byte) (jumped bool) {
	pcr, ok := programClock(p)
	if !ok {
		return false
	}
	last := d.clock
	d.clock = pcr
	if last < 0 {
		return false
	}
	delta := (pcr - last + pcrWrap) % pcrWrap
	if delta > pcrWrap/2 {
		delta -= pcrWrap
	}
	if delta > pcrAhead || delta < -pcrBack {
		return true
	}
	d.passed += delta
	return false
}

func programClock(p []byte) (int64, bool) {
	if p[1]&transportError != 0 || p[3]&0x20 == 0 || p[4] < 7 || p[5]&0x10 == 0 {
		return 0, false
	}
	return int64(p[6])<<25 | int64(p[7])<<17 | int64(p[8])<<9 | int64(p[9])<<1 | int64(p[10])>>7, true
}

// counted is the time the clock has counted in this stretch, which can last for
// days: a tick is not a whole number of nanoseconds.
func (d *directIndex) counted() time.Duration {
	return time.Duration(d.passed/pcrHz)*time.Second + time.Duration(d.passed%pcrHz)*time.Second/pcrHz
}

// add keeps a start that lies in the present stretch, but for one close behind
// another: in time, and in bytes for a stream that carries no clock. limit is the
// ring's, and now the time counted where it began.
func (d *directIndex) add(at start, pos int64, now time.Duration, came time.Time, limit int) {
	if pos < d.from {
		return
	}
	if n := len(d.starts); n > 0 && now-d.starts[n-1].at < directSpacing && pos-d.starts[n-1].pos < int64(limit/maxDirectStarts) {
		return
	}
	d.starts = append(d.starts, directStart{start: at, at: now, pos: pos, came: came})
	if len(d.starts) > maxDirectStarts {
		d.starts = slices.Delete(d.starts, 0, 1)
	}
}

// drop lets go of the starts before block first.
func (d *directIndex) drop(first uint64) {
	n := 0
	for n < len(d.starts) && d.starts[n].seq < first {
		n++
	}
	d.starts = append(d.starts[:0], d.starts[n:]...)
}

// pick is the newest start that is behind old, by its arrival where the stream has
// no clock, or else the oldest. None is older
// than most, by the clock or by when it came, nor further back than half the ring:
// the writer would soon lap its reader.
func (d *directIndex) pick(behind, most time.Duration, limit int) (directStart, bool) {
	now := d.counted()
	var best directStart
	found := false
	for i := len(d.starts) - 1; i >= 0; i-- {
		s := d.starts[i]
		if d.written-s.pos > int64(limit/2) || now-s.at > most || time.Since(s.came) > most {
			break
		}
		best, found = s, true
		age := now - s.at
		if d.passed == 0 {
			age = time.Since(s.came)
		}
		if age >= behind {
			break
		}
	}
	return best, found
}

// readDirect takes the packet at offset in block seq, just scanned, into the
// index. found is the start the scanner concluded there, if any.
func (r *Ring) readDirect(seq uint64, offset int, p []byte, at start, found bool) {
	d := &r.direct
	position := func(s start) (pos int64, came time.Time) {
		if s.seq == seq {
			return d.written + int64(s.offset), time.Now()
		}
		block := r.blocks[s.seq-r.first]
		return block.pos + int64(s.offset), block.came
	}
	held := func(s start) bool { return s.seq >= r.first }
	if found && held(at) {
		pos, came := position(at)
		d.add(at, pos, d.unitAt, came, r.limit) // the unit before the one that begins now
	}
	program := r.scanner.tables.Current
	other := program != d.program && program.Number != 0
	resized := r.scanner.resized
	if other && d.program.Number != 0 || resized {
		d.reformed = true
	}
	remapped := r.scanner.remapped
	r.scanner.remapped = false
	if r.scanner.resized = false; other {
		d.program = program
	}
	pcrPID := program.PCRPID
	jumped := pcrPID != 0 && uint16(p[1]&0x1f)<<8|uint16(p[2]) == pcrPID && d.sample(p)
	if r.scanner.unit && r.scanner.unitStart.seq == seq && r.scanner.unitStart.offset == offset {
		d.unitAt = d.counted()
	}
	switch unit := r.scanner.unitStart; {
	case resized && r.scanner.unit && held(unit):
		// The picture being read brought the change: the new stretch has it.
		pos, _ := position(unit)
		d.cut(unit.seq, pos)
	case resized, remapped, other, jumped:
		d.cut(seq, d.written+int64(offset))
	}
}

// DirectReader reads the stream as it came, from a start behind the newest
// picture, or as far back as this stretch of the stream is held, but never more
// than most. With no such start it waits for one. It ends with io.EOF where the
// stream breaks, when it is not the stream that accepts takes, when it has
// fallen behind by most, and once a picture was interlaced unless it takes those.
func (r *Ring) DirectReader(behind, most time.Duration, interlaced bool, accepts func(mpegts.Program, pictureFormat) bool) livetv.RingReader {
	return &directReader{ring: r, behind: behind, most: most, interlaced: interlaced, accepts: accepts, done: make(chan struct{})}
}

type directReader struct {
	ring         *Ring
	behind, most time.Duration
	interlaced   bool
	accepts      func(mpegts.Program, pictureFormat) bool
	done         chan struct{}
	close        sync.Once

	// Only Next, which one goroutine calls, touches these.
	stretch *stretch
	from    ringReader
	// begun is when it was given its first block, from startAt on the clock.
	begun   time.Time
	startAt time.Duration

	// lead is how far ahead of playing the player got (Lead).
	lead atomic.Int64
}

// leadSpan is how long after its beginning a reader's lead is measured: a source
// may still be sending what it had.
const leadSpan = 10 * time.Second

// noteLeadLocked measures the lead of a reader that has read all there is. The
// caller holds the ring's lock.
func (d *directReader) noteLeadLocked() {
	since := time.Since(d.begun)
	if since > leadSpan {
		return
	}
	given := d.ring.direct.counted() - d.startAt
	if lead := int64(given - since); lead > d.lead.Load() {
		d.lead.Store(lead)
	}
}

// Lead is how much more of the stream the player was given than it can have played
// since it began, at the most, over the first seconds.
func (d *directReader) Lead() time.Duration { return time.Duration(d.lead.Load()) }

func (d *directReader) Next(ctx context.Context) ([]byte, error) {
	r := d.ring
	for {
		// A reader far behind never waits below, so it is asked here too.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-d.done:
			return nil, io.EOF
		default:
		}
		r.mu.Lock()
		if r.closed || r.scanner.interlaced && !d.interlaced {
			r.mu.Unlock()
			return nil, io.EOF
		}
		if d.stretch == nil {
			if at, ok := r.direct.pick(d.behind, d.most, r.limit); ok {
				if !r.direct.reformed && !d.accepts(r.direct.program, r.scanner.format) {
					r.direct.reformed = true
				}
				if r.direct.reformed {
					r.mu.Unlock()
					return nil, io.EOF
				}
				d.stretch, d.from.ring = r.direct.present, r
				d.from.beginAtLocked(at.start)
				d.begun, d.startAt = time.Now(), at.at
			}
		}
		if d.stretch != nil {
			next := d.from.next
			switch block := d.from.firstBlock; {
			case block != nil:
				d.from.firstBlock = nil
				r.mu.Unlock()
				return block, nil
			case d.stretch.ended && next >= d.stretch.end, next < r.first:
				r.mu.Unlock()
				return nil, io.EOF
			case next < r.first+uint64(len(r.blocks)):
				held, now := r.blocks[next-r.first], r.direct.counted()
				if d.stretch.ended {
					now = d.stretch.counted
				}
				if time.Since(held.came) > d.most || now-held.at > d.most {
					r.mu.Unlock()
					return nil, io.EOF
				}
				block = held.data
				d.from.next++
				r.mu.Unlock()
				return block, nil
			case !d.stretch.ended:
				d.noteLeadLocked()
			}
		}
		wake := r.wake
		r.mu.Unlock()
		select {
		case <-wake:
		case <-d.done:
		case <-ctx.Done():
		}
	}
}

func (d *directReader) Close() { d.close.Do(func() { close(d.done) }) }

// fits reports whether the stream still is what was found when its source was
// dialed, for a player that takes interlaced pictures or one that does not.
func (r *Ring) fits(interlaced bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.direct.reformed && (interlaced || !r.scanner.interlaced)
}

// reformed reports that the stream is no longer what was found when its source
// was dialed.
func (r *Ring) reformed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.direct.reformed
}

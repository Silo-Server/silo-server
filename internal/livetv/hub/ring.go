package hub

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

var _ livetv.Ring = (*Ring)(nil)

// Ring is an ingest's bounded buffer of transport stream blocks: the feed
// writes, and each packager reads through a reader of its own. It holds at
// most its byte bound; a write past it drops the oldest blocks, whoever has
// not read them yet. So a slow or stalled reader never makes the writer or
// another reader wait: it is lapped, told so once (livetv.ErrRingLapped),
// and continues from the oldest block still held.
//
// A block is kept as written (the writer's bytes are copied once) and never
// changed afterwards, so a reader may keep what Next returns.
//
// A new reader begins where a decoder can: at the newest held IDR picture,
// H.265 random access picture, MPEG-2 sequence with an I picture or H.264
// recovery point, whichever is
// newest, read from the video stream itself (startScanner). With none held
// it waits for one, at most startWait, and then begins at the newest block.
// A program with no video begins at once at the write position.
//
// Newest of either kind, not an IDR first: a stream of open groups of
// pictures can carry an IDR once a minute and a recovery point every second,
// and a reader that went back to the IDR would replay up to the whole ring
// on every restart. A copied rendition needs IDR pictures, and a stream that
// has open groups of pictures is transcoded, not copied.
//
// A channel's start is the exception (OpeningReader): a source sends what it
// had at once when it is opened, and nobody has seen any of it.
type Ring struct {
	limit int
	// startWait bounds how long a new reader waits for a start point.
	startWait time.Duration

	mu     sync.Mutex
	blocks []ringBlock
	// first is the sequence number of blocks[0]; the next write is
	// first+len(blocks).
	first uint64
	bytes int
	// newest is the newest start held, of either kind (held is false when
	// none is): a reader begins only at the newest, so no older one is kept,
	// and what a start costs (its tables) is the same whatever the stream.
	newest start
	held   bool
	// opening is the first start since the source was dialed (opened is false
	// before there is one): with newest, the one other start that is kept.
	opening start
	opened  bool
	scanner *startScanner
	direct  directIndex
	closed  bool
	// wake is closed and replaced on every write and on Close: a reader
	// waiting for the next block selects on the one it read.
	wake chan struct{}
}

type ringBlock struct {
	data []byte
	// pos counts the bytes written before it.
	pos int64
	// came is when it was written, and at the program's clock behind it, as
	// directStart.at.
	came time.Time
	at   time.Duration
}

// StartWait is how long a new reader waits for a start point when the ring
// holds none: longer than a broadcast group of pictures, so a reader made
// before the next keyframe begins at it.
const StartWait = 5 * time.Second

// NewRing makes a ring of livetv.RingBytes.
func NewRing() livetv.Ring { return NewRingOf(livetv.RingBytes) }

// NewRingOf makes a ring that holds at most limit bytes (one block at least,
// whatever its size).
func NewRingOf(limit int) *Ring {
	return &Ring{limit: limit, startWait: StartWait, scanner: newStartScanner(), direct: newDirectIndex(), wake: make(chan struct{})}
}

// WriteBlocks stores p, a whole number of transport stream packets. It never
// waits for a reader.
func (r *Ring) WriteBlocks(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if len(p)%livetv.TSPacketBytes != 0 {
		return fmt.Errorf("%w: a block of %d bytes is not whole packets", livetv.ErrInvalid, len(p))
	}
	for i := 0; i < len(p); i += livetv.TSPacketBytes {
		if p[i] != tsSync {
			return fmt.Errorf("%w: a packet does not start on the sync byte", livetv.ErrInvalid)
		}
	}
	data := make([]byte, len(p))
	copy(data, p)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return io.ErrClosedPipe
	}
	seq := r.first + uint64(len(r.blocks))
	for i := 0; i < len(data); i += livetv.TSPacketBytes {
		at, found := r.scanner.packet(seq, i, data[i:i+livetv.TSPacketBytes])
		r.readDirect(seq, i, data[i:i+livetv.TSPacketBytes], at, found)
		if found {
			r.newest, r.held = at, true
			if !r.opened {
				r.opening, r.opened = at, true
			}
		}
		if r.scanner.changed {
			// A new program: a reader begins in it, not in the one before.
			r.scanner.changed, r.newest, r.held, r.opened = false, start{}, false, false
		}
	}
	r.blocks = append(r.blocks, ringBlock{data: data, pos: r.direct.written, came: time.Now(), at: r.direct.counted()})
	r.bytes += len(data)
	r.direct.written += int64(len(data))
	for r.bytes > r.limit && len(r.blocks) > 1 {
		r.bytes -= len(r.blocks[0].data)
		r.blocks[0] = ringBlock{}
		r.blocks = r.blocks[1:]
		r.first++
	}
	r.direct.drop(r.first)
	if r.held && r.newest.seq < r.first {
		r.newest, r.held = start{}, false
	}
	close(r.wake)
	r.wake = make(chan struct{})
	return nil
}

const tsSync = 0x47

// resetStart prevents a reader created after a redial from applying the
// previous connection's map to the new probe's plan. Existing readers
// continue to drain their blocks.
func (r *Ring) resetStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.newest, r.held, r.opened, r.scanner = start{}, false, false, newStartScanner()
	r.direct.cut(r.first+uint64(len(r.blocks)), r.direct.written)
	r.direct.program, r.direct.reformed = mpegts.Program{}, false
	// A direct reader that waits for a block ends with the stretch.
	close(r.wake)
	r.wake = make(chan struct{})
}

// startLocked is where a new reader begins now: the newest start held, of
// either kind, else the write position for a program with no video. ok is
// false when a reader should wait for a start.
func (r *Ring) startLocked() (start, bool) {
	switch {
	case r.held:
		return r.newest, true
	case r.scanner.audioOnly:
		return start{seq: r.first + uint64(len(r.blocks))}, true
	}
	return start{}, false
}

// beginAtLocked places a reader at a start: its first block is the start's
// program tables and the rest of the start's block from the access unit on.
func (rr *ringReader) beginAtLocked(at start) {
	r := rr.ring
	rr.next = at.seq
	if at.seq < r.first || at.seq >= r.first+uint64(len(r.blocks)) || (at.offset == 0 && len(at.head) == 0) {
		return
	}
	block := r.blocks[at.seq-r.first].data
	rr.firstBlock = append(append(make([]byte, 0, len(at.head)+len(block)-at.offset), at.head...), block[at.offset:]...)
	rr.next = at.seq + 1
}

// OpeningReader is Reader for a start: it begins at the first start the source
// gave when it was opened, also when that is still to come: a source sends what
// it had in one go, and a reader that is there first would otherwise begin at the
// newest of what came before it looked. Once that is no longer held it is Reader.
func (r *Ring) OpeningReader() livetv.RingReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	rr := &ringReader{ring: r, done: make(chan struct{}), opening: true}
	r.placeLocked(rr)
	return rr
}

// Reader begins where a decoder can (see Ring); with no start point held,
// its first Next waits for one, at most startWait, and then begins at the
// newest block.
func (r *Ring) Reader() livetv.RingReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readerLocked()
}

func (r *Ring) readerLocked() livetv.RingReader {
	rr := &ringReader{ring: r, done: make(chan struct{})}
	r.placeLocked(rr)
	return rr
}

// placeLocked puts a new reader where it begins, or has it wait for that.
func (r *Ring) placeLocked(rr *ringReader) {
	if at, ok := rr.startLocked(); ok {
		rr.beginAtLocked(at)
	} else if r.startWait <= 0 {
		rr.next = r.first + uint64(len(r.blocks))
	} else {
		rr.pending, rr.deadline = true, time.Now().Add(r.startWait)
	}
}

// startLocked is where this reader begins now: Ring.startLocked, but for one of
// a channel's start.
func (rr *ringReader) startLocked() (start, bool) {
	if r := rr.ring; rr.opening && r.opened && r.opening.seq >= r.first {
		return r.opening, true
	}
	return rr.ring.startLocked()
}

// Close ends every reader with io.EOF and refuses later writes.
func (r *Ring) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	r.blocks, r.newest, r.held, r.bytes, r.direct.starts = nil, start{}, false, 0, nil
	close(r.wake)
}

type ringReader struct {
	ring *Ring
	// done is closed by Close, which wakes a Next that waits.
	done chan struct{}

	mu   sync.Mutex
	next uint64
	// firstBlock, when set, is what the reader gives first: the program
	// tables and its start's access unit.
	firstBlock []byte
	// pending is a reader that has not chosen where it begins: it waits for
	// a start point until deadline.
	pending  bool
	deadline time.Time
	// opening is a reader of a channel's start (OpeningReader).
	opening bool
	closed  bool // guarded by ring.mu
}

// Next returns the reader's next block, waiting for one. A reader the
// writer has lapped gets livetv.ErrRingLapped once and then reads on from
// the oldest block held.
func (rr *ringReader) Next(ctx context.Context) ([]byte, error) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	r := rr.ring
	for {
		r.mu.Lock()
		if rr.closed || r.closed {
			r.mu.Unlock()
			return nil, io.EOF
		}
		rr.chooseLocked()
		if rr.pending {
			wake := r.wake
			r.mu.Unlock()
			wait := time.NewTimer(time.Until(rr.deadline))
			select {
			case <-wake:
			case <-wait.C:
			case <-rr.done:
			case <-ctx.Done():
				wait.Stop()
				return nil, ctx.Err()
			}
			wait.Stop()
			continue
		}
		if rr.next < r.first {
			rr.next, rr.firstBlock = r.first, nil
			r.mu.Unlock()
			return nil, livetv.ErrRingLapped
		}
		if block := rr.firstBlock; block != nil {
			rr.firstBlock = nil
			r.mu.Unlock()
			return block, nil
		}
		if i := rr.next - r.first; i < uint64(len(r.blocks)) {
			block := r.blocks[i].data
			rr.next++
			r.mu.Unlock()
			return block, nil
		}
		wake := r.wake
		r.mu.Unlock()
		select {
		case <-wake:
		case <-rr.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// chooseLocked decides where a pending reader begins, once a start point is
// held or its wait is over: then, at the newest block, and the decoder
// finds its own way in. The caller holds the ring's lock.
func (rr *ringReader) chooseLocked() {
	if !rr.pending {
		return
	}
	r := rr.ring
	if at, ok := rr.startLocked(); ok {
		rr.pending = false
		rr.beginAtLocked(at)
		return
	}
	if time.Now().Before(rr.deadline) {
		return
	}
	rr.next, rr.pending = r.first+uint64(len(r.blocks)), false
	if len(r.blocks) > 0 {
		rr.next--
	}
}

// Close ends this reader: a Next waiting for a block, and every later one,
// answers io.EOF.
func (rr *ringReader) Close() {
	rr.ring.mu.Lock()
	defer rr.ring.mu.Unlock()
	if !rr.closed {
		rr.closed = true
		close(rr.done)
	}
}

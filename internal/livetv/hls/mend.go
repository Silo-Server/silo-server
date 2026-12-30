package hls

import (
	"bytes"
	"math"
	"math/bits"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// A mender keeps an H.264 copy going where packets of its picture are missing.
//
// A picture that lacks some is replaced by one that shows the last whole picture again, at
// its own time (mpegts.RepeatH264). When no other refers to it, that is all. When others
// do, none of them can be shown right up to the next keyframe, and decoders fail at them,
// so they are replaced too. The picture stands still, the sound goes on, and so does the
// packager's run: a new one would leave out the sound as well, and a player that began
// just now has less in hand than that. The keyframe before stands in for one that is
// lost, since a segment has to begin with one.
//
// What it can't mend it passes on as it came, and the watcher finds the loss there
// (tsPicturesLost).
type mender struct {
	tables mpegts.Tables
	pid    uint16
	// counter is the last continuity counter that came, and sent the last that was passed
	// on, -1 for none. What is passed on counts shift further. With step set, the next
	// packet is counted that many after the last: one when what lies between was mended,
	// and more for the watcher to see that it was not.
	counter, sent, shift, step int
	stepped                    bool // the picture that the step is in has begun
	// last is what the last packet carried. One can be sent twice. ended is one that was
	// filled up, as the last of a picture is.
	last  []byte
	ended bool

	// held are the packets since the start of a picture, which is judged once the next
	// begins. damaged is one that lacks some.
	held, pes     []byte
	open, damaged bool
	since         time.Time // when it began to be held
	early         bool      // it is judged by its beginning
	passed        bool      // it went on already, and is only followed to its end
	leaveOut      bool      // what is still to come of the last one goes with it
	now           func() time.Time

	sequence mpegts.H264Sequence
	pictures map[uint32]mpegts.H264Picture
	// known is set while each reference picture since the last keyframe was counted, and
	// number is the last one's.
	known  bool
	number uint32
	// key is the last keyframe, keyAt when it was shown, and gap the longest there was
	// between two.
	key        []byte
	keyAt, gap int64
	// shownAt and decodedAt are the last picture's times. order is when the last reference
	// picture was shown by its own count, at orderAt, and each step of that takes tick.
	shownAt, decodedAt int64
	order              uint32
	orderAt            int64
	tick               float64
	every, shorter     int64 // the shortest time from one picture to the next that came twice
	// set is the parameter set that the last picture went by: a new one is not known to a
	// decoder before the picture that brings it.
	set, keySet uint32
	clock       int64 // the program's clock
	// steady is how many groups of pictures were numbered as they should be, and hidden how
	// many losses only the numbers told of.
	steady, hidden int
	// lacks is set by a loss until it is known what it cost, and still while pictures are
	// replaced.
	lacks, still bool

	// recent is which of the last pictures were damaged. A source that loses so many, or
	// counts its packets wrongly, is not mended any more.
	recent  uint64
	given   bool
	repairs int
}

// maxHeldFor is how long a picture is held. The sound that comes with it waits too, and
// the next picture can be long in coming: a channel can have one a second, or none for a
// while.
const maxHeldFor = 250 * time.Millisecond

// maxHeld is how many bytes are kept of a picture that went on already. No whole one is as
// large, and one that never ends is not mended.
const maxHeld = 8 << 20

// maxDamaged is how many of 64 pictures in a row may lack packets.
const maxDamaged = 32

// missedKeyframe is how much sooner than the longest gap a keyframe that is lost is
// taken to have been due: less than a picture.
const missedKeyframe = pcrHz / 100

// longestLoss is one that is not left to a new run.
const longestLoss = 5 * pcrHz

// shortestPicture is less than any there is: a time below it is a muxer's rounding.
const shortestPicture = pcrHz / 240

// maxFilled is how many pictures are put into a hole at most: five seconds of sixty.
const maxFilled = 300

// seenGap is how far the counter goes on where the watcher is to see a loss.
const seenGap = 5

// maxHidden is how many losses are believed that only the numbers tell of. A stream that
// has more numbers its pictures in a way of its own.
const maxHidden = 4

func newMender() *mender {
	m := &mender{now: time.Now}
	m.again()
	return m
}

// again has the mender begin with another reader, somewhere else in the stream.
func (m *mender) again() {
	*m = mender{counter: -1, sent: -1, pictures: map[uint32]mpegts.H264Picture{}, keyAt: -1, shownAt: -1, decodedAt: -1, orderAt: -1, clock: -1,
		now: m.now, held: m.held[:0], pes: m.pes, last: m.last[:0], given: m.given, repairs: m.repairs}
}

// pass takes a block of whole packets, and returns what goes on. A picture goes on once
// the next begins.
func (m *mender) pass(block []byte) []byte {
	if m.given && !m.open && m.shift == 0 {
		return block
	}
	size := len(block)
	if !m.passed {
		size += len(m.held)
	}
	out := make([]byte, 0, size)
	for off := 0; off+188 <= len(block); off += 188 {
		pkt := block[off : off+188]
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		start := payloadStart(pkt)
		if pkt[0] == tsSync && start < 188 && m.tables.Read(pid, pkt[1]&0x40 != 0, pkt, pkt[start:]) {
			video := m.tables.Current.Video
			if m.tables.Current.Number == 0 || video.Codec != codecH264 {
				video.PID = 0
			}
			if video.PID != m.pid {
				// Another picture stream, about which nothing is known.
				tables := m.tables
				out = m.flush(out)
				m.again()
				m.tables, m.pid = tables, video.PID
			}
		}
		if clock := clockOf(pkt); clock >= 0 && pid == m.tables.Current.PCRPID {
			// The pictures behind it have another clock too, and so can one that is held.
			if delta := clockDelta(m.clock, clock); m.clock >= 0 && (delta > pcrJumpMax || delta < -pcrBackTolerance) {
				m.jumped()
			}
			m.clock = clock
		}
		picture := m.pid != 0 && isOf(pkt, m.pid)
		if (picture || isOf(pkt, m.tables.Current.PCRPID)) && breaks(pkt) {
			// The clock can have packets of its own. What is held is of the stream before, if it
			// is whole.
			if m.ended || picture && pkt[1]&0x40 != 0 {
				out = m.flush(out)
			}
			m.jumped()
		}
		if picture && start < 188 {
			out = m.video(out, pkt)
		}
		switch {
		case m.open && m.passed:
			out = m.send(out, pkt)
			if isOf(pkt, m.pid) {
				m.held = append(m.held, pkt...)
			}
		case m.open:
			m.held = append(m.held, pkt...)
		case m.leaveOut && m.pid != 0:
			out = m.without(out, pkt)
		default:
			out = m.send(out, pkt)
		}
	}
	if m.open && !m.passed && m.now().Sub(m.since) > maxHeldFor {
		out = m.letGo(out)
	}
	if m.passed && len(m.held) > maxHeld {
		_, es := m.elementary(m.held)
		m.read(es, m.damaged) // the ones behind it can go by its parameter sets
		m.jumped()
		m.held, m.pes, m.open, m.passed, m.damaged = nil, nil, false, false, false
	}
	return out
}

// breaks reports a packet that says that another stream begins with it, or behind it.
func breaks(pkt []byte) bool { return pkt[3]&0x20 != 0 && pkt[4] > 0 && pkt[5]&0x80 != 0 }

// letGo passes on what there is of a picture, and what follows of it as it comes. A large
// keyframe takes that long on a channel that is sent evenly. It is still followed to its
// end. When something of it is lost after all, that can't be mended any more (video).
func (m *mender) letGo(out []byte) []byte {
	_, es := m.elementary(m.held)
	slice, ok := m.read(es, true)
	switch {
	case m.damaged:
		held, send := m.held, m.send
		if m.known {
			send = m.sendBroken
		}
		m.known, m.still, m.lacks = false, false, true
		m.held, m.open, m.damaged = m.held[:0], false, false
		return send(out, held)
	case m.known && m.lacks && ok && !slice.IDR:
		// When it is one of those that are replaced, what follows of it goes too.
		m.early = true
		out = m.flush(out)
		m.early, m.leaveOut = false, m.still
		return out
	case m.lacks && ok && slice.IDR:
		// All begins anew here. With a loss between two keyframes nobody knows how far apart
		// they are.
		m.step, m.lacks, m.still, m.keyAt = 1, false, false, -1
	case m.lacks && m.known:
		if m.now().Sub(m.since) <= 4*maxHeldFor {
			return out // nobody knows yet what it is
		}
		m.giveUp()
	}
	m.passed = true
	return m.send(out, m.held)
}

// clockOf is the program's clock in a packet, -1 for none.
func clockOf(pkt []byte) int64 {
	if pkt[0] != tsSync || pkt[1]&0x80 != 0 || pkt[3]&0x20 == 0 || pkt[4] < 7 || pkt[5]&0x10 == 0 {
		return -1
	}
	return int64(pkt[6])<<25 | int64(pkt[7])<<17 | int64(pkt[8])<<9 | int64(pkt[9])<<1 | int64(pkt[10]>>7)
}

func payloadStart(pkt []byte) int {
	switch {
	case pkt[3]&0x10 == 0:
		return 188
	case pkt[3]&0x20 != 0:
		return min(5+int(pkt[4]), 188)
	}
	return 4
}

// video looks at a packet of the picture before it is held.
func (m *mender) video(out, pkt []byte) []byte {
	counter := int(pkt[3] & 0xF)
	carries := pkt[payloadStart(pkt):]
	twice := counter == m.counter && bytes.Equal(carries, m.last)
	lost := m.counter >= 0 && !twice && counter != (m.counter+1)&0xF && !breaks(pkt)
	m.counter, m.last = counter, append(m.last[:0], carries...)
	begins, broken := pkt[1]&0x40 != 0, pkt[1]&0x80 != 0
	if twice || m.leaveOut && !begins {
		return out
	}
	m.leaveOut = false
	defer func() { m.ended = filled(pkt) }()
	if !begins && lost && m.open && m.ended && !m.damaged && m.known {
		// The one before is whole. This is of another, whose start is missing.
		if out = m.flush(out); m.known {
			m.lacks, m.leaveOut = true, true
			return out
		}
	}
	if !begins {
		m.damaged = m.damaged || lost || broken
		if m.damaged && m.passed {
			m.held, m.open, m.passed, m.damaged = m.held[:0], false, false, false
			m.lose() // the watcher is to see it right here
			return out
		}
		if (lost || broken) && !m.open {
			m.lose()
		}
		return out
	}
	whole := false
	if lost {
		// The end of the picture before is missing, or whole ones are, or none: a source put
		// together from segments may count anew at each. The pictures' numbers tell.
		m.damaged = m.damaged || !m.ended
		if !m.open {
			m.lose()
		}
		whole = m.open && !m.damaged
	}
	out = m.flush(out)
	if whole {
		m.lacks = m.known
	}
	m.open, m.damaged, m.since = true, broken, m.now()
	return out
}

// giveUp leaves the stream as it comes until the next keyframe. The watcher is to see
// what is missing.
func (m *mender) giveUp() {
	if !m.known {
		return
	}
	if m.lacks {
		m.step = seenGap
	}
	m.known, m.still = false, false
}

// lose is giveUp for a loss that can't be mended.
func (m *mender) lose() {
	m.lacks = true
	m.giveUp()
}

// flush judges the picture that is held.
func (m *mender) flush(out []byte) []byte {
	if !m.open {
		return out
	}
	held := m.held
	head, es := m.elementary(held)
	// A picture can say how long it is.
	damaged := m.damaged || len(head) > 0 && !m.early && isShort(head, es)
	passed := m.passed
	m.held, m.open, m.damaged, m.passed = m.held[:0], false, false, false
	if passed {
		if held = nil; damaged {
			m.lose()
			return out
		}
	}
	m.recent <<= 1
	if damaged {
		m.recent |= 1
	}
	if m.given = m.given || bits.OnesCount64(m.recent) > maxDamaged; m.given {
		m.giveUp()
		m.lacks = false
		return m.send(out, held)
	}
	if !damaged && !beginsUnit(es) {
		// It goes on with what the one before began: pictures come in pieces here.
		m.giveUp()
		return m.send(out, held)
	}
	if !damaged && !hasPicture(es) {
		return m.send(out, held) // nothing is shown of it
	}
	last, lastKnown := m.pictures[m.set]
	slice, ok := m.read(es, damaged)
	if ok && !damaged && !isOne(es, m.sequence) {
		// More pictures than one, or a piece of one: they are counted another way.
		if m.giveUp(); slice.IDR {
			m.lacks = false
		}
		return m.send(out, held)
	}
	at, decoded, set := pesTime(head), decodeTime(head), slice.Set
	took := clockDelta(m.decodedAt, decoded)
	if strange := m.decodedAt >= 0 && decoded >= 0 && (took <= 0 || took > longestLoss); strange && damaged {
		ok = false // so is its time
	} else if strange {
		// Another clock, or the source is somewhere else. The watcher finds both where this
		// picture begins, and begins one run for them.
		m.jumped()
	}
	if at >= 0 && (!damaged || ok && slice.First) {
		defer func() {
			if !damaged {
				m.timed(clockDelta(m.decodedAt, decoded))
			}
			m.shownAt, m.decodedAt, m.set = at, decoded, set
		}()
	}
	switch {
	case ok && slice.IDR && !damaged:
		if m.keyAt >= 0 && at >= 0 && (!m.lacks || m.gap == 0) {
			// With a loss between them there can have been another.
			if gap := clockDelta(m.keyAt, at); gap > 0 && gap <= maxKeyframeGap {
				m.gap = max(m.gap, gap)
			}
		}
		if m.lacks {
			m.step = 1 // what was lost before it is not missed any more
		}
		m.key, m.keyAt, m.keySet = withoutNotes(es), at, slice.Set
		if m.steady++; !m.known {
			m.steady = 0
		}
		m.known, m.number, m.lacks, m.still = !m.sequence.Gaps() && !slice.KeptForGood, 0, false, false
		m.order, m.orderAt = slice.Order, at
		return m.send(out, held)
	case !m.known:
		return m.send(out, held)
	case damaged && ok && slice.IDR && slice.First:
		set = m.keySet
		return m.standIn(out, held, head, at, true)
	case damaged && (!ok || !slice.First || at < 0):
		// Nobody knows any more which it was. Its place is seen to with the next (fill).
		m.lacks = true
		return m.without(out, held)
	case !ok:
		// Nothing can be said of it: the next keyframe begins anew.
		m.giveUp()
		return m.send(out, held)
	}
	next := m.sequence.Next(m.number)
	m.lacks = m.lacks || damaged
	if !passed && !m.lacks && slice.Number != next && m.steady > 0 && m.hidden < maxHidden && m.isHole(decoded) {
		// One loss in sixteen leaves the counter as it should be.
		m.hidden++
		m.lacks = true
	}
	if m.lacks && !m.still {
		if damaged && slice.Reference > 0 || m.keyMissed(at) || slice.Number != next || m.manyMissing(decoded) {
			m.still = true
			m.repairs++
		} else if !damaged {
			// Whatever is missing, no other refers to it.
			if lastKnown {
				out, _ = m.fill(out, head, last, at, decoded)
			}
			m.lacks, m.step = false, 1
		}
	}
	if !m.still && !damaged {
		if slice.Number != next {
			// It counts in a way of its own, or went on before what was missing showed.
			m.lacks = m.lacks || passed && m.isHole(decoded)
			m.giveUp()
		} else if slice.Reference > 0 {
			m.number = next
			m.count(slice.Order, at)
		}
		return m.send(out, held)
	}
	picture, known := m.pictures[slice.Set]
	if known = known && m.sequence.Has(picture); known && m.still && m.sequence.Orders() == 0 {
		// Two that no other refers to can't follow each other there.
		slice.Reference = max(slice.Reference, 1)
	}
	if ok = lastKnown; ok {
		out, ok = m.fill(out, head, last, at, decoded)
	}
	if !ok || !known {
		if m.giveUp(); damaged {
			return m.without(out, held)
		}
		return m.send(out, held)
	}
	if m.keyMissed(at) {
		set = m.keySet
		return m.standIn(out, held, head, at, false)
	}
	next = m.sequence.Next(m.number)
	if slice.Reference > 0 {
		m.number = next
		m.order, m.orderAt = slice.Order, at
	}
	var notes []byte
	if !damaged {
		notes = notesOf(es)
	}
	return m.replaced(out, held, head, slices.Concat(notes, mpegts.RepeatH264(m.sequence, picture, slice, next)))
}

// count takes when a reference picture is shown, by its own count and by its time.
func (m *mender) count(order uint32, at int64) {
	if orders := m.sequence.Orders(); orders > 0 && at >= 0 && m.orderAt >= 0 {
		steps, took := (int64(order)-int64(m.order)+orders)%orders, clockDelta(m.orderAt, at)
		if steps > 0 && steps < orders/2 && took > 0 {
			m.tick = float64(took) / float64(steps)
		}
	}
	m.order, m.orderAt = order, at
}

// fill puts a picture in each place where one is missing before this one. Browsers go by
// the time from one picture to the next: after a longer one than twice that they drop all
// up to the next keyframe, and the picture stops altogether. And a decoder can't tell how
// often the count of when pictures are shown began anew in a long hole. It reports false
// where it can't be done.
//
// Nobody knows when the missing ones were to be shown. Each is shown half a picture after
// it is decoded, when no other is.
func (m *mender) fill(out, head []byte, picture mpegts.H264Picture, at, decoded int64) ([]byte, bool) {
	orders := m.sequence.Orders()
	if at < 0 || m.decodedAt < 0 || m.every == 0 || orders > 0 && (m.orderAt < 0 || m.tick == 0) {
		return out, !m.still
	}
	due := int64(-1) // of a keyframe that is missing too
	if m.still && m.keyMissed(at) {
		due = (m.keyAt + m.gap) % pcrWrap
		if orders > 0 && int64(float64(clockDelta(due, at))/m.tick) >= orders/2-2 {
			return out, false // what follows counts from there
		}
	}
	took := clockDelta(m.decodedAt, decoded)
	missing := (took+m.every/2)/m.every - 1
	if missing > maxFilled {
		return out, false
	}
	if !m.still && orders > 0 && m.tick > float64(m.every)*3/4 {
		return out, true // it has no count to spare between two
	}
	for i := int64(1); i <= missing; i++ {
		decode := (m.decodedAt + took*i/(missing+1)) % pcrWrap
		show := (decode + m.every/2) % pcrWrap
		if orders == 0 {
			// Shown in the order they come.
			show = (decode + max(0, clockDelta(m.decodedAt, m.shownAt))) % pcrWrap
		}
		if due >= 0 && clockDelta(due, show) >= 0 {
			break // the keyframe that stands in is next
		}
		between := mpegts.H264Slice{Set: m.set}
		if orders > 0 {
			// Down, where the count has one step for a picture: the next one has the other.
			steps := int64(math.Floor(float64(clockDelta(m.orderAt, show))/m.tick + 0.25))
			between.Order = uint32(((int64(m.order)+steps)%orders + orders) % orders) //nolint:gosec // G115: below 1<<16
		}
		number := m.sequence.Next(m.number)
		if m.still {
			between.Reference = 1
			m.number, m.order, m.orderAt = number, between.Order, show
		}
		out = m.replaced(out, nil, timed(head, show, decode), mpegts.RepeatH264(m.sequence, picture, between, number))
	}
	return out, true
}

// manyMissing reports a hole in which so many pictures are missing that their numbers can
// have begun anew.
func (m *mender) manyMissing(decoded int64) bool {
	if m.decodedAt < 0 || decoded < 0 || m.every == 0 {
		return true
	}
	return clockDelta(m.decodedAt, decoded)/m.every >= m.sequence.Numbers()/2
}

// isHole reports that a picture is missing at least, by the time from one to the next.
func (m *mender) isHole(decoded int64) bool {
	return m.every > 0 && m.decodedAt >= 0 && decoded >= 0 && clockDelta(m.decodedAt, decoded) > m.every*3/2
}

func hasPicture(es []byte) bool {
	for unit := range units(es) {
		if kind := unit[0] & 0x1F; kind >= 1 && kind <= 5 {
			return true
		}
	}
	return false
}

// isOne reports that what a PES packet has is one picture, whole.
func isOne(es []byte, sequence mpegts.H264Sequence) bool {
	pictures := 0
	for unit := range units(es) {
		if kind := unit[0] & 0x1F; kind != 1 && kind != 5 {
			continue
		}
		slice, _ := mpegts.ParseH264Slice(unit, sequence, nil)
		if slice.First {
			pictures++
		}
		if pictures != 1 {
			return false
		}
	}
	return pictures == 1
}

// timed takes how long after the last picture one is decoded. A time that came once can be
// wrong.
func (m *mender) timed(took int64) {
	switch {
	case m.decodedAt < 0 || took < shortestPicture:
	case m.every == 0 || took == m.shorter && took < m.every:
		m.every = took
	case took < m.every:
		m.shorter = took
	}
}

// jumped has the mender begin anew behind a jump of the program's clock, for which the
// watcher begins a new run.
func (m *mender) jumped() {
	m.giveUp()
	m.stepped = m.step > 1
	m.shownAt, m.decodedAt, m.orderAt, m.keyAt = -1, -1, -1, -1
	m.every, m.shorter = 0, 0
}

// beginsUnit reports a PES packet that begins with a unit, as a picture does.
func beginsUnit(es []byte) bool {
	es = bytes.TrimLeft(es, "\x00")
	return len(es) > 0 && es[0] == 1
}

// keyMissed reports that a keyframe was due by a picture's time.
func (m *mender) keyMissed(at int64) bool {
	return m.gap > 0 && m.keyAt >= 0 && at >= 0 && clockDelta(m.keyAt, at) >= m.gap-missedKeyframe
}

// standIn puts the last keyframe in the place of a picture, ofKey when that is the one
// that is lost.
func (m *mender) standIn(out, held, head []byte, at int64, ofKey bool) []byte {
	if !m.still {
		m.repairs++
	}
	if !ofKey && at >= 0 {
		// It is put in the place of a picture behind it, and others that follow can be shown
		// before that one. A segment begins with it, no sooner than when it was due.
		decoded := decodeTime(head)
		due := (m.keyAt + m.gap) % pcrWrap
		if clockDelta(due, at) < 0 {
			due = at
		}
		if at = due; clockDelta(decoded, at) < 0 {
			at = decoded
		}
		head = timed(head, at, decoded)
	}
	m.lacks, m.still, m.number, m.keyAt = true, true, 0, at
	m.order, m.orderAt = 0, at
	// It brings its own parameter sets again.
	m.read(m.key, false)
	return m.replaced(out, held, head, m.key)
}

// read takes a picture's parameter sets and the start of its first slice. Those of a
// damaged one are not to be believed.
func (m *mender) read(es []byte, damaged bool) (slice mpegts.H264Slice, ok bool) {
	for unit := range units(es) {
		switch unit[0] & 0x1F {
		case 7:
			if damaged {
				continue
			}
			sequence, ok := mpegts.ParseH264Sequence(unit[1:])
			if !ok {
				m.known, m.still = false, false
				return slice, false
			}
			m.sequence = sequence
		case 8:
			if damaged {
				continue
			}
			if id, picture, ok := mpegts.ParseH264Picture(unit[1:]); ok {
				m.pictures[id] = picture
			} else {
				delete(m.pictures, id)
			}
		case 1, 5:
			if m.sequence == (mpegts.H264Sequence{}) {
				return slice, false
			}
			return mpegts.ParseH264Slice(unit, m.sequence, m.pictures)
		case 2, 3, 4:
			return slice, false
		}
	}
	return slice, false
}

// units are the units of a picture, from their headers on.
func units(es []byte) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		mark := []byte{0, 0, 1}
		_, rest, found := bytes.Cut(es, mark)
		for found {
			var unit []byte
			if unit, rest, found = bytes.Cut(rest, mark); len(unit) > 0 && !yield(unit) {
				return
			}
		}
	}
}

const suppliedNote = 6 // the unit type of SEI, which carries closed captions

// notesOf are a picture's SEI units, and the parameter sets it brings: others go by them.
func notesOf(es []byte) (out []byte) {
	for unit := range units(es) {
		if kind := unit[0] & 0x1F; kind == suppliedNote || kind == 7 || kind == 8 {
			out = append(append(out, 0, 0, 1), bytes.TrimRight(unit, "\x00")...)
		} else if kind >= 1 && kind <= 5 {
			break
		}
	}
	return out
}

// withoutNotes is a picture without them, and without its delimiter.
func withoutNotes(es []byte) (out []byte) {
	for unit := range units(es) {
		if kind := unit[0] & 0x1F; kind != suppliedNote && kind != 9 {
			out = append(append(out, 0, 0, 0, 1), unit...)
		}
	}
	return out
}

// elementary is elementary, until it is asked again.
func (m *mender) elementary(held []byte) (head, es []byte) {
	head, es = elementary(m.pes[:0], held, m.pid)
	m.pes = head[:0]
	return head, es
}

// elementary is the PES header of a picture's packets, and what it is the header of, put
// into pes.
func elementary(pes, held []byte, pid uint16) (head, es []byte) {
	counter := -1
	for off := 0; off < len(held); off += 188 {
		pkt := held[off : off+188]
		// One that is sent twice counts once.
		if start := payloadStart(pkt); isOf(pkt, pid) && start < 188 && int(pkt[3]&0xF) != counter {
			pes, counter = append(pes, pkt[start:]...), int(pkt[3]&0xF)
		}
	}
	if len(pes) < 9 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || 9+int(pes[8]) > len(pes) {
		return nil, nil
	}
	n := 9 + int(pes[8])
	return pes[:n], pes[n:]
}

// filled reports a packet with filling, which the last of a picture has: the next begins
// a packet of its own.
func filled(pkt []byte) bool {
	if pkt[3]&0x20 == 0 {
		return false
	}
	size := int(pkt[4])
	if size == 0 {
		return true
	}
	flags, used := pkt[5], 1
	for _, field := range []struct {
		flag byte
		size int
	}{{0x10, 6}, {0x08, 6}, {0x04, 1}} { // two clocks, and a countdown
		if flags&field.flag != 0 {
			used += field.size
		}
	}
	for _, flag := range []byte{0x02, 0x01} { // private data, and what else there may be
		if at := 5 + used; flags&flag != 0 && at < len(pkt) {
			used += 1 + int(pkt[at])
		}
	}
	return size > used
}

func isOf(pkt []byte, pid uint16) bool {
	return pkt[0] == tsSync && uint16(pkt[1]&0x1F)<<8|uint16(pkt[2]) == pid
}

// send passes packets on, those of the picture counted on from what was sent.
func (m *mender) send(out, packets []byte) []byte {
	from := len(out)
	out = append(out, packets...)
	for off := from; off < len(out); off += 188 {
		pkt := out[off : off+188]
		if m.pid == 0 || !isOf(pkt, m.pid) {
			continue
		}
		if payloadStart(pkt) < 188 {
			counter := int(pkt[3] & 0xF)
			if begins := pkt[1]&0x40 != 0; m.step > 1 && begins && !m.stepped {
				// The watcher excuses a gap where a picture begins with parameter sets.
				m.shift, m.stepped = m.sent+1-counter, true
			} else if m.step > 0 {
				if m.sent >= 0 {
					m.shift = m.sent + m.step - counter
				}
				m.step, m.stepped = 0, false
			}
			m.sent = (counter + m.shift) & 0xF
		}
		if m.sent >= 0 {
			pkt[3] = pkt[3]&0xF0 | byte(m.sent) //nolint:gosec // G115: four bits
		}
	}
	return out
}

// sendBroken passes on a picture that lacks packets, with one gap for the watcher to see.
// The one there is can be such that the counter says the same twice, as for a packet that
// is sent twice.
func (m *mender) sendBroken(out, held []byte) []byte {
	from, seen := len(out), 0
	out = append(out, held...)
	for off := from; off < len(out); off += 188 {
		pkt := out[off : off+188]
		if !isOf(pkt, m.pid) {
			continue
		}
		if payloadStart(pkt) < 188 {
			next := m.sent + 1
			if seen++; seen == 2 {
				next += 4
			}
			m.sent = next & 0xF
		}
		pkt[3] = pkt[3]&0xF0 | byte(max(m.sent, 0)) //nolint:gosec // G115: four bits
	}
	m.shift, m.step, m.stepped = m.sent-m.counter, 0, false
	if seen < 2 {
		m.step = seenGap
	}
	return out
}

// without passes on what is held but for the picture: the rest, and the program's clock.
func (m *mender) without(out, held []byte) []byte {
	for off := 0; off < len(held); off += 188 {
		pkt := held[off : off+188]
		if !isOf(pkt, m.pid) {
			out = append(out, pkt...)
			continue
		}
		// The clock, and that it jumps.
		if pkt[1]&0x80 != 0 || pkt[3]&0x20 == 0 || pkt[4] < 1 || pkt[5]&0x90 == 0 || pkt[5]&0x10 != 0 && pkt[4] < 7 {
			continue
		}
		at := len(out)
		out = append(out, pkt...)
		clock := out[at:]
		clock[1] &^= 0x40
		clock[3] = 0x20 | byte(max(m.sent, 0)) //nolint:gosec // G115: four bits
		clock[4], clock[5] = 183, pkt[5]&0x90
		from := 6
		if pkt[5]&0x10 != 0 {
			from = 12
		}
		for i := from; i < 188; i++ {
			clock[i] = 0xFF
		}
	}
	return out
}

// replaced puts another picture in the place of the one that is held.
func (m *mender) replaced(out, held, head, picture []byte) []byte {
	out = m.without(out, held)
	pes := slices.Concat(head, []byte{0, 0, 0, 1, 9, 0xF0}, picture)
	pes[4], pes[5] = 0, 0 // as long as it is
	for first := true; len(pes) > 0; first = false {
		at := len(out)
		out = append(out, make([]byte, 188)...)
		pkt := out[at:]
		m.sent = (m.sent + 1) & 0xF
		pkt[0], pkt[1], pkt[2], pkt[3] = tsSync, byte(m.pid>>8), byte(m.pid), 0x10|byte(m.sent) //nolint:gosec // G115: 13 bits of a PID, and four
		if first {
			pkt[1] |= 0x40
		}
		room := min(184, len(pes))
		if pad := 184 - room; pad > 0 {
			pkt[3] |= 0x20
			pkt[4] = byte(pad - 1)
			for i := 6; i < 4+pad; i++ {
				pkt[i] = 0xFF
			}
		}
		copy(pkt[188-room:], pes)
		pes = pes[room:]
	}
	m.step = 1
	return out
}

// isShort reports a picture that lacks some of what its PES header says it has.
func isShort(head, es []byte) bool {
	says := int(head[4])<<8 | int(head[5])
	return says > 0 && len(head)-6+len(es) < says
}

func decodeTime(head []byte) int64 {
	if len(head) >= 19 && head[7]&0xC0 == 0xC0 {
		return pesTime(slices.Concat(head[:9], head[14:19]))
	}
	return pesTime(head)
}

// timed is a PES header with other times.
func timed(head []byte, show, decode int64) []byte {
	head = append(slices.Clone(head[:9]), make([]byte, 10)...)
	head[7], head[8] = 0xC0, 10
	for i, at := range []int64{show, decode} {
		b := head[9+5*i:]
		b[0] = byte(3-2*i)<<4 | byte(at>>29)&0x0E | 1 //nolint:gosec // G115: only the low 33 bits of the time count
		b[1], b[2] = byte(at>>22), byte(at>>14)|1     //nolint:gosec // G115: as above
		b[3], b[4] = byte(at>>7), byte(at<<1)|1       //nolint:gosec // G115: as above
	}
	return head
}

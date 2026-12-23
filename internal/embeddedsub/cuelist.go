package embeddedsub

import (
	"encoding/binary"
	"iter"
	"time"
)

// CueList is a track's cues, packed: the process keeps the indexes of the
// files it is serving (Cache), and a file's subtitle tracks together can have
// tens of thousands of cues. Each is stored as varint differences from the
// one before, about a third of a Cue's 32 bytes. A read unpacks the one track
// it reads.
type CueList struct {
	n int
	// unit divides every time and duration: a container's are whole ticks.
	unit time.Duration
	data []byte
}

// maxPackedCue is the most bytes one cue can take packed.
const maxPackedCue = 4 * binary.MaxVarintLen64

// packCuesWithin packs cues, keeping their order. It claims the packed size
// from b, which may be nil, before allocating it.
func packCuesWithin(cues []Cue, b *budget) (CueList, error) {
	if len(cues) == 0 {
		return CueList{}, nil
	}
	unit := time.Duration(0)
	for _, c := range cues {
		unit = gcd(gcd(unit, c.Time), c.Duration)
	}
	l := CueList{n: len(cues), unit: max(unit, 1)}
	var one [maxPackedCue]byte
	var prev Cue
	size := 0
	for _, c := range cues {
		size += len(l.appendCue(one[:0], prev, c))
		prev = c
	}
	if b != nil {
		if err := b.take(size); err != nil {
			return CueList{}, err
		}
	}
	l.data = make([]byte, 0, size)
	prev = Cue{}
	for _, c := range cues {
		l.data = l.appendCue(l.data, prev, c)
		prev = c
	}
	return l, nil
}

// appendCue appends c to buf as its difference from prev.
func (l CueList) appendCue(buf []byte, prev, c Cue) []byte {
	buf = binary.AppendVarint(buf, c.ClusterPosition-prev.ClusterPosition)
	buf = binary.AppendUvarint(buf, uint64(c.RelativePosition+1)) //nolint:gosec // G115: round-trips through All
	buf = binary.AppendVarint(buf, int64((c.Time-prev.Time)/l.unit))
	return binary.AppendUvarint(buf, uint64(c.Duration/l.unit)) //nolint:gosec // G115: round-trips through All
}

// gcd is the greatest common divisor of a and b, never negative; gcd(0, b)
// is b's magnitude.
func gcd(a, b time.Duration) time.Duration {
	for b != 0 {
		a, b = b, a%b
	}
	return max(a, -a)
}

// Len returns the number of cues.
func (l CueList) Len() int { return l.n }

// All returns the cues in a new slice, in file order.
func (l CueList) All() []Cue {
	cues := make([]Cue, 0, l.n)
	for c := range l.each() {
		cues = append(cues, c)
	}
	return cues
}

// each yields the cues in file order without unpacking the list.
func (l CueList) each() iter.Seq[Cue] {
	return func(yield func(Cue) bool) {
		data := l.data
		next := func(v int64, n int) int64 {
			data = data[n:]
			return v
		}
		unext := func(v uint64, n int) int64 {
			data = data[n:]
			return int64(v) //nolint:gosec // G115: appendCue stored an int64
		}
		var c Cue
		for range l.n {
			c.ClusterPosition += next(binary.Varint(data))
			c.RelativePosition = unext(binary.Uvarint(data)) - 1
			c.Time += time.Duration(next(binary.Varint(data))) * l.unit
			c.Duration = time.Duration(unext(binary.Uvarint(data))) * l.unit
			if !yield(c) {
				return
			}
		}
	}
}

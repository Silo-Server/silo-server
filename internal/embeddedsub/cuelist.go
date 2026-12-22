package embeddedsub

import (
	"encoding/binary"
	"slices"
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

// packCues packs cues, keeping their order.
func packCues(cues []Cue) CueList {
	if len(cues) == 0 {
		return CueList{}
	}
	unit := time.Duration(0)
	for _, c := range cues {
		unit = gcd(gcd(unit, c.Time), c.Duration)
	}
	unit = max(unit, 1)
	var buf []byte
	var prev Cue
	for _, c := range cues {
		buf = binary.AppendVarint(buf, c.ClusterPosition-prev.ClusterPosition)
		buf = binary.AppendUvarint(buf, uint64(c.RelativePosition+1)) //nolint:gosec // G115: round-trips through All
		buf = binary.AppendVarint(buf, int64((c.Time-prev.Time)/unit))
		buf = binary.AppendUvarint(buf, uint64(c.Duration/unit)) //nolint:gosec // G115: round-trips through All
		prev = c
	}
	return CueList{n: len(cues), unit: unit, data: slices.Clip(slices.Clone(buf))}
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
	cues := make([]Cue, l.n)
	data := l.data
	next := func(v int64, n int) int64 {
		data = data[n:]
		return v
	}
	unext := func(v uint64, n int) int64 {
		data = data[n:]
		return int64(v) //nolint:gosec // G115: packCues stored an int64
	}
	var prev Cue
	for i := range cues {
		prev.ClusterPosition += next(binary.Varint(data))
		prev.RelativePosition = unext(binary.Uvarint(data)) - 1
		prev.Time += time.Duration(next(binary.Varint(data))) * l.unit
		prev.Duration = time.Duration(unext(binary.Uvarint(data))) * l.unit
		cues[i] = prev
	}
	return cues
}

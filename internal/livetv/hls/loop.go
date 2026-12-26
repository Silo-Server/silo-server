package hls

import "math"

// A source that answers with a short clip played in a loop, instead of the
// channel, is what a provider or a box in between often sends an account
// that has expired or is at its connection limit. Its clock goes back by
// about the clip's length each time round.
//
// The loop watch only explains. It ends nothing: a stream that plays goes
// on playing, whatever it shows. When a rendition fails by its own rules
// (its packager restarted too often, or a start never became ready) the
// watch is asked whether what it saw looks like a clip in a loop, and the
// failure then says so (livetv.ErrRepeatingClip). A wrong yes costs a hint
// on a stream that failed anyway, so the question is a generous one: two
// jumps back of about the same size, each between loopMinClip and
// loopMaxClip. An ad break, a slate or a clock reset seen twice looks like
// one too; it ends nothing unless the stream fails.
const (
	loopMinClip = 1.0   // seconds
	loopMaxClip = 120.0 // seconds
	// loopTolerance covers where the clock is read either side of a seam:
	// real streams read it as seldom as every 0.73 s (tswatch.go), so a
	// jump back falls short of the clip by anything up to twice that.
	loopTolerance = 1.5 // seconds
	// loopKept is how many of the latest jumps back are kept.
	loopKept = 8
)

// loopWatch keeps a rendition's latest jumps of the clock back, in seconds.
type loopWatch struct {
	backs []float64
}

// saw takes a jump of the clock. A flag with no clock sample either side
// says nothing on its own: the seam is measured across it (carried).
func (l *loopWatch) saw(j clockJump) {
	if j.from < 0 || j.to < 0 {
		return
	}
	// Signed, across the clock's wrap: a small step back is small.
	back := -float64(clockDelta(j.from, j.to)) / pcrHz
	if back < loopMinClip || back > loopMaxClip {
		return
	}
	l.backs = append(l.backs, back)
	if len(l.backs) > loopKept {
		l.backs = l.backs[len(l.backs)-loopKept:]
	}
}

// clip says whether the jumps seen look like a clip in a loop, and the
// clip's length when they do.
func (l *loopWatch) clip() (float64, bool) {
	for i := len(l.backs) - 1; i > 0; i-- {
		for k := i - 1; k >= 0; k-- {
			if math.Abs(l.backs[i]-l.backs[k]) <= loopTolerance {
				return math.Max(l.backs[i], l.backs[k]), true
			}
		}
	}
	return 0, false
}

package hls

import (
	"math"
	"time"
)

// How evenly a channel arrives decides how far behind the newest segment a
// player must start. A source that sends its stream in bursts leaves the
// playlist as it is between two of them: a player closer to its end than
// the longest such gap runs dry before the next. Three target durations, a
// player's own choice, is six seconds for most channels here, and sources
// ten seconds between bursts are common.
//
// So the packager measures. The lead is the media taken in less the time
// that took. It rises with a burst and falls while nothing comes, and the
// most it has fallen from any point is the most a player that began there
// needed. holdBack makes a start position of it.
//
// A start cannot know this, and a player that starts with less than it needs
// runs dry. So the hub remembers what was measured for a channel, and the next
// rendition of it takes that for its own from the first segment on.
const (
	// arrivalsKept is how far back arrivals count.
	arrivalsKept = 5 * time.Minute
	// arrivalsSettle is how long a run is measured before its lead counts
	// for nothing: until then the burst a source opens with may be followed
	// by a gap as long as the burst, and a player starts behind all of it.
	arrivalsSettle = 20 * time.Second
	// holdSlack is how much further than a player's own choice a start
	// position must be to be worth saying, in seconds, and how much less it
	// must have become to be said anew: a playlist's tags should hold still.
	holdSlack = 1
	holdDrop  = 4
	// maxCushionWait is how old a rendition may get waiting for more to begin
	// on. A gap of twenty seconds is not worth twenty before the picture.
	maxCushionWait = 8 * time.Second
)

// maxHoldGap bounds the gap a start position makes room for, in seconds: a
// source that stops for longer is failing, not uneven.
var maxHoldGap = 20.0

// arrivals are when a run's segments came. A new run measures afresh, and so
// does one that rode through an outage: that is not how the source sends.
// The start position measured before stands until the new one has settled.
type arrivals struct {
	// known is the gap measured for the channel before, 0 when none was.
	known float64
	began time.Time
	media float64 // seconds taken in
	marks []arrival
}

// arrival is the lead just before segments were taken in and just after.
type arrival struct {
	at            time.Time
	before, after float64
}

func (a *arrivals) took(seconds float64, now time.Time) {
	if a.began.IsZero() {
		a.began = now
	}
	before := a.media - now.Sub(a.began).Seconds()
	a.media += seconds
	a.marks = append(a.marks, arrival{at: now, before: before, after: before + seconds})
	drop := 0
	for now.Sub(a.marks[drop].at) > arrivalsKept {
		drop++
	}
	a.marks = append(a.marks[:0], a.marks[drop:]...)
}

// settled reports whether the run has been measured for arrivalsSettle.
func (a *arrivals) settled(now time.Time) bool { return a.lasted(now) >= arrivalsSettle }

// lasted is how long the run has been measured: not at all before its first segment came.
func (a *arrivals) lasted(now time.Time) time.Duration {
	if a.began.IsZero() {
		return 0
	}
	return now.Sub(a.began)
}

// peak is the most the lead has been, in seconds.
func (a *arrivals) peak() float64 {
	var peak float64
	for _, m := range a.marks {
		peak = max(peak, m.after)
	}
	return peak
}

// gap is the most the lead fell, in seconds, or is taken to: what is known of
// the channel, and what it opened with until the run has settled.
func (a *arrivals) gap() float64 {
	most := max(a.measured(), a.known)
	if n := len(a.marks); n > 0 && !a.settled(a.marks[n-1].at) {
		most = max(most, a.peak())
	}
	return min(most, maxHoldGap)
}

// cushioned reports whether a player that starts now, at the run's first
// segment, lasts the gap known of the channel. A run that opened with as much
// as the gap does at once. After less, each second it waits is one more, and a
// target more is for the player to learn of the next segment.
func (a *arrivals) cushioned(target int, now time.Time) bool {
	peak := a.peak()
	if holdBack(a.known, target) == 0 || peak >= a.known {
		return true
	}
	return a.lasted(now) >= seconds(a.known-peak+float64(target))
}

// measured is the most the lead fell in this run, in seconds.
func (a *arrivals) measured() float64 {
	var peak, most float64
	for i, m := range a.marks {
		if i == 0 || m.after > peak {
			if i > 0 {
				most = max(most, peak-m.before)
			}
			peak = m.after
			continue
		}
		most = max(most, peak-m.before)
	}
	return most
}

// falls is how often the lead fell by least seconds or more, each time from
// about where it had been: how often a player would have had to last that long.
// A source that sends in bursts does it again and again, and one that had a bad
// moment once.
func (a *arrivals) falls(least float64) int {
	var peak float64
	n, down := 0, false
	for i, m := range a.marks {
		if i > 0 && !down && peak-m.before >= least {
			n, down = n+1, true
		}
		peak = max(peak, m.after)
		if down && peak-m.after < least/2 {
			down = false
		}
	}
	return n
}

// holdBack is how far from the end of a playlist of target seconds a player
// should start on a source with this gap, in whole seconds: far enough to
// last the gap, and two targets more for it to learn of the next segment
// and fetch it. It is 0 when a player's own three targets do.
func holdBack(gap float64, target int) int {
	hold := gap + 2*float64(target)
	if hold <= float64(3*target+holdSlack) {
		return 0
	}
	return int(math.Ceil(hold))
}

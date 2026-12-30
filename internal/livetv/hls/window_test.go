//go:build unix

package hls

import (
	"math"
	"testing"
	"testing/synctest"
	"time"
)

// A long target gets a window that holds three of them, as a live playlist
// must (RFC 8216, 6.2.2), and a short one the usual live edge.
func TestALiveWindowHoldsThreeTargetDurations(t *testing.T) {
	segs := make([]segment, 40)
	for i := range segs {
		segs[i] = segment{seq: int64(i + 1), duration: 9}
	}
	if got := durationOf(windowOf(segs, 0, 9)); got < 27*time.Second {
		t.Fatalf("a window of %s for a 9 s target", got)
	}
	for i := range segs {
		segs[i].duration = 4
	}
	if got := durationOf(windowOf(segs, 0, 4)); got != liveEdge {
		t.Fatalf("a window of %s for a 4 s target", got)
	}
}

// The widest keyframe gap is that of the recent gaps: one wide gap long ago
// does not hold every later epoch's target up. Room is rounded up: with no
// gap shorter than the cut, a copy segment is one gap; with shorter ones,
// up to a cut more.
func TestKeyframeGapsAreRecentAndRoomIsRoundedUp(t *testing.T) {
	var k keyframeGaps
	k.add([]float64{2, 4.49, 2})
	if got := k.room(); got != 5 {
		t.Fatalf("room %d for gaps of 2 to 4.49 s", got)
	}
	k.add([]float64{1})
	if got := k.room(); got != 7 {
		t.Fatalf("room %d for gaps of 1 to 4.49 s", got)
	}
	k.add([]float64{26})
	for range recentKeyframeGaps {
		k.add([]float64{2})
	}
	if k.uneven() || k.room() != 2 {
		t.Fatalf("after a run of even gaps: uneven %t, room %d", k.uneven(), k.room())
	}
}

// A channel known to leave gaps is ready once a player lasts the longest of
// them from the first segment on, and gives it that far back to start. Every
// other channel is ready with its first segments, whatever comes next.
func TestAStartWaitsForWhatAnUnevenChannelNeeds(t *testing.T) {
	for _, c := range []struct {
		name   string
		known  float64
		opened int     // segments of two seconds that come at once
		next   float64 // when five more do; 0 for never
		ready  float64
		start  time.Duration
	}{
		{"nothing known", 0, 3, 0, 0, 6 * time.Second},
		{"known to be even", 2, 3, 0, 0, 6 * time.Second},
		{"opened with as much as the gap", 10, 5, 0, 0, 10 * time.Second},
		{"opened with less", 10, 4, 0, 4, 8 * time.Second},
		{"the next burst makes it up", 16, 5, 3, 3, 20 * time.Second},
		{"a gap too long to wait for", 20, 3, 0, 8, 6 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				from := time.Now()
				e := &epochState{runDir: &runDir{number: 1}, target: 2, arrivals: arrivals{known: c.known}}
				r := &rendition{began: from, cur: e, ready: make(chan struct{}), opened: make(chan struct{})}
				arrive(e, from, batch{0, c.opened})
				for {
					r.readyLocked(e)
					select {
					case <-r.Ready():
						if at := time.Since(from).Seconds(); math.Abs(at-c.ready) > 0.11 {
							t.Errorf("ready after %.1f s, want %.1f", at, c.ready)
						}
						if _, start := e.view(time.Minute); start != c.start {
							t.Errorf("a player is to start %v back, want %v", start, c.start)
						}
						return
					case <-time.After(100 * time.Millisecond):
					}
					if at := time.Since(from).Seconds(); c.next > 0 && math.Abs(at-c.next) < 0.05 {
						arrive(e, from, batch{at, 5})
					} else if at > 30 {
						t.Fatal("never ready")
					}
				}
			})
		})
	}
}

// What a rendition measured is told once it has run for a while: the longest
// gap of an uneven channel, and little of an even one, also when that opened
// with a burst.
func TestARenditionTellsTheGapItMeasured(t *testing.T) {
	for _, c := range []struct {
		name  string
		gap   float64 // between bursts
		count int     // segments in one
		want  time.Duration
		falls int
	}{
		{"even", 2, 1, 2 * time.Second, 0},
		{"bursts", 8, 4, 8 * time.Second, 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				from := time.Now()
				e := &epochState{runDir: &runDir{number: 1}, target: 2}
				r := &rendition{cur: e}
				arrive(e, from, batch{0, 5})
				for _, b := range every(c.gap, c.count, c.gap, 60) {
					time.Sleep(seconds(c.gap)) //nolint:forbidigo // the bubble's clock, which the bursts come by
					arrive(e, from, b)
					r.tookSegmentsLocked(e, nil)
					if got := r.Stats().Gap; b.at < arrivalsSettle.Seconds() && got != 0 {
						t.Errorf("a gap of %v after %.0f s", got, b.at)
					}
				}
				if got := r.Stats().Gap; got != c.want {
					t.Errorf("a gap of %v, want %v", got, c.want)
				}
				if got := r.Stats().GapFalls; got != c.falls {
					t.Errorf("seen %d times, want %d", got, c.falls)
				}
			})
		})
	}
}

// Segments of six seconds come six seconds apart from a channel that is sent
// evenly too. Only one that is sent in bursts is uneven, and is known as such at
// its next start.
func TestLongSegmentsOfAnEvenChannelAreNoGap(t *testing.T) {
	const parts = 24 // of a quarter of a second in a segment
	for _, c := range []struct {
		name  string
		apart time.Duration // between the parts of a segment
		least time.Duration
		most  time.Duration
		falls int
	}{
		{"sent evenly", 250 * time.Millisecond, 0, time.Second, 0},
		{"sent a segment at a time", 0, 5 * time.Second, 7 * time.Second, 13},
		{"sent in shorter bursts than count between segments", 90 * time.Millisecond, 5 * time.Second, 7 * time.Second, 13},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				from := time.Now()
				e := &epochState{runDir: &runDir{number: 1}, target: 6, cut: &cutter{}}
				r := &rendition{cur: e}
				for n := range 14 {
					for range parts {
						time.Sleep(c.apart) //nolint:forbidigo // the bubble's clock, which the parts come by
						e.cut.came.took(0.25, time.Now())
					}
					e.take([]segment{{seq: int64(n + 1), duration: 6}}, time.Now())
					r.tookSegmentsLocked(e, nil)
					time.Sleep(6*time.Second - parts*c.apart) //nolint:forbidigo // the bubble's clock
				}
				if got := r.Stats(); got.Gap < c.least || got.Gap > c.most || got.GapFalls != c.falls {
					t.Errorf("a gap of %v seen %d times, over %v", got.Gap, got.GapFalls, time.Since(from))
				}
			})
		})
	}
}

// A channel sent in bursts of four seconds is no uneven one, and a hole in it is a
// gap that was seen once, not with every burst.
func TestAHoleBetweenShortBurstsIsSeenOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &epochState{runDir: &runDir{number: 1}, target: 2, cut: &cutter{}}
		r := &rendition{cur: e}
		for burst := range 20 {
			for n := range 2 {
				for range 8 {
					e.cut.came.took(0.25, time.Now())
				}
				e.take([]segment{{seq: int64(2*burst + n + 1), duration: 2}}, time.Now())
			}
			r.tookSegmentsLocked(e, nil)
			time.Sleep(4 * time.Second) //nolint:forbidigo // the bubble's clock, which the bursts come by
			if burst == 10 {
				time.Sleep(12 * time.Second) //nolint:forbidigo // the hole
			}
		}
		if got := r.Stats(); got.GapFalls != 1 || got.Gap < 10*time.Second {
			t.Errorf("a gap of %v seen %d times", got.Gap, got.GapFalls)
		}
	})
}

// One hole in an otherwise even channel is a long gap seen once, however much
// comes at once behind it.
func TestAHoleIsAGapSeenOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		from := time.Now()
		e := &epochState{runDir: &runDir{number: 1}, target: 2}
		r := &rendition{cur: e}
		for at := 0; at < 90; at += 2 {
			switch {
			case at >= 40 && at < 50:
			case at == 50:
				arrive(e, from, batch{float64(at), 6})
			default:
				arrive(e, from, batch{float64(at), 1})
			}
			r.tookSegmentsLocked(e, nil)
			time.Sleep(2 * time.Second) //nolint:forbidigo // the bubble's clock
		}
		if got := r.Stats(); got.GapFalls != 1 || got.Gap < 10*time.Second {
			t.Errorf("a gap of %v seen %d times", got.Gap, got.GapFalls)
		}
	})
}

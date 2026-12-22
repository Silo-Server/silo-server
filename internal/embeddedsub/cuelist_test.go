package embeddedsub

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
	"unsafe"
)

// filmCues is a subtitle track shaped like a two-hour film's: a cue every
// few seconds in millisecond ticks, clusters a few megabytes apart.
func filmCues(n int) []Cue {
	rnd := rand.New(rand.NewPCG(1, 2))
	cues := make([]Cue, n)
	var at time.Duration
	var cluster int64
	for i := range cues {
		at += time.Duration(800+rnd.IntN(7000)) * time.Millisecond
		if rnd.IntN(3) > 0 {
			cluster += 1<<20 + rnd.Int64N(8<<20)
		}
		cues[i] = Cue{Time: at, ClusterPosition: cluster, RelativePosition: rnd.Int64N(5 << 20), Duration: time.Duration(500+rnd.IntN(5000)) * time.Millisecond}
	}
	return cues
}

// packCues packs cues without a budget.
func packCues(cues []Cue) CueList {
	l, _ := packCuesWithin(cues, nil)
	return l
}

func TestCueListRoundTrip(t *testing.T) {
	for name, cues := range map[string][]Cue{
		"film": filmCues(1500),
		"no relative positions or durations": {
			{Time: 0, ClusterPosition: 40, RelativePosition: -1}, {Time: 0, ClusterPosition: 40, RelativePosition: -1}},
		"times out of order and off any tick": {
			{Time: 1_000_000_001, ClusterPosition: 10}, {Time: 7, ClusterPosition: 20, Duration: 3}, {Time: 1 << 60, ClusterPosition: math.MaxInt64, RelativePosition: math.MaxInt64 - 1, Duration: math.MaxInt64}},
	} {
		if got := packCues(cues).All(); !slices.Equal(got, cues) {
			t.Errorf("%s: unpacked %v, want %v", name, got[:min(len(got), 3)], cues[:min(len(cues), 3)])
		}
	}
	if l := packCues(nil); l.Len() != 0 || len(l.All()) != 0 {
		t.Errorf("no cues packed to %+v", l)
	}
}

func BenchmarkCueListAll(b *testing.B) {
	cues := filmCues(1500)
	l := packCues(cues)
	b.ReportAllocs()
	for b.Loop() {
		l.All()
	}
	b.ReportMetric(float64(len(l.data))/float64(l.Len()), "packed-B/cue")
	b.ReportMetric(float64(unsafe.Sizeof(Cue{})), "Cue-B/cue")
}

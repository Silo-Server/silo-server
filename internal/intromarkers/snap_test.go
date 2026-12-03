package intromarkers

import (
	"context"
	"math"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestFrameDeltasDropsSharedTimes(t *testing.T) {
	frames := []mediasample.FrameStats{
		{Seconds: 2.0, YAvg: 10, SatAvg: 4},
		{Seconds: 2.0, YAvg: 10, SatAvg: 4},
		{Seconds: 2.5, YAvg: 40, SatAvg: 10},
	}
	deltas := frameDeltas(frames)
	if len(deltas) != 1 {
		t.Fatalf("deltas = %+v, want one", deltas)
	}
	want := 30.0 + 3.0
	if math.Abs(deltas[0].Delta-want) > 0.001 || deltas[0].Seconds != 2.5 {
		t.Fatalf("delta = %+v, want 2.5 s with %.1f", deltas[0], want)
	}
}

func TestFrameDeltasSortsSamples(t *testing.T) {
	frames := []mediasample.FrameStats{
		{Seconds: 10, YAvg: 100},
		{Seconds: 5, YAvg: 10},
	}
	deltas := frameDeltas(frames)
	if len(deltas) != 1 || deltas[0].Seconds != 10 {
		t.Fatalf("deltas = %+v, want the later sample", deltas)
	}
}

func TestSingleCut(t *testing.T) {
	one := []frameDelta{{Seconds: 60, Delta: 40}, {Seconds: 90, Delta: 5}}
	if at, ok := singleCut(one, 61, 6); !ok || at != 60 {
		t.Fatalf("snap = %v %v, want 60", at, ok)
	}
	if _, ok := singleCut(one, 75, 6); ok {
		t.Fatal("no cut in reach must not snap")
	}
	if _, ok := singleCut([]frameDelta{{Seconds: 100, Delta: 5}}, 100, 6); ok {
		t.Fatal("a change below the gate is not a cut")
	}
	two := []frameDelta{{Seconds: 58, Delta: 40}, {Seconds: 63, Delta: 50}}
	if _, ok := singleCut(two, 60, 6); ok {
		t.Fatal("two cuts in reach do not say which one the edge is on")
	}
	// Two samples of one cut are one cut.
	if at, ok := singleCut([]frameDelta{{Seconds: 60, Delta: 40}, {Seconds: 60.2, Delta: 44}}, 61, 6); !ok || at < 59.9 {
		t.Fatalf("snap = %v %v, want the one cut at 60", at, ok)
	}
}

func TestSnapToChapter(t *testing.T) {
	chapters := []models.MediaChapter{
		{Title: "", StartSeconds: 0, EndSeconds: 60},
		{Title: "Opening", StartSeconds: 200, EndSeconds: 240},
		{Title: "Part 1", StartSeconds: 500, EndSeconds: 900},
	}
	cases := []struct {
		name  string
		value float64
		named func(string) bool
		want  float64
	}{
		{name: "near unnamed edge", value: 58.5, named: isIntroChapterTitle, want: 60},
		{name: "outside the bare reach", value: 55, named: isIntroChapterTitle, want: 55},
		{name: "inside the named reach", value: 206, named: isIntroChapterTitle, want: 200},
		{name: "outside the named reach", value: 190, named: isIntroChapterTitle, want: 190},
		{name: "no predicate keeps the bare reach", value: 206, named: nil, want: 206},
	}
	for _, test := range cases {
		if got := snapToChapter(test.value, chapters, test.named); got != test.want {
			t.Errorf("%s: snapToChapter(%v) = %v, want %v", test.name, test.value, got, test.want)
		}
	}
}

func TestSnapSampleTimesCoversBothEdges(t *testing.T) {
	times := snapSampleTimes(60, 120)
	if len(times) < 20 {
		t.Fatalf("times = %d, want samples around both edges", len(times))
	}
	if times[0] != 57 || times[len(times)-1] != 123 {
		t.Fatalf("range = %v..%v, want 57..123", times[0], times[len(times)-1])
	}
	for i := 1; i < len(times); i++ {
		if times[i] <= times[i-1] {
			t.Fatalf("times are not ascending at %d: %v", i, times[i-1:i+1])
		}
	}
}

type stubFrameSampler struct {
	frames []mediasample.FrameStats
	err    error
	asked  []float64
}

func (s *stubFrameSampler) SampleFrames(_ context.Context, _ Candidate, times []float64) ([]mediasample.FrameStats, error) {
	s.asked = times
	return s.frames, s.err
}

func TestSnapIntroEdgesMovesOntoTheCut(t *testing.T) {
	sampler := &stubFrameSampler{frames: []mediasample.FrameStats{
		{Seconds: 57, YAvg: 20},
		{Seconds: 60, YAvg: 90},
		{Seconds: 110, YAvg: 90},
		{Seconds: 112, YAvg: 25},
	}}
	analyzer := &Analyzer{frameSampler: sampler}
	candidate := Candidate{CodecVideo: "h264"}
	segment := Segment{Start: 58, End: 110}

	got := analyzer.snapIntroEdges(context.Background(), candidate, segment)
	if len(sampler.asked) == 0 {
		t.Fatal("the sampler was not used")
	}
	if math.Abs(got.Start-60) > 0.001 || math.Abs(got.End-112) > 0.001 {
		t.Fatalf("segment = %+v, want 60..112", got)
	}
}

func TestSnapIntroEdgesKeepsAZeroStart(t *testing.T) {
	sampler := &stubFrameSampler{frames: []mediasample.FrameStats{
		{Seconds: 40, YAvg: 20},
		{Seconds: 42, YAvg: 80},
	}}
	analyzer := &Analyzer{frameSampler: sampler}
	got := analyzer.snapIntroEdges(context.Background(), Candidate{CodecVideo: "h264"},
		Segment{Start: 0, End: 44})
	if got.Start != 0 {
		t.Fatalf("start = %v, want 0", got.Start)
	}
	if math.Abs(got.End-42) > 0.001 {
		t.Fatalf("end = %v, want 42", got.End)
	}
}

func TestSnapIntroEdgesWithoutVideoKeepsTheSegment(t *testing.T) {
	sampler := &stubFrameSampler{}
	analyzer := &Analyzer{frameSampler: sampler}
	segment := Segment{Start: 10, End: 60}
	if got := analyzer.snapIntroEdges(context.Background(), Candidate{}, segment); got != segment {
		t.Fatalf("segment = %+v, want it unchanged", got)
	}
	if len(sampler.asked) != 0 {
		t.Fatal("a file without video must not be sampled")
	}
}

func TestSnapCreditsStartUsesTailFrames(t *testing.T) {
	analyzer := &Analyzer{}
	frames := []mediasample.FrameStats{
		{Seconds: 1300, YAvg: 60},
		{Seconds: 1310, YAvg: 12},
	}
	segment := Segment{Start: 1308, End: 1360}
	got := analyzer.snapCreditsStart(Candidate{DurationSeconds: 1361}, segment, frames)

	if math.Abs(got.Start-1310) > 0.001 {
		t.Fatalf("start = %v, want 1310", got.Start)
	}
}

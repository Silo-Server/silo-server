package playback

import (
	"context"
	"testing"
	"time"
)

// A read stuck on a dead mount ignores its context. It must neither hold the
// starts that wait on it nor let more than a few pile up.
func TestPlannedCopySecondsGivesUpOnAStalledRead(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	plan := &copySegmentPlan{durations: []float64{6, 4}}
	stalled := func(context.Context, TranscodeOpts) (*copySegmentPlan, error) {
		started <- struct{}{}
		<-release
		return plan, nil
	}
	read := func(n int) {
		opts := TranscodeOpts{InputPath: t.Name(), TotalDuration: float64(n)}
		if got := plannedCopySeconds(t.Context(), opts, time.Millisecond, stalled); got != 0 {
			t.Fatalf("a read that never answered planned %v seconds", got)
		}
	}
	for n := range maxPlannedCopyReads {
		read(n)
		<-started
	}
	// Every slot is taken, so this one is refused instead of reading.
	opts := TranscodeOpts{InputPath: t.Name() + "/refused"}
	refused := func(context.Context, TranscodeOpts) (*copySegmentPlan, error) {
		t.Error("a read ran past the limit")
		return plan, nil
	}
	if got := plannedCopySeconds(t.Context(), opts, time.Minute, refused); got != 0 {
		t.Fatalf("a refused read planned %v seconds", got)
	}

	close(release)
	// A slot comes free once a stalled read ends.
	plannedCopySlots <- struct{}{}
	<-plannedCopySlots
	ready := func(context.Context, TranscodeOpts) (*copySegmentPlan, error) { return plan, nil }
	if got := plannedCopySeconds(t.Context(), TranscodeOpts{InputPath: t.Name() + "/ready"}, time.Minute, ready); got != 10 {
		t.Fatalf("planned %v seconds after the stalled reads ended, want 10", got)
	}
}

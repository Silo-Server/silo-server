package playback

import (
	"context"
	"testing"
	"time"
)

// A read stuck on a dead mount ignores its context. It must neither hold the
// starts that wait on it nor let more than a few pile up.
func TestCopyPlannableGivesUpOnAStalledRead(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 2*maxCopyPlannableReads)
	stalled := func(context.Context, TranscodeOpts) (*copySegmentPlan, error) {
		started <- struct{}{}
		<-release
		return &copySegmentPlan{}, nil
	}
	for i := range 2 * maxCopyPlannableReads {
		opts := TranscodeOpts{InputPath: t.Name(), TotalDuration: float64(i)}
		if copyPlannable(t.Context(), opts, 5*time.Millisecond, stalled) {
			t.Fatal("a read that never answered counted as a plan")
		}
	}
	if got := len(started); got != maxCopyPlannableReads {
		t.Fatalf("%d reads stalled, want at most %d", got, maxCopyPlannableReads)
	}
	close(release)
	// A slot comes free once a stalled read ends.
	copyPlannableSlots <- struct{}{}
	<-copyPlannableSlots
	ready := func(context.Context, TranscodeOpts) (*copySegmentPlan, error) { return &copySegmentPlan{}, nil }
	if !copyPlannable(t.Context(), TranscodeOpts{InputPath: t.Name() + "/ready"}, 5*time.Second, ready) {
		t.Fatal("no read ran after the stalled ones ended")
	}
}

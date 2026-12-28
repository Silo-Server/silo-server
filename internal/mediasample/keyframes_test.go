package mediasample

import (
	"context"
	"testing"
)

// TestSheetKeyframesStopsWaiting blocks a lookup, as stalled storage
// would: a canceled run goes on without keyframes at once, and the lookup
// sees its context end.
func TestSheetKeyframesStopsWaiting(t *testing.T) {
	entered, exited := make(chan struct{}), make(chan struct{})
	previous := lookupKeyframes
	lookupKeyframes = func(ctx context.Context, _ string) []float64 {
		defer close(exited)
		close(entered)
		<-ctx.Done()
		return []float64{0}
	}
	t.Cleanup(func() { lookupKeyframes = previous })
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-entered
		cancel()
	}()
	if got := sheetKeyframes(ctx, sheetsRequest([]float64{5}, 1, 1)); got != nil {
		t.Fatalf("keyframes %v, want none", got)
	}
	<-exited
}

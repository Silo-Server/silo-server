package pace

import (
	"testing"
	"testing/synctest"
	"time"
)

// Some loops are the fallback for a missed event, such as a revoked node key or
// a stricter policy, and promise to catch up within one interval. Spreading
// them out must not delay the first run past it.
func TestTickerFirstTickComesWithinTheInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = time.Minute
		firsts := map[time.Duration]bool{}
		for range 20 {
			start := time.Now()
			ticker := NewTicker(interval)
			first := <-ticker.C
			if wait := first.Sub(start); wait > interval {
				t.Errorf("first tick after %v, want at most %v", wait, interval)
			} else {
				firsts[wait] = true
			}
			if wait := (<-ticker.C).Sub(first); wait != interval {
				t.Errorf("second tick %v after the first, want %v", wait, interval)
			}
			ticker.Stop()
			select {
			case <-ticker.C:
				t.Error("a stopped ticker ticked")
			case <-time.After(3 * interval):
			}
		}
		if len(firsts) != 20 {
			t.Errorf("20 loops start at %d different moments", len(firsts))
		}
	})
}

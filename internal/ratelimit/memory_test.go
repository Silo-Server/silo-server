package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent requests on one key must not be allowed past the burst, even
// while the key's rate is changing.
func TestMemoryLimiterConcurrentRequestsStayWithinBurst(t *testing.T) {
	ml := NewMemoryLimiter()
	t.Cleanup(ml.Close)

	limit := Rate{RequestsPerSecond: 10, RequestsPerMinute: 600, Burst: 10}
	changed := limit
	changed.RequestsPerMinute = 1200
	now := time.Unix(1_800_000_000, 0)

	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 100 {
		requested := limit
		if i%2 == 1 {
			requested = changed
		}
		wg.Go(func() {
			<-start
			if ml.allowAt("client", requested, now).Allowed {
				allowed.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != int64(limit.Burst) {
		t.Fatalf("allowed %d concurrent requests, want the burst of %d", got, limit.Burst)
	}
}

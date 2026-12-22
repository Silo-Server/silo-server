package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestMemoryLimiterRetryAfterCoversEmptyMinuteBucket(t *testing.T) {
	ml := NewMemoryLimiter()
	t.Cleanup(ml.Close)

	limit := Rate{RequestsPerSecond: 1, RequestsPerMinute: 2, Burst: 2}
	now := time.Unix(1_800_000_000, 0)

	for i := range 2 {
		if res := ml.allowAt("client", limit, now); !res.Allowed {
			t.Fatalf("request %d refused, want allowed", i+1)
		}
	}

	// Both buckets are now empty. Refuse a few retries at the same instant to
	// show a refused request takes no tokens.
	var refused AllowResult
	for range 3 {
		refused = ml.allowAt("client", limit, now)
		if refused.Allowed {
			t.Fatal("request allowed with both buckets empty")
		}
	}
	if refused.RetryAfter < 30*time.Second {
		t.Fatalf("retry after = %s, want at least the minute bucket's 30s", refused.RetryAfter)
	}
	if res := ml.allowAt("client", limit, now.Add(refused.RetryAfter)); !res.Allowed {
		t.Fatalf("request after retry after refused again with retry after %s", res.RetryAfter)
	}

	// X-RateLimit-Reset carries whole seconds; a client waiting for it from
	// mid-second must get through too.
	ml.Clear()
	now = now.Add(400 * time.Millisecond)
	for range 3 {
		refused = ml.allowAt("client", limit, now)
	}
	if refused.Allowed {
		t.Fatal("request allowed with both buckets empty")
	}
	reset := time.Unix(refused.ResetAt.Unix(), 0)
	if reset.Before(now.Add(refused.RetryAfter)) {
		t.Fatalf("reset at %s is before %s", reset, now.Add(refused.RetryAfter))
	}
	if res := ml.allowAt("client", limit, reset); !res.Allowed {
		t.Fatalf("request at reset refused again with retry after %s", res.RetryAfter)
	}
}

func TestMemoryLimiterRetryAfterSaturatesForTinyMinuteRate(t *testing.T) {
	ml := NewMemoryLimiter()
	t.Cleanup(ml.Close)

	// A minute bucket this slow needs longer than a Duration can hold.
	limit := Rate{RequestsPerSecond: 1, RequestsPerMinute: 1e-12, Burst: 1}
	now := time.Unix(1_800_000_000, 0).Add(400 * time.Millisecond)

	if res := ml.allowAt("client", limit, now); !res.Allowed {
		t.Fatal("first request refused, want allowed")
	}
	refused := ml.allowAt("client", limit, now)
	if refused.Allowed {
		t.Fatal("second request allowed, want refused")
	}
	if refused.RetryAfter != rate.InfDuration {
		t.Fatalf("retry after = %s, want rate.InfDuration", refused.RetryAfter)
	}
	if refused.ResetAt.Before(now) {
		t.Fatalf("reset at %s is before now %s", refused.ResetAt, now)
	}
}

// Refusals that overlap on one key must not take tokens. Reserve-and-cancel
// did: CancelAt returns only what no later reservation has counted on, so each
// overlap left the bucket a token lower and stretched the wait past the rate.
func TestMemoryLimiterConcurrentRefusalsTakeNoTokens(t *testing.T) {
	ml := NewMemoryLimiter()
	t.Cleanup(ml.Close)

	limit := Rate{RequestsPerSecond: 1, RequestsPerMinute: 1000, Burst: 1}
	now := time.Unix(1_800_000_000, 0)

	if res := ml.allowAt("client", limit, now); !res.Allowed {
		t.Fatal("first request refused, want allowed")
	}

	const workers = 200
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			for range 5 {
				if res := ml.allowAt("client", limit, now); res.Allowed {
					t.Error("request allowed with the per-second bucket empty")
				}
			}
		})
	}
	close(start)
	wg.Wait()

	refused := ml.allowAt("client", limit, now)
	if refused.Allowed {
		t.Fatal("request allowed with the per-second bucket empty")
	}
	if refused.RetryAfter != time.Second {
		t.Fatalf("retry after = %s, want 1s: refused requests took tokens", refused.RetryAfter)
	}
	if res := ml.allowAt("client", limit, now.Add(time.Second)); !res.Allowed {
		t.Fatalf("request after 1s refused with retry after %s", res.RetryAfter)
	}
}

// A key whose rate changes while it is in use, such as an API key moved to
// another tier, gets the new limits at once and never a fresh burst.
func TestMemoryLimiterAppliesChangedRate(t *testing.T) {
	tests := []struct {
		name       string
		low, high  Rate
		lowBurst   int // requests a full bucket allows at once at low
		highRefill int // requests one second adds at high
	}{
		{
			name:     "second bucket",
			low:      Rate{RequestsPerSecond: 20, RequestsPerMinute: 1200, Burst: 20},
			high:     Rate{RequestsPerSecond: 100, RequestsPerMinute: 6000, Burst: 100},
			lowBurst: 20, highRefill: 100,
		},
		{
			name:     "minute bucket",
			low:      Rate{RequestsPerSecond: 100, RequestsPerMinute: 60, Burst: 100},
			high:     Rate{RequestsPerSecond: 100, RequestsPerMinute: 600, Burst: 100},
			lowBurst: 60, highRefill: 10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ml := NewMemoryLimiter()
			t.Cleanup(ml.Close)
			now := time.Unix(1_800_000_000, 0)
			drain := func(key string, limit Rate) (allowed int) {
				for ml.allowAt(key, limit, now).Allowed {
					allowed++
				}
				return allowed
			}

			if got := drain("raised", tt.low); got != tt.lowBurst {
				t.Fatalf("allowed %d requests at the low rate, want %d", got, tt.lowBurst)
			}
			for range 3 {
				if got := drain("raised", tt.high) + drain("raised", tt.low); got != 0 {
					t.Fatalf("changing the rate of an empty key allowed %d requests, want 0", got)
				}
			}
			drain("raised", tt.high)
			now = now.Add(time.Second)
			if got := drain("raised", tt.high); got != tt.highRefill {
				t.Fatalf("raised key allowed %d requests after a second, want %d", got, tt.highRefill)
			}

			if !ml.allowAt("lowered", tt.high, now).Allowed {
				t.Fatal("first request refused, want allowed")
			}
			if got := drain("lowered", tt.low); got != tt.lowBurst {
				t.Fatalf("lowered key allowed %d requests, want %d", got, tt.lowBurst)
			}
		})
	}
}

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

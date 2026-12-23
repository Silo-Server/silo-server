package ratelimit

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestMemoryAttemptLimiter(p AttemptPolicy) (*AttemptLimiter, *fakeClock) {
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	return &AttemptLimiter{policy: p, backend: newMemoryAttempts(clock.Now)}, clock
}

func reserveN(t *testing.T, l *AttemptLimiter, key string, n int) {
	t.Helper()
	for i := range n {
		if _, ok := l.Reserve(context.Background(), key); !ok {
			t.Fatalf("attempt %d refused, want allowed", i+1)
		}
	}
}

func TestAttemptLimiterLocksAfterMaxAttempts(t *testing.T) {
	l, clock := newTestMemoryAttemptLimiter(ProfilePINPolicy)
	ctx := context.Background()
	reserveN(t, l, "k", 5)

	clock.Advance(10 * time.Second)
	retry, ok := l.Reserve(ctx, "k")
	if ok {
		t.Fatal("sixth attempt allowed, want locked")
	}
	if retry != 5*time.Minute-10*time.Second {
		t.Fatalf("retryAfter = %v, want the full lockout less the elapsed 10s", retry)
	}
	// Locked attempts are not counted, so the lockout does not extend.
	if retry2, _ := l.Reserve(ctx, "k"); retry2 != retry {
		t.Fatalf("retryAfter moved to %v while locked, want %v", retry2, retry)
	}

	clock.Advance(retry)
	if _, ok := l.Reserve(ctx, "k"); !ok {
		t.Fatal("attempt after the lockout refused")
	}
}

// ReserveAttempt counts each distinct attempt once per window in either
// store: copies of one attempt spend one until the window's free repeats run
// out, every distinct attempt spends one, a locked key refuses repeats too,
// and a reset or a new window forgets which attempts it counted.
func TestAttemptLimiterCountsEachAttemptOnce(t *testing.T) {
	policy := AttemptPolicy{MaxAttempts: 3, Window: time.Minute, MaxRepeats: 4}
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	memory, clock := newTestMemoryAttemptLimiter(policy)

	for label, tc := range map[string]struct {
		l       *AttemptLimiter
		advance func(time.Duration)
		// stored lists the keys that hold the window's attempt IDs and
		// repeats, where the store shows them.
		stored []string
	}{
		"memory": {memory, clock.Advance, nil},
		"redis":  {NewRedisAttemptLimiter(client, policy), mr.FastForward, []string{redisAttemptSeenKey("k"), redisAttemptRepeatsKey("k")}},
	} {
		t.Run(label, func(t *testing.T) {
			ctx := context.Background()
			reserve := func(attempt string, want bool) {
				t.Helper()
				if _, ok := tc.l.ReserveAttempt(ctx, "k", attempt); ok != want {
					t.Fatalf("attempt %q allowed = %v, want %v", attempt, ok, want)
				}
			}
			// Each phase spends exactly the budget, so a repeat that was
			// counted, or a forgotten attempt that was not, moves the lock.
			lockWith := func(attempts ...string) {
				t.Helper()
				for _, attempt := range attempts {
					reserve(attempt, true)
				}
				reserve("next", false)
			}

			// One attempt and its four free repeats.
			for range 1 + policy.MaxRepeats {
				reserve("a", true)
			}
			// They expire with their window rather than outliving it.
			for _, key := range tc.stored {
				if ttl := mr.TTL(key); ttl <= 0 || ttl > policy.Window {
					t.Fatalf("%s expires in %v, want within the %v window", key, ttl, policy.Window)
				}
			}
			// The free repeats are used up, so this repeat counts.
			lockWith("a", "b")
			reserve("a", false)

			tc.l.Reset(ctx, "k")
			lockWith("a", "d", "e")

			tc.advance(policy.Window)
			lockWith("a", "a", "f", "g")

			// Redis reports zero milliseconds in the last fraction of a
			// millisecond. The first repeat must still expire with the key.
			if len(tc.stored) > 0 {
				tc.l.Reset(ctx, "k")
				reserve("a", true)
				tc.advance(policy.Window - time.Microsecond)
				reserve("a", true)
				tc.advance(time.Microsecond)
				if mr.Exists(redisAttemptRepeatsKey("k")) {
					t.Fatal("repeat count outlived its window")
				}
			}
		})
	}
}

// failingAttempts is a backend whose every call fails with err.
type failingAttempts struct{ err error }

func (f failingAttempts) isLocked(context.Context, string, AttemptPolicy) (bool, time.Duration, error) {
	return false, 0, f.err
}

func (f failingAttempts) reserve(context.Context, string, string, AttemptPolicy) (bool, time.Duration, error) {
	return false, 0, f.err
}

func (f failingAttempts) reset(context.Context, string) error { return f.err }

func (f failingAttempts) locked(context.Context, string, AttemptPolicy) (bool, time.Duration, error) {
	return false, 0, f.err
}

func TestAttemptLimiterCanceledRequestIsRefused(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := &AttemptLimiter{policy: ProfilePINPolicy, backend: failingAttempts{err: ctx.Err()}}
	if _, ok := l.Reserve(ctx, "k"); ok {
		t.Fatal("Reserve allowed a canceled request, want it refused so the guess is not uncounted")
	}
}

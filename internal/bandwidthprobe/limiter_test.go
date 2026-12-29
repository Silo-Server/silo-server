package bandwidthprobe

import (
	"testing"
	"time"
)

func TestBandwidthProbeLimiterBoundsBytesPerWindow(t *testing.T) {
	limiter := NewLimiter()
	now := time.Unix(1_000_000, 0)
	const size = 100_000_000
	for i := range bandwidthProbeWindowBytes / size {
		ok, window, _ := limiter.Acquire(1, size, "", now)
		if !ok {
			t.Fatalf("refused probe %d inside the budget", i)
		}
		limiter.Release(1, 0, "", window, now)
	}
	ok, _, wait := limiter.Acquire(1, size, "", now.Add(time.Minute))
	if ok {
		t.Fatal("admitted a probe past the byte budget")
	}
	if wait != bandwidthProbeWindow-time.Minute {
		t.Fatalf("retry after %v, want the rest of the window", wait)
	}
	if ok, _, _ := limiter.Acquire(1, size, "", now.Add(bandwidthProbeWindow)); !ok {
		t.Fatal("a new window did not restore the budget")
	}
}

func TestParallelProbeSharesOneSlotAndRefundsOnlyUnsentBytes(t *testing.T) {
	l := NewLimiter()
	now := time.Unix(1_000_000, 0)
	const size = MaxSize / groupWidth
	// The same ID on another account cannot join this group.
	for _, user := range []int{1, 2, 3, 4} {
		if ok, _, _ := l.Acquire(user, size, "group", now); !ok {
			t.Fatal("first request refused")
		}
	}
	for range 3 {
		if ok, _, _ := l.Acquire(1, size, "group", now); !ok {
			t.Fatal("join refused on full node")
		}
	}
	l.Release(1, 1, "group", now, now)
	if ok, _, _ := l.Acquire(1, size, "group", now); ok {
		t.Fatal("fifth request replaced a finished member")
	}
	if ok, _, _ := l.Acquire(5, 1, "", now); ok {
		t.Fatal("freed a slot with active members")
	}
	for range 3 {
		l.Release(1, 0, "group", now, now)
	}
	if ok, _, _ := l.Acquire(1, MaxSize, "", now); !ok {
		t.Fatal("full group charged more than once")
	}
	l.Release(1, 0, "", now, now)
	if ok, _, _ := l.Acquire(1, 2, "", now); ok {
		t.Fatal("exceeded byte window")
	}
	if ok, _, _ := l.Acquire(1, 1, "", now); !ok {
		t.Fatal("missing partial refund")
	}
	l.Release(2, 0, "group", now, now)
	if got := l.accounts[2].windowBytes; got != size {
		t.Fatalf("incomplete group charged %d", got)
	}
}

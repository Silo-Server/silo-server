package metadata

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestArtworkPipelineByteBudgetCapsConcurrentLargeFetches(t *testing.T) {
	t.Parallel()

	budget := newArtworkPipelineByteBudget(2) // 40 MiB cap, 8 fetch slots
	if budget.limit != artworkPipelineMinBudget {
		t.Fatalf("limit for concurrency=2 = %d, want %d", budget.limit, artworkPipelineMinBudget)
	}

	const (
		jobs      = 8
		largeSize = 20 << 20
		webpSize  = 512 << 10
	)
	var (
		peakUsed atomic.Int64
		wg       sync.WaitGroup
		errs     = make(chan error, jobs)
	)
	recordPeak := func() {
		budget.mu.Lock()
		used := budget.used
		budget.mu.Unlock()
		for {
			cur := peakUsed.Load()
			if used <= cur || peakUsed.CompareAndSwap(cur, used) {
				break
			}
		}
	}

	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := budget.acquireLease(t.Context())
			if err != nil {
				errs <- err
				return
			}
			defer lease.release()
			recordPeak()
			if err := lease.ensureCapacity(t.Context(), largeSize); err != nil {
				errs <- err
				return
			}
			recordPeak()
			lease.finishFetch(largeSize)
			recordPeak()
			// Simulate encode replacing 20 MiB raw input with 512 KiB WebP output.
			lease.adjustNonBlocking(webpSize)
			recordPeak()
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := peakUsed.Load(); got > budget.limit {
		t.Fatalf("peak reserved bytes = %d, exceeded budget limit %d", got, budget.limit)
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.used != 0 {
		t.Fatalf("leaked reserved bytes = %d, want 0", budget.used)
	}
}

func TestArtworkPipelineByteBudgetUnblocksOnCancelAndEncodeShrink(t *testing.T) {
	t.Parallel()

	budget := newArtworkPipelineByteBudget(2) // 40 MiB
	lease1, err := budget.acquireLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lease1.release()
	if err := lease1.ensureCapacity(t.Context(), 25<<20); err != nil {
		t.Fatal(err)
	}
	lease1.finishFetch(25 << 20)

	// Second large fetch (20 MiB) exceeds remaining 15 MiB headroom, so a
	// canceled context returns promptly without leaking its upfront reserve.
	canceledCtx, cancel := context.WithCancel(t.Context())
	lease2, err := budget.acquireLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- lease2.ensureCapacity(canceledCtx, 20<<20)
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ensureCapacity error = %v, want context.Canceled", err)
	}
	lease2.release()

	// Shrinking lease1 to its encoded size frees enough budget for a third 20 MiB fetch.
	lease3, err := budget.acquireLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lease3.release()
	done3 := make(chan error, 1)
	go func() {
		done3 <- lease3.ensureCapacity(t.Context(), 20<<20)
	}()
	lease1.adjustNonBlocking(300 << 10)
	if err := <-done3; err != nil {
		t.Fatalf("ensureCapacity after encode shrink: %v", err)
	}
	lease3.finishFetch(20 << 20)
}

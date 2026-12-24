package metadata

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

	testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := budget.acquireLease(testCtx)
			if err != nil {
				errs <- err
				return
			}
			defer lease.release()
			recordPeak()
			if err := lease.ensureCapacity(testCtx, largeSize); err != nil {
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

func TestArtworkPipelineByteBudgetIncrementalChunkedNoDeadlock(t *testing.T) {
	t.Parallel()

	budget := newArtworkPipelineByteBudget(2) // 40 MiB cap
	const (
		workers   = 6
		bodyBytes = 10 << 20
	)
	var (
		peakUsed atomic.Int64
		wg       sync.WaitGroup
		errs     = make(chan error, workers)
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

	testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	raw := bytes.Repeat([]byte("b"), bodyBytes)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := budget.acquireLease(testCtx)
			if err != nil {
				errs <- err
				return
			}
			defer lease.release()
			reserve := func(ctx context.Context, need int64) error {
				if err := lease.ensureCapacity(ctx, need); err != nil {
					return err
				}
				recordPeak()
				return nil
			}
			r := NewArtworkBudgetedReader(testCtx, bytes.NewReader(raw), MaxArtworkSourceBytes, 0, reserve)
			data, err := io.ReadAll(r)
			if err != nil {
				errs <- err
				return
			}
			if len(data) != bodyBytes {
				errs <- errors.New("unexpected length")
				return
			}
			lease.finishFetch(int64(len(data)))
			lease.adjustNonBlocking(256 << 10)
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

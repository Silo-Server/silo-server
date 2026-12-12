package metadata

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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

func TestArtworkPipelineByteBudgetUnblocksOnCancelAndEncodeShrink(t *testing.T) {
	t.Parallel()

	testCtx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()

	budget := newArtworkPipelineByteBudget(2) // 40 MiB
	lease1, err := budget.acquireLease(testCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease1.release()
	if err := lease1.ensureCapacity(testCtx, 25<<20); err != nil {
		t.Fatal(err)
	}
	lease1.finishFetch(25 << 20)

	// Second large fetch (20 MiB) exceeds remaining 15 MiB headroom, so a
	// canceled context returns promptly without leaking its upfront reserve.
	canceledCtx, cancel := context.WithCancel(testCtx)
	lease2, err := budget.acquireLease(testCtx)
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
	lease3, err := budget.acquireLease(testCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease3.release()
	done3 := make(chan error, 1)
	go func() {
		done3 <- lease3.ensureCapacity(testCtx, 20<<20)
	}()
	lease1.adjustNonBlocking(300 << 10)
	if err := <-done3; err != nil {
		t.Fatalf("ensureCapacity after encode shrink: %v", err)
	}
	lease3.finishFetch(20 << 20)
}

func TestReadLocalImageOfTitleReservesBytesBeforeReading(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	showDir := filepath.Join(root, "Show")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const fileSize = 2 << 20
	payload := bytes.Repeat([]byte("a"), fileSize)
	posterPath := filepath.Join(showDir, "poster.jpg")
	if err := os.WriteFile(posterPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var reserved []int64
	ctx := WithArtworkByteReservation(t.Context(), func(_ context.Context, need int64) error {
		reserved = append(reserved, need)
		return nil
	})
	got, err := readLocalImageOfTitle(ctx, nil, "movie-1", posterPath, []string{root})
	if err != nil {
		t.Fatalf("readLocalImageOfTitle: %v", err)
	}
	if len(got) != fileSize {
		t.Fatalf("read %d bytes, want %d", len(got), fileSize)
	}
	if len(reserved) != 1 || reserved[0] != fileSize {
		t.Fatalf("reserved sizes = %v, want [%d]", reserved, fileSize)
	}

	// Budget refusal aborts before reading file bytes.
	wantErr := errors.New("budget denied")
	denyCtx := WithArtworkByteReservation(t.Context(), func(_ context.Context, _ int64) error {
		return wantErr
	})
	if data, err := readLocalImageOfTitle(denyCtx, nil, "movie-1", posterPath, []string{root}); !errors.Is(err, wantErr) || len(data) != 0 {
		t.Fatalf("got (%d bytes, %v), want error wrapping %v", len(data), err, wantErr)
	}

	// If a local file grows on disk after its size was stat'ed and reserved,
	// readLocalImageFileContext rejects it as changed instead of requesting
	// a second incremental budget reservation.
	growCalls := 0
	growCtx := WithArtworkByteReservation(t.Context(), func(_ context.Context, need int64) error {
		growCalls++
		if growCalls == 1 {
			f, err := os.OpenFile(posterPath, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			_, werr := f.WriteString("extra")
			cerr := f.Close()
			if werr != nil {
				return werr
			}
			return cerr
		}
		return nil
	})
	if data, err := readLocalImageOfTitle(growCtx, nil, "movie-1", posterPath, []string{root}); err == nil || len(data) != 0 {
		t.Fatalf("grown file read = (%d bytes, %v), want changed-file error", len(data), err)
	}
	if growCalls != 1 {
		t.Fatalf("grown file made %d budget reservations, want 1", growCalls)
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

func TestReadBoundedSizeCopiesShortReads(t *testing.T) {
	t.Parallel()

	const expected = 2 << 20
	shortPayload := []byte("truncated-body")
	got, exceeded, err := ReadBoundedSize(bytes.NewReader(shortPayload), expected)
	if err != nil || exceeded {
		t.Fatalf("short read = (%d bytes, exceeded=%v, err=%v), want clean short read", len(got), exceeded, err)
	}
	if !bytes.Equal(got, shortPayload) {
		t.Fatalf("short read payload = %q, want %q", got, shortPayload)
	}
	if cap(got) >= expected/2 {
		t.Fatalf("short read retained cap %d (expected=%d), want right-sized copy", cap(got), expected)
	}

	exactPayload := bytes.Repeat([]byte("z"), 4096)
	gotExact, exceeded, err := ReadBoundedSize(bytes.NewReader(exactPayload), int64(len(exactPayload)))
	if err != nil || exceeded || !bytes.Equal(gotExact, exactPayload) {
		t.Fatalf("exact read = (%d bytes, exceeded=%v, err=%v), want exact match", len(gotExact), exceeded, err)
	}
}

func TestArtworkPipelineByteBudgetTryAdjustWithinLimit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	budget := newArtworkPipelineByteBudget(2) // 40 MiB cap
	lease, err := budget.acquireLease(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()

	// Growing within limit succeeds and updates used.
	if !lease.tryAdjustWithinLimit(10 << 20) {
		t.Fatal("tryAdjustWithinLimit(10 MiB) = false, want true")
	}
	// Growing past limit returns false without mutating held/used.
	if lease.tryAdjustWithinLimit(budget.limit + 1) {
		t.Fatal("tryAdjustWithinLimit(limit+1) = true, want false")
	}
	budget.mu.Lock()
	used := budget.used
	budget.mu.Unlock()
	if used != 10<<20 {
		t.Fatalf("used after rejected growth = %d, want %d", used, 10<<20)
	}
	// Shrinking always succeeds.
	if !lease.tryAdjustWithinLimit(256 << 10) {
		t.Fatal("tryAdjustWithinLimit(256 KiB) = false, want true")
	}
}

package worker

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// fakePersonRefresher hands out claimed batches in order and records which
// people were refreshed.
type fakePersonRefresher struct {
	mu        sync.Mutex
	batches   [][]int64
	claims    int
	refreshed []int64
	onRefresh func(id int64)
	errs      map[int64]error
	// since records the time each lookup was claimed or requested.
	since map[int64]time.Time
}

func (f *fakePersonRefresher) ClaimCandidates(_ context.Context, _ int) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if len(f.batches) == 0 {
		return nil, nil
	}
	batch := f.batches[0]
	f.batches = f.batches[1:]
	return batch, nil
}

func (f *fakePersonRefresher) RefreshPerson(_ context.Context, id int64) (*models.Person, error) {
	f.mu.Lock()
	f.refreshed = append(f.refreshed, id)
	hook := f.onRefresh
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	if err := f.errs[id]; err != nil {
		return nil, err
	}
	return &models.Person{ID: id}, nil
}

func (f *fakePersonRefresher) RefreshPersonUnlessStartedSince(ctx context.Context, id int64, since time.Time) (*models.Person, error) {
	f.mu.Lock()
	if f.since == nil {
		f.since = map[int64]time.Time{}
	}
	f.since[id] = since
	f.mu.Unlock()
	return f.RefreshPerson(ctx, id)
}

func newTestPersonRefreshWorker(service PersonRefresher) *PersonRefreshWorker {
	return NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{BatchSize: 3})
}

// Slow lookups that use up the claim's lease stop the batch before another
// node can claim the people it hasn't reached.
func TestPersonRefreshWorkerStopsBatchWhenClaimLeaseRunsOut(t *testing.T) {
	service := &fakePersonRefresher{batches: [][]int64{{1, 2, 3}}}
	w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{
		BatchSize:      3,
		RefreshTimeout: 2 * time.Minute,
		ClaimLease:     time.Hour,
	})
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	service.onRefresh = func(int64) { now = now.Add(40 * time.Minute) }

	if more := w.processBatch(); !more {
		t.Fatal("processBatch() = false, want true so the sweep goes on")
	}
	// Person 2 starts 40 minutes in; person 3 would start 80 minutes in,
	// after the claim's lease ran out.
	if want := []int64{1, 2}; !slices.Equal(service.refreshed, want) {
		t.Fatalf("refreshed %v, want %v", service.refreshed, want)
	}
}

// A claimed person whose on-demand lookup is pending is looked up once.
func TestPersonRefreshWorkerSkipsClaimedPersonQueuedOnDemand(t *testing.T) {
	service := &fakePersonRefresher{batches: [][]int64{{1, 2}}}
	w := newTestPersonRefreshWorker(service)
	service.onRefresh = func(id int64) {
		if id == 1 {
			// Queued while the batch runs; it runs before 2 and covers it.
			w.Enqueue(2, nil)
		}
	}

	w.drain()

	if want := []int64{1, 2}; !slices.Equal(service.refreshed, want) {
		t.Fatalf("refreshed %v, want %v", service.refreshed, want)
	}
}

// A slow rate claims only the people it can start before the claim's lease
// runs out.
func TestPersonRefreshWorkerClaimLimitFitsTheLease(t *testing.T) {
	w := NewPersonRefreshWorker(&fakePersonRefresher{}, PersonRefreshWorkerConfig{
		BatchSize:      100,
		RefreshTimeout: 2 * time.Minute,
		ClaimLease:     time.Hour,
	})
	for _, tc := range []struct {
		perMinute int
		want      int
	}{
		{perMinute: 120, want: 100},
		// One a minute starts at 0, 1, ..., 58 minutes: 59 before the last
		// safe start, 58 minutes into the hour.
		{perMinute: 1, want: 59},
	} {
		w.SetRatePerMinute(tc.perMinute)
		if got := w.claimLimit(); got != tc.want {
			t.Errorf("claimLimit() at %d/min = %d, want %d", tc.perMinute, got, tc.want)
		}
	}
}

// Lookups start at the configured rate but overlap, up to Concurrency at once,
// so a slow provider does not hold the sweep below that rate.
func TestPersonRefreshWorkerOverlapsLookups(t *testing.T) {
	service := &fakePersonRefresher{batches: [][]int64{{1, 2, 3, 4}}}
	w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{BatchSize: 4, Concurrency: 4})

	var running, peak atomic.Int32
	release := make(chan struct{})
	service.onRefresh = func(int64) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n == 4 {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		running.Add(-1)
	}

	w.processBatch()

	if got := peak.Load(); got != 4 {
		t.Fatalf("peak concurrent lookups = %d, want 4", got)
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if len(service.refreshed) != 4 {
		t.Fatalf("refreshed %v, want all four", service.refreshed)
	}
}

// A provider's rate limit seen by one overlapping lookup stops the batch, even
// for a lookup that was already waiting for a free slot when it arrived.
func TestPersonRefreshWorkerRateLimitStopsOverlappingBatch(t *testing.T) {
	service := &fakePersonRefresher{
		batches: [][]int64{{1, 2, 3}},
		errs:    map[int64]error{1: rateLimitError{}},
	}
	w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{BatchSize: 3, Concurrency: 2})
	secondStarted := make(chan struct{})
	service.onRefresh = func(id int64) {
		switch id {
		case 1:
			<-secondStarted
		case 2:
			close(secondStarted)
			// Hold the second slot until the first lookup's rate limit has
			// paused the worker, so person 3 waits on a slot past it.
			deadline := time.Now().Add(5 * time.Second)
			for !w.paused() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond) //nolint:forbidigo // polls w.paused(), which has no notification to wait on

			}
		}
	}

	if more := w.processBatch(); more {
		t.Fatal("processBatch() = true after a rate limit, want false")
	}
	if !w.paused() {
		t.Fatal("worker is not paused after a rate limit")
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if slices.Contains(service.refreshed, 3) {
		t.Fatalf("refreshed %v; person 3 started after the rate limit", service.refreshed)
	}
	w.mu.Lock()
	gotBackoff := w.backoff
	w.mu.Unlock()
	if gotBackoff != personRefreshRateLimitBackoff {
		t.Fatalf("backoff = %s after overlapping success following rate limit, want %s", gotBackoff, personRefreshRateLimitBackoff)
	}
}

// An overlapping lookup that succeeds after another lookup rate-limits must not
// wipe backoff: the next rate limit escalates to 2x, and a clean batch resets it.
func TestPersonRefreshWorkerBackoffEscalatesAcrossBatchesAndResetsOnCleanBatch(t *testing.T) {
	service := &fakePersonRefresher{
		batches: [][]int64{
			{1, 2},
			{3},
			{4},
		},
		errs: map[int64]error{
			1: rateLimitError{},
			3: rateLimitError{},
		},
	}
	w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{BatchSize: 2, Concurrency: 2})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	w.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	firstDone := make(chan struct{})
	service.onRefresh = func(id int64) {
		switch id {
		case 1:
			defer close(firstDone)
		case 2:
			<-firstDone
			// Wait until lookup 1 has recorded the pause before returning nil.
			deadline := time.Now().Add(5 * time.Second)
			for !w.paused() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond) //nolint:forbidigo // polls w.paused(), which has no notification to wait on
			}
		}
	}

	// Batch 1: lookup 1 rate-limits; overlapping lookup 2 succeeds afterwards.
	if more := w.processBatch(); more {
		t.Fatal("batch 1: processBatch() = true, want false")
	}
	w.mu.Lock()
	backoff1 := w.backoff
	w.mu.Unlock()
	if backoff1 != personRefreshRateLimitBackoff {
		t.Fatalf("batch 1 backoff = %s, want %s", backoff1, personRefreshRateLimitBackoff)
	}

	// Advance past the 1m pause. Batch 2 rate-limits again and must escalate to 2x.
	advance(2 * personRefreshRateLimitBackoff)
	if more := w.processBatch(); more {
		t.Fatal("batch 2: processBatch() = true, want false")
	}
	w.mu.Lock()
	backoff2 := w.backoff
	w.mu.Unlock()
	if want := 2 * personRefreshRateLimitBackoff; backoff2 != want {
		t.Fatalf("batch 2 backoff = %s, want %s", backoff2, want)
	}

	// Advance past the 2m pause. Batch 3 succeeds cleanly and resets backoff to 0.
	advance(3 * personRefreshRateLimitBackoff)
	w.processBatch()
	w.mu.Lock()
	backoff3 := w.backoff
	w.mu.Unlock()
	if backoff3 != 0 {
		t.Fatalf("batch 3 backoff = %s after clean batch, want 0", backoff3)
	}
}

type rateLimitError struct{}

func (rateLimitError) Error() string                      { return "rate limited" }
func (rateLimitError) RateLimitRetryAfter() time.Duration { return time.Minute }

func TestPersonRefreshOnDemandOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &fakePersonRefresher{}
		w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{OnDemandOnly: true})
		w.Start()
		defer w.Stop()
		w.Enqueue(7, nil)
		synctest.Wait()
		if !slices.Equal(service.refreshed, []int64{7}) || service.claims != 0 {
			t.Fatalf("refreshed %v, background claims %d", service.refreshed, service.claims)
		}
	})
}

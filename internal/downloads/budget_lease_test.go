package downloads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// sharedLeaseManager is an API server's manager over the shared buckets in
// mr, at the given rates.
func sharedLeaseManager(t *testing.T, mr *miniredis.Miniredis, serverBPS, userBPS int64) *BandwidthManager {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	bm := NewBandwidthManager(serverBPS, userBPS)
	bm.SetSharedBudget(client, func(context.Context) (int64, int64, error) { return serverBPS, userBPS, nil })
	return bm
}

// TestTwoProxyLeasesShareServerAndUserBudgets: leases two API servers hand two
// proxies come out of the same Redis buckets as the core's own transfers. A
// second lease of one account waits behind the first; another account waits
// only on the server-wide bucket.
func TestTwoProxyLeasesShareServerAndUserBudgets(t *testing.T) {
	mr := miniredis.RunT(t)
	const serverBPS, userBPS = 1_600_000, 400_000 // lease: 100,000 bytes, the user bucket's burst
	coreA, coreB := sharedLeaseManager(t, mr, serverBPS, userBPS), sharedLeaseManager(t, mr, serverBPS, userBPS)
	if lease := LeaseBytes(serverBPS, userBPS); lease != 100_000 {
		t.Fatalf("lease = %d bytes, want 250 ms of the user rate", lease)
	}
	ctx := t.Context()
	got, wait, err := coreA.Reserve(ctx, 1, 10_000_000)
	if err != nil || got != 100_000 || wait != 0 {
		t.Fatalf("first lease = %d bytes, wait %s, %v; want one lease, no wait", got, wait, err)
	}
	got, wait, err = coreB.Reserve(ctx, 1, 100_000)
	if err != nil || got != 100_000 || wait < 200*time.Millisecond || wait > 300*time.Millisecond {
		t.Fatalf("second lease of the account on another server = %d bytes, wait %s, %v; want ~250 ms", got, wait, err)
	}
	// The server bucket has paid 200,000 of its 400,000 burst: another account
	// still leases without waiting.
	got, wait, err = coreB.Reserve(ctx, 2, 100_000)
	if err != nil || got != 100_000 || wait != 0 {
		t.Fatalf("other account's lease = %d bytes, wait %s, %v; want no wait", got, wait, err)
	}
	// The core's own transfer of account 1 charges the same bucket and waits
	// behind both leases.
	_, wait, err = coreA.chargeShared(ctx, 1, 40_000, bandwidthChunk)
	if err != nil || wait < 250*time.Millisecond {
		t.Fatalf("core transfer after two leases waits %s, %v; want at least the 250 ms the second lease owes", wait, err)
	}
}

// TestLeaseNeedsTheSharedBuckets: without Redis there is nothing to share,
// and a lease is an error (the route answers 503, the proxy paces by its own
// caps).
func TestLeaseNeedsTheSharedBuckets(t *testing.T) {
	if got, _, err := NewBandwidthManager(0, 400_000).Reserve(t.Context(), 4, 100_000); err == nil || got != 0 {
		t.Fatalf("a lease without shared buckets = %d bytes, %v; want an error", got, err)
	}
}

// recordingSource is a budget source that pays what it is told to and
// reports the rest unavailable.
type recordingSource struct {
	mu        sync.Mutex
	calls     []int
	pay       bool
	remaining int
}

func (s *recordingSource) Wait(_ context.Context, _ int, n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, n)
	if s.pay {
		return nil
	}
	return &BudgetUnavailableError{Remaining: min(s.remaining, n), Err: errors.New("core unreachable")}
}

func (s *recordingSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// TestBudgetSourcePaysBeforeLocalLimiters: a transfer pays through the source;
// only what the source reports unavailable reaches the local limiters, and an
// unlimited manager never asks the source.
func TestBudgetSourcePaysBeforeLocalLimiters(t *testing.T) {
	source := &recordingSource{pay: true}
	bm := NewBandwidthManager(0, 4_000_000)
	bm.SetBudgetSource(source)
	data := bytes.Repeat([]byte("x"), 300_000)
	if n, err := io.Copy(io.Discard, bm.ThrottledStreamReader(t.Context(), bytes.NewReader(data), 5)); err != nil || n != int64(len(data)) {
		t.Fatalf("copied %d, %v", n, err)
	}
	if source.callCount() == 0 {
		t.Fatal("the source was never asked")
	}
	if tokens := bm.getUserLimiter(5).Tokens(); tokens < float64(bandwidthBurst(4_000_000))-1 {
		t.Fatalf("local limiter charged %f tokens for bytes the source paid", float64(bandwidthBurst(4_000_000))-tokens)
	}

	unlimited := NewBandwidthManager(0, 0)
	idle := &recordingSource{pay: true}
	unlimited.SetBudgetSource(idle)
	if _, err := io.Copy(io.Discard, unlimited.ThrottledStreamReader(t.Context(), bytes.NewReader(data), 5)); err != nil || idle.callCount() != 0 {
		t.Fatalf("unlimited transfer asked the source %d times, %v", idle.callCount(), err)
	}

	// The part the source cannot pay is paced locally, and only that part.
	partial := &recordingSource{remaining: 10_000}
	local := NewBandwidthManager(0, 4_000_000)
	local.SetBudgetSource(partial)
	if err := local.wait(t.Context(), 6, 100_000); err != nil {
		t.Fatal(err)
	}
	if spent := float64(bandwidthBurst(4_000_000)) - local.getUserLimiter(6).Tokens(); spent < 9_000 || spent > 11_000 {
		t.Fatalf("local limiter charged %f bytes; want the 10,000 the source could not pay", spent)
	}
}

// TestTransferPaysALeaseAhead: under a budget source a transfer pays one
// lease per round trip, not one chunk.
func TestTransferPaysALeaseAhead(t *testing.T) {
	source := &recordingSource{pay: true}
	bm := NewBandwidthManager(0, 4_000_000) // lease: 1,000,000 bytes; chunk: 100,000
	bm.SetBudgetSource(source)
	data := bytes.Repeat([]byte("x"), 1_000_000)
	if n, err := io.Copy(io.Discard, bm.ThrottledStreamReader(t.Context(), bytes.NewReader(data), 7)); err != nil || n != int64(len(data)) {
		t.Fatalf("copied %d, %v", n, err)
	}
	if calls := source.callCount(); calls != 1 || source.calls[0] != LeaseBytes(0, 4_000_000) {
		t.Fatalf("source asked %d times for %v; want once for one lease", calls, source.calls)
	}
}

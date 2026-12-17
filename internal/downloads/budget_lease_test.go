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
	got, wait, err := coreA.Reserve(ctx, 1, 1, 10_000_000)
	if err != nil || got != 100_000 || wait != 0 {
		t.Fatalf("first lease = %d bytes, wait %s, %v; want one lease, no wait", got, wait, err)
	}
	got, wait, err = coreB.Reserve(ctx, 2, 1, 100_000)
	if err != nil || got != 100_000 || wait < 200*time.Millisecond || wait > 300*time.Millisecond {
		t.Fatalf("second lease of the account on another server = %d bytes, wait %s, %v; want ~250 ms", got, wait, err)
	}
	// The server bucket has paid 200,000 of its 400,000 burst: another account
	// still leases without waiting.
	got, wait, err = coreB.Reserve(ctx, 2, 2, 100_000)
	if err != nil || got != 100_000 || wait != 0 {
		t.Fatalf("other account's lease = %d bytes, wait %s, %v; want no wait", got, wait, err)
	}
	// The core's own transfer of account 1 charges the same bucket and waits
	// behind both leases.
	_, wait, err = coreA.chargeShared(ctx, 1, 40_000)
	if err != nil || wait < 250*time.Millisecond {
		t.Fatalf("core transfer after two leases waits %s, %v; want at least the 250 ms the second lease owes", wait, err)
	}
}

// TestLeaseBeyondMaxWaitIsRefusedAndReservesNothing: a lease that would wait
// longer than BudgetLeaseMaxWait is refused, names a retry wait, and leaves
// the buckets as they were.
func TestLeaseBeyondMaxWaitIsRefusedAndReservesNothing(t *testing.T) {
	mr := miniredis.RunT(t)
	bm := sharedLeaseManager(t, mr, 0, 400_000)
	ctx := t.Context()
	for range 5 { // 5 leases: the fifth waits 1 s, the limit
		if got, _, err := bm.Reserve(ctx, 1, 3, 100_000); err != nil || got != 100_000 {
			t.Fatalf("lease = %d, %v", got, err)
		}
	}
	before := mr.HGet("silo:downloads:{bandwidth}:user:3", "tokens")
	got, retry, err := bm.Reserve(ctx, 1, 3, 100_000)
	if err != nil || got != 0 || retry <= 0 || retry > 300*time.Millisecond {
		t.Fatalf("lease past the wait limit = %d bytes, retry %s, %v; want a refusal with a short retry", got, retry, err)
	}
	if after := mr.HGet("silo:downloads:{bandwidth}:user:3", "tokens"); after != before {
		t.Fatalf("refused lease moved the bucket from %s to %s", before, after)
	}
}

// TestInProcessLeaseSharesTheProcessLimiters: without Redis a lease comes out
// of the same in-process buckets as the server's transfers, and a lease past
// the wait limit is handed back.
func TestInProcessLeaseSharesTheProcessLimiters(t *testing.T) {
	bm := NewBandwidthManager(0, 400_000)
	for i := range 4 {
		got, wait, err := bm.Reserve(t.Context(), 1, 4, 100_000)
		if err != nil || got != 100_000 || wait > BudgetLeaseMaxWait {
			t.Fatalf("lease %d = %d bytes, wait %s, %v", i, got, wait, err)
		}
	}
	// A transfer of the same process takes the next second's bytes.
	if err := bm.getUserLimiter(4).ReserveN(time.Now(), 100_000); !err.OK() {
		t.Fatal("transfer reservation refused")
	}
	got, retry, err := bm.Reserve(t.Context(), 1, 4, 100_000)
	if err != nil || got != 0 || retry <= 0 {
		t.Fatalf("lease past the wait limit = %d bytes, retry %s, %v", got, retry, err)
	}
	if tokens := bm.getUserLimiter(4).Tokens(); tokens < -500_000 {
		t.Fatalf("refused lease stayed reserved: %f tokens", tokens)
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

// TestTransferCreditExpiresWithItsLease: bytes a transfer paid ahead under a
// budget source are dropped once a lease would have ended, so a transfer that
// resumes after a pause or a seek pays again instead of spending them.
func TestTransferCreditExpiresWithItsLease(t *testing.T) {
	source := &recordingSource{pay: true}
	bm := NewBandwidthManager(0, 4_000_000)
	bm.SetBudgetSource(source)
	now := time.Now()
	bm.now = func() time.Time { return now }
	reader := bm.ThrottledReader(t.Context(), bytes.NewReader(bytes.Repeat([]byte("x"), 1_000_000)), 7)
	buffer := make([]byte, 1024)
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Read(buffer); err != nil || source.callCount() != 1 {
		t.Fatalf("second read within the chunk paid again: %d calls, %v", source.callCount(), err)
	}
	if _, err := reader.Seek(500_000, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	now = now.Add(BudgetLeaseValidity + time.Millisecond)
	if _, err := reader.Read(buffer); err != nil || source.callCount() != 2 {
		t.Fatalf("read after the lease ended spent old credit: %d calls, %v", source.callCount(), err)
	}
}

// TestProxyLeasesLeaveTheServerBucketOwingAtMostOneLease: a proxy that asks
// as fast as it can is granted what the server-wide bucket holds and one
// lease beyond it, then refused until that lease is due, so its leases never
// put the bucket more than one lease into debt. Another proxy still gets its
// own lease. Shared (Redis) and in-process budgets follow the same rule.
func TestProxyLeasesLeaveTheServerBucketOwingAtMostOneLease(t *testing.T) {
	const serverBPS = 400_000 // burst and lease: 100,000 bytes
	for name, bm := range map[string]*BandwidthManager{
		"shared":     sharedLeaseManager(t, miniredis.RunT(t), serverBPS, 0),
		"in-process": NewBandwidthManager(serverBPS, 0),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			granted := 0
			for account := range 20 {
				got, _, err := bm.Reserve(ctx, 7, account+1, 100_000)
				if err != nil {
					t.Fatal(err)
				}
				if got > 0 {
					granted++
				}
			}
			if granted != 2 {
				t.Fatalf("one proxy got %d leases in a burst, want the bucket's one and one owed", granted)
			}
			got, retry, err := bm.Reserve(ctx, 7, 99, 100_000)
			if err != nil || got != 0 || retry <= 0 || retry > 300*time.Millisecond {
				t.Fatalf("the proxy's next lease = %d bytes, retry %s, %v; want a refusal until its owed lease is due", got, retry, err)
			}
			if got, wait, err := bm.Reserve(ctx, 8, 1, 100_000); err != nil || got != 100_000 || wait > 600*time.Millisecond {
				t.Fatalf("another proxy's lease = %d bytes, wait %s, %v; want one lease", got, wait, err)
			}
		})
	}
}

// TestIdleUserLimitersArePruned: every account id a lease or transfer names
// gets an in-process limiter; once their buckets are full again they are
// dropped at the next sweep, so ids a proxy makes up do not pile up.
func TestIdleUserLimitersArePruned(t *testing.T) {
	bm := NewBandwidthManager(0, 400_000)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	bm.now = func() time.Time { return now }
	for account := range 1000 {
		if got, _, err := bm.Reserve(t.Context(), 0, account+1, 100_000); err != nil || got == 0 {
			t.Fatalf("lease for account %d = %d, %v", account+1, got, err)
		}
	}
	count := func() int {
		n := 0
		bm.userLimiters.Range(func(any, any) bool { n++; return true })
		return n
	}
	if n := count(); n != 1000 {
		t.Fatalf("%d limiters after 1000 accounts, want 1000", n)
	}
	now = now.Add(2 * userLimiterPruneInterval)
	bm.getUserLimiter(5000)
	if n := count(); n != 1 {
		t.Fatalf("%d limiters after the idle ones refilled, want only the new account's", n)
	}
}

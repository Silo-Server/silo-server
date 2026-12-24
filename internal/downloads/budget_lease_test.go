package downloads

import (
	"context"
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

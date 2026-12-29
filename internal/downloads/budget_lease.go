package downloads

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Download budget leases. A proxy holds no Redis credentials, so it paces
// its download relays with bytes it leases from the core (POST
// self/proxy/download-budget). The core reserves them from the same shared
// buckets its own transfers charge (Reserve), so every API server and every
// proxy share one server-wide and one per-account budget.
const (
	minLeaseBytes = minBandwidthChunk
	maxLeaseBytes = 16 * 1024 * 1024
)

// BudgetSource pays for download bytes from a budget outside this process.
// Wait returns once bytes may be sent for userID. A *BudgetUnavailableError
// says the source could not pay Remaining of them and the manager paces those
// with its own limiters; any other error ends the transfer.
type BudgetSource interface {
	Wait(ctx context.Context, userID, bytes int) error
}

// BudgetUnavailableError reports that a budget source cannot reach its
// budget for Remaining bytes.
type BudgetUnavailableError struct {
	Remaining int
	Err       error
}

func (e *BudgetUnavailableError) Error() string {
	return fmt.Sprintf("download budget unavailable for %d bytes: %v", e.Remaining, e.Err)
}

func (e *BudgetUnavailableError) Unwrap() error { return e.Err }

// SetBudgetSource makes every throttled transfer of the manager pay through
// source, one lease (LeaseBytes) at a time, before its own limiters, which
// then pace only what the source reports it cannot pay. The manager's limits
// (Reload) still decide whether a transfer is throttled at all, and size the
// leases. A source takes precedence over SetSharedBudget. Nil removes it.
func (bm *BandwidthManager) SetBudgetSource(source BudgetSource) {
	if bm == nil {
		return
	}
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.source = source
}

// LeaseBytes is the size of one budget lease at the given rates: 250 ms of
// the strictest active rate, which is the burst of that bucket, kept between
// 32 KiB and 16 MiB. With both rates unlimited it is the upper bound.
func LeaseBytes(serverBPS, userBPS int64) int {
	strictest := int64(0)
	for _, bps := range []int64{serverBPS, userBPS} {
		if bps > 0 && (strictest == 0 || bps < strictest) {
			strictest = bps
		}
	}
	if strictest == 0 {
		return maxLeaseBytes
	}
	return int(min(max(strictest/4, minLeaseBytes), maxLeaseBytes))
}

// Reserve takes up to one lease of bytes for userID from the shared Redis
// buckets, exactly as one of this server's own transfers charges them, and
// returns the bytes reserved and the wait before they may be sent. It needs
// SetSharedBudget: without the shared buckets there is nothing a proxy and
// this server could share, and it is an error. A failed budget read is an
// error too and is not retried here, so a lease is charged at most once.
func (bm *BandwidthManager) Reserve(ctx context.Context, userID, bytes int) (int, time.Duration, error) {
	if bm == nil || bm.rates == nil || bytes <= 0 {
		return 0, 0, errors.New("download budget: no shared budget to reserve from")
	}
	return bm.chargeShared(ctx, userID, bytes, LeaseBytes)
}

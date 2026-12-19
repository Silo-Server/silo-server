package corebackend

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// Download budget leases on a proxy. The proxy holds no Redis credentials,
// so each throttled transfer pays for its bytes a lease at a time
// (downloads.LeaseBytes, about 250 ms of the strictest cap) by asking the
// core (POST self/proxy/download-budget), which reserves them from the
// buckets every server shares and names the wait before they may be sent.
// When the core cannot be asked, the manager paces that lease at this
// proxy's own caps and the core is left alone for a moment; the total across
// proxies can then reach the sum of their caps until the core answers again.
// A 429 is not that: the core is up and this proxy has spent its lease
// budget there, so the transfer waits as told and asks again.
const (
	leaseCallTimeout = 2 * time.Second
	// leaseThrottleWait is the wait after a 429 that names no Retry-After,
	// and maxLeaseThrottleWait bounds one that names more.
	leaseThrottleWait    = time.Second
	maxLeaseThrottleWait = 5 * time.Second
	// leaseBackoff is how long the proxy paces by its own caps after a
	// failed lease before asking again; leaseRouteBackoff after a core that
	// does not serve the route (404, 501: no shared budget).
	leaseBackoff      = time.Second
	leaseRouteBackoff = 30 * time.Second
)

// BudgetCore is the part of nodecontrol.ProxyCore the budget needs.
type BudgetCore interface {
	LeaseDownloadBudget(ctx context.Context, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error)
}

// Budget is a downloads.BudgetSource over the core's download-budget route.
type Budget struct {
	core BudgetCore

	mu        sync.Mutex
	downUntil time.Time
	downErr   error
}

var _ downloads.BudgetSource = (*Budget)(nil)

// NewBudget returns the source.
func NewBudget(core BudgetCore) *Budget {
	return &Budget{core: core}
}

// NewDownloadBandwidth returns a download bandwidth manager that pays through
// the core's leases. Hand it to proxy.Server.SetDownloadBandwidthManager,
// which applies the configuration's caps to it as they change; those caps
// size the leases and are the rate the proxy falls back to.
func NewDownloadBandwidth(core BudgetCore) *downloads.BandwidthManager {
	manager := downloads.NewBandwidthManager(0, 0)
	manager.SetBudgetSource(NewBudget(core))
	return manager
}

// Wait implements downloads.BudgetSource: one call to the core per lease.
func (b *Budget) Wait(ctx context.Context, userID, bytes int) error {
	for bytes > 0 {
		b.mu.Lock()
		down, err := time.Now().Before(b.downUntil), b.downErr
		b.mu.Unlock()
		if down {
			return &downloads.BudgetUnavailableError{Remaining: bytes, Err: err}
		}
		callCtx, cancel := context.WithTimeout(ctx, leaseCallTimeout)
		lease, err := b.core.LeaseDownloadBudget(callCtx, nodecontrol.DownloadBudgetRequest{UserID: userID, Bytes: bytes})
		cancel()
		if ctx.Err() != nil {
			return ctx.Err() //nolint:wrapcheck // The transfer's own cancellation.
		}
		if err == nil && (lease == nil || lease.Bytes <= 0 || lease.RetryAfterMillis < 0) {
			err = errors.New("download budget: the core leased no bytes")
		}
		if wait, throttled := leaseThrottled(err); throttled {
			if err := sleepContext(ctx, wait); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			b.mu.Lock()
			b.downUntil, b.downErr = time.Now().Add(leaseFailureBackoff(err)), err
			b.mu.Unlock()
			return &downloads.BudgetUnavailableError{Remaining: bytes, Err: err}
		}
		bytes -= lease.Bytes
		if wait := time.Duration(lease.RetryAfterMillis) * time.Millisecond; wait > 0 {
			if err := sleepContext(ctx, wait); err != nil {
				return err
			}
		}
	}
	return nil
}

// leaseThrottled reports whether err is the core's 429, and how long to wait
// before asking again: its Retry-After, bounded, or leaseThrottleWait.
func leaseThrottled(err error) (time.Duration, bool) {
	statusErr, ok := errors.AsType[*nodecontrol.StatusError](err)
	if !ok || statusErr.Status != http.StatusTooManyRequests {
		return 0, false
	}
	if statusErr.RetryAfter <= 0 {
		return leaseThrottleWait, true
	}
	return min(statusErr.RetryAfter, maxLeaseThrottleWait), true
}

// sleepContext waits d, or returns ctx's error when ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // The transfer's own cancellation.
	case <-timer.C:
		return nil
	}
}

// leaseFailureBackoff is how long the proxy paces by its own caps after a
// failed lease call.
func leaseFailureBackoff(err error) time.Duration {
	switch nodecontrol.Status(err) {
	case http.StatusNotFound, http.StatusNotImplemented:
		return leaseRouteBackoff
	}
	return leaseBackoff
}

package corebackend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// Download budget leases on a key-only proxy. The proxy holds no Redis
// credentials, so it leases download bytes from the core
// (POST self/proxy/download-budget), which reserves them from the buckets
// every server shares. Budget is the manager's downloads.BudgetSource:
//
//   - Bytes are leased per account and pooled across that account's transfers
//     on this proxy; one lease covers many reads (about 250 ms of the strictest
//     rate, downloads.LeaseBytes).
//   - Concurrent asks are batched: one call at a time is in flight, and every
//     account that needs bytes meanwhile goes into the next call.
//   - A grant is spendable from retry_after_ms after the call was sent until
//     valid_ms after it was sent. Unspent bytes end with it.
//   - A refusal (0 bytes) is waited out and asked again. It never lets the
//     proxy pace by its own caps.
//   - When the core cannot be reached, the bytes still held are spent first;
//     then the manager paces the rest at this proxy's own caps until the core
//     answers again. Each proxy then sends up to its own caps, so the total
//     across proxies can reach the sum of their caps.
const (
	leaseCallTimeout = 2 * time.Second
	// leaseBackoff is how long a proxy paces by its own caps after the core
	// failed a lease, before asking again; leaseRouteBackoff after a core
	// that does not serve the route at all.
	leaseBackoff      = time.Second
	leaseRouteBackoff = 30 * time.Second
	maxLeaseBackoff   = 30 * time.Second
	// minRefusalRetry bounds how soon a refused account asks again.
	minRefusalRetry = 10 * time.Millisecond
	// maxLeaseValidity bounds the validity a core may name.
	maxLeaseValidity = 10 * time.Second
)

// BudgetCore is the part of nodecontrol.ProxyCore the budget needs.
type BudgetCore interface {
	LeaseDownloadBudget(ctx context.Context, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error)
}

// Budget is a downloads.BudgetSource over the core's download-budget route.
type Budget struct {
	core      BudgetCore
	leaseSize func() int
	now       func() time.Time

	mu        sync.Mutex
	credits   map[int]*leaseCredit
	pending   *leaseRound
	flushing  bool
	downUntil time.Time
	downErr   error
}

var _ downloads.BudgetSource = (*Budget)(nil)

// leaseCredit is what one account holds of its last lease.
type leaseCredit struct {
	bytes     int
	notBefore time.Time // the grant's retry_after_ms
	expires   time.Time // the grant's valid_ms
	retryAt   time.Time // a refusal: ask again from then
}

// leaseRound is one call to the core: the accounts waiting on it and the
// bytes each asks for.
type leaseRound struct {
	asks map[int]int
	done chan struct{}
}

// NewBudget returns the source. leaseSize is how many bytes to ask for at a
// time (downloads.BandwidthManager.LeaseBytes); an ask is never smaller than
// the read it pays for.
func NewBudget(core BudgetCore, leaseSize func() int) *Budget {
	return &Budget{core: core, leaseSize: leaseSize, now: time.Now, credits: make(map[int]*leaseCredit)}
}

// NewDownloadBandwidth returns a download bandwidth manager that pays through
// the core's leases. Hand it to proxy.Server.SetDownloadBandwidthManager,
// which applies the configuration's caps to it as they change; those caps
// size the leases and are the rate the proxy falls back to.
func NewDownloadBandwidth(core BudgetCore) *downloads.BandwidthManager {
	manager := downloads.NewBandwidthManager(0, 0)
	manager.SetBudgetSource(NewBudget(core, manager.LeaseBytes))
	return manager
}

// Wait implements downloads.BudgetSource.
func (b *Budget) Wait(ctx context.Context, userID, bytes int) error {
	for bytes > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.mu.Lock()
		now := b.now()
		credit := b.credits[userID]
		switch {
		case credit != nil && credit.bytes > 0 && now.Before(credit.expires):
			take := min(bytes, credit.bytes)
			credit.bytes -= take
			notBefore := credit.notBefore
			b.mu.Unlock()
			bytes -= take
			if err := b.sleepUntil(ctx, notBefore); err != nil {
				return err
			}
			continue
		case credit != nil && now.Before(credit.retryAt):
			retryAt := credit.retryAt
			b.mu.Unlock()
			if err := b.sleepUntil(ctx, retryAt); err != nil {
				return err
			}
			continue
		case now.Before(b.downUntil):
			err := b.downErr
			b.mu.Unlock()
			return &downloads.BudgetUnavailableError{Remaining: bytes, Err: err}
		}
		ask := bytes
		if b.leaseSize != nil {
			ask = max(ask, b.leaseSize())
		}
		round := b.joinLocked(userID, ask)
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-round.done:
		}
		// The round left this account a grant, a refusal, or the core
		// marked down; the next pass acts on whichever it was.
	}
	return nil
}

// sleepUntil waits until at by the budget's clock.
func (b *Budget) sleepUntil(ctx context.Context, at time.Time) error {
	wait := at.Sub(b.now())
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// joinLocked adds an account's ask to the next call and starts the caller
// of the core if none runs.
func (b *Budget) joinLocked(userID, ask int) *leaseRound {
	if b.pending == nil {
		b.pending = &leaseRound{asks: make(map[int]int), done: make(chan struct{})}
	}
	round := b.pending
	round.asks[userID] = max(round.asks[userID], ask)
	if !b.flushing {
		b.flushing = true
		go b.flush()
	}
	return round
}

// flush sends rounds until none waits.
func (b *Budget) flush() {
	for {
		b.mu.Lock()
		round := b.pending
		b.pending = nil
		if round == nil {
			b.flushing = false
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()
		b.lease(round)
		close(round.done)
	}
}

// lease asks the core for a round's bytes, at most MaxDownloadBudgetItems
// accounts per call, and records what it answered. Every account of the
// round ends with a grant, a refusal or the core marked down.
func (b *Budget) lease(round *leaseRound) {
	users := make([]int, 0, len(round.asks))
	for user := range round.asks {
		users = append(users, user)
	}
	slices.Sort(users)
	for batch := range slices.Chunk(users, nodecontrol.MaxDownloadBudgetItems) {
		items := make([]nodecontrol.DownloadBudgetItem, len(batch))
		for i, user := range batch {
			items[i] = nodecontrol.DownloadBudgetItem{UserID: user, Bytes: round.asks[user]}
		}
		sent := b.now()
		ctx, cancel := context.WithTimeout(context.Background(), leaseCallTimeout)
		answer, err := b.core.LeaseDownloadBudget(ctx, nodecontrol.DownloadBudgetRequest{Requests: items})
		cancel()
		if err == nil {
			err = checkLease(answer, items)
		}
		b.record(sent, items, answer, err)
	}
}

// checkLease refuses an answer that does not match its request.
func checkLease(answer *nodecontrol.DownloadBudgetResponse, items []nodecontrol.DownloadBudgetItem) error {
	if answer == nil || len(answer.Grants) != len(items) {
		return errors.New("download budget: the lease does not answer every request")
	}
	if answer.ValidMillis <= 0 {
		return errors.New("download budget: the lease has no validity")
	}
	for i, grant := range answer.Grants {
		if grant.UserID != items[i].UserID || grant.Bytes < 0 || grant.RetryAfterMillis < 0 {
			return fmt.Errorf("download budget: grant %d does not match its request", i)
		}
	}
	return nil
}

// record stores a call's answer, or marks the core down after a failure.
func (b *Budget) record(sent time.Time, items []nodecontrol.DownloadBudgetItem, answer *nodecontrol.DownloadBudgetResponse, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if err != nil {
		b.downUntil, b.downErr = now.Add(leaseFailureBackoff(err)), err
		return
	}
	b.downUntil, b.downErr = time.Time{}, nil
	for user, credit := range b.credits {
		if !now.Before(credit.expires) && !now.Before(credit.retryAt) {
			delete(b.credits, user)
		}
	}
	valid := min(time.Duration(answer.ValidMillis)*time.Millisecond, maxLeaseValidity)
	for i, grant := range answer.Grants {
		retry := min(time.Duration(grant.RetryAfterMillis)*time.Millisecond, valid)
		credit := &leaseCredit{}
		if grant.Bytes > 0 {
			credit.bytes = min(grant.Bytes, items[i].Bytes)
			credit.notBefore, credit.expires = sent.Add(retry), sent.Add(valid)
		} else {
			credit.retryAt = sent.Add(max(retry, minRefusalRetry))
		}
		b.credits[items[i].UserID] = credit
	}
}

// leaseFailureBackoff is how long the proxy paces by its own caps after a
// failed lease call.
func leaseFailureBackoff(err error) time.Duration {
	var statusErr *nodecontrol.StatusError
	if errors.As(err, &statusErr) {
		switch statusErr.Status {
		case http.StatusNotFound, http.StatusNotImplemented:
			return leaseRouteBackoff
		}
		if statusErr.RetryAfter > leaseBackoff {
			return min(statusErr.RetryAfter, maxLeaseBackoff)
		}
	}
	return leaseBackoff
}

package corebackend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// fakeBudgetCore answers lease calls with answer, and records them.
type fakeBudgetCore struct {
	mu     sync.Mutex
	calls  []nodecontrol.DownloadBudgetRequest
	answer func(call int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error)
}

func (f *fakeBudgetCore) LeaseDownloadBudget(_ context.Context, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	call := len(f.calls)
	f.mu.Unlock()
	return f.answer(call, req)
}

func (f *fakeBudgetCore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// grantAll grants every ask up to limit bytes, valid for valid.
func grantAll(limit int, valid time.Duration) func(int, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return func(_ int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		answer := &nodecontrol.DownloadBudgetResponse{ValidMillis: int(valid / time.Millisecond)}
		for _, item := range req.Requests {
			answer.Grants = append(answer.Grants, nodecontrol.DownloadBudgetGrant{UserID: item.UserID, Bytes: min(item.Bytes, limit)})
		}
		return answer, nil
	}
}

var errCoreDown = &nodecontrol.StatusError{Path: nodecontrol.PathProxyDownloadBudget, Status: http.StatusServiceUnavailable}

// TestUnreachableCoreSpendsLeaseThenUsesLocalRate: with the core gone, the
// proxy first spends the bytes it still holds, then reports the rest
// unavailable, which the manager paces at the proxy's own caps, without asking
// the core again until the backoff ends.
func TestUnreachableCoreSpendsLeaseThenUsesLocalRate(t *testing.T) {
	var down atomic.Bool
	core := &fakeBudgetCore{}
	core.answer = func(call int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if down.Load() {
			return nil, errCoreDown
		}
		return grantAll(100_000, 2*time.Second)(call, req)
	}
	budget := NewBudget(core, func() int { return 100_000 })
	ctx := t.Context()
	if err := budget.Wait(ctx, 1, 60_000); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	err := budget.Wait(ctx, 1, 60_000)
	unavailable, ok := errors.AsType[*downloads.BudgetUnavailableError](err)
	if !ok || unavailable.Remaining != 20_000 {
		t.Fatalf("wait past the lease = %v; want 20,000 bytes unavailable after spending the 40,000 held", err)
	}
	calls := core.callCount()
	if err := budget.Wait(ctx, 1, 5_000); !errors.As(err, &unavailable) || unavailable.Remaining != 5_000 {
		t.Fatalf("wait during the backoff = %v", err)
	}
	if core.callCount() != calls {
		t.Fatalf("the core was asked again during the backoff: %d calls, want %d", core.callCount(), calls)
	}

	// Through a manager: a capped transfer runs at the proxy's own rate while
	// the core is down, and without its pace while the core grants.
	const userBPS = 400_000 // burst 100,000
	data := bytes.Repeat([]byte("x"), 300_000)
	timed := func(manager *downloads.BandwidthManager) time.Duration {
		start := time.Now()
		if n, err := io.Copy(io.Discard, manager.ThrottledStreamReader(ctx, bytes.NewReader(data), 9)); err != nil || n != int64(len(data)) {
			t.Fatalf("copied %d, %v", n, err)
		}
		return time.Since(start)
	}
	downCore := &fakeBudgetCore{answer: func(int, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		return nil, errors.New("dial tcp: connection refused")
	}}
	local := NewDownloadBandwidth(downCore)
	local.Reload(0, userBPS)
	if elapsed := timed(local); elapsed < 400*time.Millisecond {
		t.Fatalf("transfer with the core down took %s; want the local %d B/s pace (~500 ms)", elapsed, userBPS)
	}
	upCore := &fakeBudgetCore{answer: grantAll(1_000_000, 2*time.Second)}
	leased := NewDownloadBandwidth(upCore)
	leased.Reload(0, userBPS)
	if elapsed := timed(leased); elapsed > 300*time.Millisecond || upCore.callCount() == 0 {
		t.Fatalf("leased transfer took %s with %d calls; want the core's pace", elapsed, upCore.callCount())
	}
}

// TestBudgetRefusalDoesNotEnableLocalFallback: a core that refuses a lease is
// waited out and asked again; the proxy never paces the bytes itself.
func TestBudgetRefusalDoesNotEnableLocalFallback(t *testing.T) {
	core := &fakeBudgetCore{}
	core.answer = func(call int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if call <= 2 {
			return &nodecontrol.DownloadBudgetResponse{ValidMillis: 2000, Grants: []nodecontrol.DownloadBudgetGrant{{UserID: req.Requests[0].UserID, RetryAfterMillis: 30}}}, nil
		}
		return grantAll(100_000, 2*time.Second)(call, req)
	}
	budget := NewBudget(core, func() int { return 100_000 })
	start := time.Now()
	if err := budget.Wait(t.Context(), 2, 10_000); err != nil {
		t.Fatalf("wait after refusals = %v; want the third lease's bytes", err)
	}
	if elapsed := time.Since(start); core.callCount() != 3 || elapsed < 60*time.Millisecond {
		t.Fatalf("%d calls in %s; want two refusals waited out", core.callCount(), elapsed)
	}

	refusing := &fakeBudgetCore{answer: func(_ int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		return &nodecontrol.DownloadBudgetResponse{ValidMillis: 2000, Grants: []nodecontrol.DownloadBudgetGrant{{UserID: req.Requests[0].UserID, RetryAfterMillis: 20}}}, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	err := NewBudget(refusing, nil).Wait(ctx, 2, 10_000)
	if _, fallback := errors.AsType[*downloads.BudgetUnavailableError](err); fallback || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait on a refusing core = %v; want the transfer's deadline, never a local fallback", err)
	}
}

// TestExpiredCreditCannotBeSpentAfterSeekOrReload: bytes of a lease that has
// ended are not spent by a later read of the account, whether the transfer
// seeked or the client reloaded; nor do they count as held when the core is
// down.
func TestExpiredCreditCannotBeSpentAfterSeekOrReload(t *testing.T) {
	var down atomic.Bool
	core := &fakeBudgetCore{}
	core.answer = func(call int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if down.Load() {
			return nil, errCoreDown
		}
		return grantAll(100_000, 2*time.Second)(call, req)
	}
	budget := NewBudget(core, func() int { return 100_000 })
	clock := &fakeClock{at: time.Now()}
	budget.now = clock.now
	if err := budget.Wait(t.Context(), 3, 10_000); err != nil || core.callCount() != 1 {
		t.Fatalf("first wait = %v, %d calls", err, core.callCount())
	}
	if err := budget.Wait(t.Context(), 3, 10_000); err != nil || core.callCount() != 1 {
		t.Fatalf("wait within the lease = %v, %d calls; want the held bytes", err, core.callCount())
	}
	clock.advance(2*time.Second + time.Millisecond)
	if err := budget.Wait(t.Context(), 3, 10_000); err != nil || core.callCount() != 2 {
		t.Fatalf("wait after the lease ended = %v, %d calls; want a new lease", err, core.callCount())
	}
	clock.advance(2*time.Second + time.Millisecond)
	down.Store(true)
	err := budget.Wait(t.Context(), 3, 10_000)
	if unavailable, ok := errors.AsType[*downloads.BudgetUnavailableError](err); !ok || unavailable.Remaining != 10_000 {
		t.Fatalf("wait with the core down and only expired bytes = %v; want all 10,000 unavailable", err)
	}
}

// fakeClock is a clock tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// TestLeaseNamesItsWait: granted bytes are sent no sooner than the wait the
// core reserved them for.
func TestLeaseNamesItsWait(t *testing.T) {
	core := &fakeBudgetCore{answer: func(_ int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		return &nodecontrol.DownloadBudgetResponse{ValidMillis: 2000, Grants: []nodecontrol.DownloadBudgetGrant{{UserID: req.Requests[0].UserID, Bytes: 50_000, RetryAfterMillis: 80}}}, nil
	}}
	start := time.Now()
	if err := NewBudget(core, nil).Wait(t.Context(), 4, 50_000); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 75*time.Millisecond {
		t.Fatalf("granted bytes released after %s; want the 80 ms the grant names", elapsed)
	}
}

// TestLeasesBatchAccounts: accounts that need bytes while a call is in flight
// share the next call, and an account asks for a lease, not for its read.
func TestLeasesBatchAccounts(t *testing.T) {
	release := make(chan struct{})
	core := &fakeBudgetCore{}
	core.answer = func(call int, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if call == 1 {
			<-release
		}
		return grantAll(1_000_000, 2*time.Second)(call, req)
	}
	budget := NewBudget(core, func() int { return 100_000 })
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	wait := func(user int) {
		defer wg.Done()
		errs <- budget.Wait(t.Context(), user, 1_000)
	}
	wg.Add(1)
	go wait(10)
	waitFor(t, func() bool { return core.callCount() == 1 })
	wg.Add(3)
	for _, user := range []int{11, 12, 13} {
		go wait(user)
	}
	// The three join the pending round before the first call returns.
	waitFor(t, func() bool {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.pending != nil && len(budget.pending.asks) == 3
	})
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if len(core.calls) != 2 || len(core.calls[1].Requests) != 3 {
		t.Fatalf("calls = %+v; want the three later accounts in one call", core.calls)
	}
	for _, item := range core.calls[1].Requests {
		if item.Bytes != 100_000 {
			t.Fatalf("ask = %+v; want a whole lease", item)
		}
	}
}

// waitFor polls cond until it holds, failing the test after five seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatal("condition not reached")
		case <-ticker.C:
		}
	}
}

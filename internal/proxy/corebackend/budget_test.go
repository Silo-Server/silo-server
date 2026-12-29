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
	answer func(req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error)
}

func (f *fakeBudgetCore) LeaseDownloadBudget(_ context.Context, req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return f.answer(req)
}

func (f *fakeBudgetCore) sent() []nodecontrol.DownloadBudgetRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]nodecontrol.DownloadBudgetRequest(nil), f.calls...)
}

// grantUpTo grants every ask up to limit bytes, to send after wait.
func grantUpTo(limit int, wait time.Duration) func(nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return func(req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		return &nodecontrol.DownloadBudgetResponse{Bytes: min(req.Bytes, limit), RetryAfterMillis: int(wait / time.Millisecond)}, nil
	}
}

var errCoreDown = &nodecontrol.StatusError{Path: nodecontrol.PathProxyDownloadBudget, Status: http.StatusServiceUnavailable}

// TestUnreachableCorePacesAtTheProxysOwnCaps: with the core gone the bytes
// are reported unavailable, which the manager paces at the proxy's own caps,
// and the core is not asked again until the backoff ends. A core that leases
// nothing is treated the same.
func TestUnreachableCorePacesAtTheProxysOwnCaps(t *testing.T) {
	var down atomic.Bool
	core := &fakeBudgetCore{}
	core.answer = func(req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if down.Load() {
			return nil, errCoreDown
		}
		return grantUpTo(100_000, 0)(req)
	}
	budget := NewBudget(core)
	ctx := t.Context()
	if err := budget.Wait(ctx, 1, 60_000); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	err := budget.Wait(ctx, 1, 60_000)
	unavailable, ok := errors.AsType[*downloads.BudgetUnavailableError](err)
	if !ok || unavailable.Remaining != 60_000 {
		t.Fatalf("wait with the core down = %v; want 60,000 bytes unavailable", err)
	}
	calls := len(core.sent())
	if err := budget.Wait(ctx, 1, 5_000); !errors.As(err, &unavailable) || unavailable.Remaining != 5_000 {
		t.Fatalf("wait during the backoff = %v", err)
	}
	if len(core.sent()) != calls {
		t.Fatalf("the core was asked again during the backoff: %d calls, want %d", len(core.sent()), calls)
	}
	empty := &fakeBudgetCore{answer: grantUpTo(0, 0)}
	if err := NewBudget(empty).Wait(ctx, 1, 5_000); !errors.As(err, &unavailable) || len(empty.sent()) != 1 {
		t.Fatalf("a core that leases nothing = %v after %d calls; want the bytes unavailable after one", err, len(empty.sent()))
	}

	// Through a manager: a capped transfer runs at the proxy's own rate while
	// the core is down, and without its pace while the core grants.
	const userBPS = 400_000 // burst and lease 100,000
	data := bytes.Repeat([]byte("x"), 300_000)
	timed := func(manager *downloads.BandwidthManager) time.Duration {
		start := time.Now()
		if n, err := io.Copy(io.Discard, manager.ThrottledStreamReader(ctx, bytes.NewReader(data), 9)); err != nil || n != int64(len(data)) {
			t.Fatalf("copied %d, %v", n, err)
		}
		return time.Since(start)
	}
	downCore := &fakeBudgetCore{answer: func(nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		return nil, errors.New("dial tcp: connection refused")
	}}
	local := NewDownloadBandwidth(downCore)
	local.Reload(0, userBPS)
	if elapsed := timed(local); elapsed < 400*time.Millisecond {
		t.Fatalf("transfer with the core down took %s; want the local %d B/s pace (~500 ms)", elapsed, userBPS)
	}
	upCore := &fakeBudgetCore{answer: grantUpTo(1_000_000, 0)}
	leased := NewDownloadBandwidth(upCore)
	leased.Reload(0, userBPS)
	if elapsed := timed(leased); elapsed > 300*time.Millisecond || len(upCore.sent()) != 3 {
		t.Fatalf("leased transfer took %s with %d calls; want the core's pace and one call per lease", elapsed, len(upCore.sent()))
	}
}

// TestThrottledLeaseWaitsAndAsksAgain: a 429 means the core is up and this
// proxy spent its lease budget there, so the transfer waits for the
// Retry-After and asks again. It is not the core being away: the shared cap
// stays in force for this transfer and every other one on the proxy.
func TestThrottledLeaseWaitsAndAsksAgain(t *testing.T) {
	var throttled atomic.Int32
	throttled.Store(1)
	core := &fakeBudgetCore{}
	core.answer = func(req nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
		if throttled.Add(-1) >= 0 {
			return nil, &nodecontrol.StatusError{Path: nodecontrol.PathProxyDownloadBudget, Status: http.StatusTooManyRequests, RetryAfter: 20 * time.Millisecond}
		}
		return grantUpTo(100_000, 0)(req)
	}
	budget := NewBudget(core)
	start := time.Now()
	if err := budget.Wait(t.Context(), 7, 50_000); err != nil {
		t.Fatalf("a throttled lease: %v, want it waited for and paid", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("asked again after %s, before the Retry-After", elapsed)
	}
	if err := budget.Wait(t.Context(), 8, 50_000); err != nil {
		t.Fatalf("the next transfer after a 429: %v, want it paid from the core", err)
	}
	if got := len(core.sent()); got != 3 {
		t.Fatalf("lease calls = %d, want the throttled one, its retry and the next transfer's", got)
	}
}

//go:build !silo_node

package channellogo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A stored logo is served from disk at once while its weekly refresh
// runs, and a refresh that fails leaves it served.
func TestAStoredLogoIsServedWhileItsRefreshRuns(t *testing.T) {
	h := newHarness(t)
	tiny := pngOf(t, 8, 8)
	var failing atomic.Bool
	gate := make(chan struct{})
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			<-gate
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(tiny)
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	// Registered after the host, so it runs before the host closes.
	t.Cleanup(release)
	h.candidates.set("ch", playlistLogo(host.URL+"/a.png"))
	if err := h.getCtx(context.Background(), h.urlOf("ch")); err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	h.advance(RefreshAfter + time.Hour)
	u := h.urlOf("ch")
	if err := h.getCtx(context.Background(), u); err != nil {
		t.Fatalf("the request that starts the refresh: %v", err)
	}
	waitFor(t, "the refresh to reach the host", func() bool { return host.requests.Load() == 2 })
	start := time.Now()
	if err := h.getCtx(context.Background(), u); err != nil {
		t.Fatalf("during the refresh: %v", err)
	}
	if waited := time.Since(start); waited > time.Second {
		t.Errorf("a stored logo waited %v for its refresh", waited)
	}
	release()
	waitFor(t, "the refresh to fail", func() bool {
		h.svc.fetcher.mu.Lock()
		defer h.svc.fetcher.mu.Unlock()
		return len(h.svc.fetcher.jobs) == 0
	})
	if err := h.getCtx(context.Background(), u); err != nil {
		t.Errorf("after the refresh failed: %v", err)
	}
	// And it is still offered: a failed refresh does not hide a stored logo.
	if h.svc.URLs(context.Background(), []string{"ch"})["ch"] == "" {
		t.Error("the stored logo is no longer offered after its refresh failed")
	}
}

// Only requests that cost something are counted against an address's
// budget: a fetch, a read of what a channel names, or a URL this server did
// not sign. Serving a stored logo, or a 304, costs nothing upstream.
func TestOnlyCostlyRequestsSpendTheAddressBudget(t *testing.T) {
	h := newHarnessWith(t, func(c *Config) { c.Budget = Budget{PerSecond: 0.001, Burst: 3} })
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
	for i := range 3 {
		h.candidates.set(fmt.Sprintf("ch%d", i), playlistLogo(fmt.Sprintf("%s/%d.png", host.URL, i)))
	}
	if err := h.getCtx(context.Background(), h.urlOf("ch0")); err != nil {
		t.Fatal(err)
	}
	u := h.urlOf("ch0")
	for range 50 {
		if err := h.getCtx(context.Background(), u); err != nil {
			t.Fatalf("a stored logo: %v", err)
		}
	}
	forged := u[:len(u)-2] + "xx"
	if err := h.getCtx(context.Background(), forged); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("a forged URL: %v", err)
	}
	if err := h.getCtx(context.Background(), h.urlOf("ch1")); err != nil {
		t.Fatalf("the third costly request: %v", err)
	}
	var limited *RateLimitedError
	if err := h.getCtx(context.Background(), h.urlOf("ch2")); !errors.As(err, &limited) || limited.RetryAfter < time.Second {
		t.Errorf("the fourth costly request: %v, want rate limited", err)
	}
	if err := h.getCtx(context.Background(), u); err != nil {
		t.Errorf("a stored logo after the budget is spent: %v", err)
	}
}

// A guide page asks for a logo per row; with stored logos free, a cold page
// of 250 cards and a fast scroll of 500 rows fit the default budget.
func TestTheDefaultBudgetFitsAFastScroll(t *testing.T) {
	b := newBudgets(DefaultBudget, time.Now)
	denied := 0
	start := time.Now()
	for i := range 500 {
		if _, ok := b.admit("192.0.2.1", start.Add(time.Duration(i)*10*time.Millisecond)); !ok {
			denied++
		}
	}
	if denied != 0 {
		t.Errorf("%d of 500 costly requests in 5 s refused", denied)
	}
}

// A request that finds the queue full is refused before anything is
// read.
func TestAFullQueueIsRefusedBeforeAnyRead(t *testing.T) {
	// Hold every fetch slot of one source until service shutdown. The
	// dispatcher can run at any point without draining the waiting jobs.
	var fetching atomic.Int64
	h := newHarnessWith(t, func(c *Config) {
		c.Requests = func(ctx context.Context, _ Candidate) (Request, error) {
			fetching.Add(1)
			<-ctx.Done()
			return Request{}, ctx.Err()
		}
	})
	h.candidates.set("ch", playlistLogo("http://192.0.2.10/a.png"))
	u := h.urlOf("ch")
	h.advance(viewTTL + time.Second)
	for i := range maxPerSource + maxQueued {
		if i == maxPerSource {
			waitFor(t, "the source's fetch slots to fill", func() bool { return fetching.Load() == maxPerSource })
		}
		c := playlistLogo(fmt.Sprintf("http://img-%d.example.test/%d.png", i%maxPerSource, i))
		if _, err := h.svc.fetcher.enqueue(h.svc.signer.digest(c.Address.Reveal()), c, false); err != nil {
			t.Fatalf("enqueue logo %d: %v", i, err)
		}
	}
	before := h.candidates.calls.Load()
	if err := h.getCtx(context.Background(), u); !errors.Is(err, ErrNotReady) {
		t.Errorf("with the queue full: %v", err)
	}
	if n := h.candidates.calls.Load() - before; n != 0 {
		t.Errorf("read the database %d times", n)
	}
}

// At its bound the failure record makes room for a tenth, not one.
func TestTheFailureRecordMakesRoomAtItsBound(t *testing.T) {
	f := newFetcher()
	until := time.Now().Add(time.Hour)
	for i := range maxFailures {
		f.failures[failKey{digest: strconv.Itoa(i)}] = &failed{until: until}
	}
	f.mu.Lock()
	f.recordLocked(failKey{digest: "new"}, "", permanent(codeNotFound))
	n := len(f.failures)
	f.mu.Unlock()
	if n > maxFailures-maxFailures/10+1 {
		t.Errorf("%d failures kept after one more at the bound of %d", n, maxFailures)
	}
}

// A read of the live switch that ends after a settings write does not
// overwrite what the write read.
func TestALaterLiveReadWins(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	svc := New(Config{Dir: t.TempDir() + "/logos", Secret: "s", Candidates: &fakeCandidates{byID: map[string][]Candidate{}},
		LiveEnabled: func(context.Context) (bool, error) {
			switch calls.Add(1) {
			case 1:
				return true, nil // at start
			case 2:
				<-release // a background read, slow, from before the write
				return true, nil
			}
			return false, nil // the write turned live channels off
		}})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	var wg sync.WaitGroup
	wg.Go(func() { svc.readLive(context.Background()) })
	waitFor(t, "the slow read", func() bool { return calls.Load() == 2 })
	wg.Go(func() { svc.SettingsWritten(context.Background()) })
	time.Sleep(50 * time.Millisecond) //nolint:forbidigo // let the write's read start, if it would
	close(release)
	wg.Wait()
	if svc.live() {
		t.Error("the slow read overwrote the settings write")
	}
}

// At its bound the channel view makes room for a few, not by
// forgetting everything.
func TestTheViewMakesRoomGradually(t *testing.T) {
	svc := New(Config{Secret: "s"})
	now := time.Now()
	for i := range maxViews {
		svc.views[strconv.Itoa(i)] = channelView{at: now}
	}
	svc.remember("0", nil, now)
	if n := len(svc.views); n != maxViews {
		t.Errorf("updating a known channel left %d views", n)
	}
	svc.remember("new", nil, now)
	if n := len(svc.views); n < maxViews*9/10 {
		t.Errorf("one more channel left %d views", n)
	}
}

// The settings hook of a service that did not start reads nothing.
func TestAServiceThatDidNotStartReadsNothing(t *testing.T) {
	var calls atomic.Int64
	svc := New(Config{Secret: "s", LiveEnabled: func(context.Context) (bool, error) { calls.Add(1); return true, nil }})
	svc.SettingsWritten(context.Background())
	if calls.Load() != 0 {
		t.Error("read the live switch")
	}
}

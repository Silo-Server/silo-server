package corebackend

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// fakeCore answers authorize with answer (or err), counting the calls. A
// non-nil gate holds every call until it closes.
type fakeCore struct {
	mu     sync.Mutex
	answer func(req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error)
	gate   chan struct{}
	calls  atomic.Int32
	// entered receives once per call, before the gate.
	entered chan struct{}
}

func (c *fakeCore) AuthorizeProxyGrant(ctx context.Context, req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	c.calls.Add(1)
	// The core decides when it is asked; the gate holds its answer back.
	c.mu.Lock()
	answer := c.answer
	c.mu.Unlock()
	if c.entered != nil {
		c.entered <- struct{}{}
	}
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return answer(req)
}

func (c *fakeCore) SyncProxy(context.Context, nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	return nil, errors.New("not served")
}

func (c *fakeCore) RelayPermit(context.Context, nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	return nil, errors.New("not served")
}
func (c *fakeCore) ReportArtifactMissing(context.Context, string) error {
	return errors.New("not served")
}
func (c *fakeCore) LeaseDownloadBudget(context.Context, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return nil, errors.New("not served")
}

// allow answers every request with a grant for its session, from login
// "login-<token>" of user 7, whose token expires at expiresAt (0: unknown).
func allow(expiresAt int64) func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	return func(req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
		return &nodecontrol.ProxyAuthorizeResponse{
			Allow:  true,
			Grant:  &playback.RecipeCard{SessionID: req.PlaybackSessionID, TranscodeTransportID: "tr-" + req.PlaybackSessionID, UserID: 7, InputPath: "/media/" + req.PlaybackSessionID},
			UserID: 7, LoginSessionID: "login-" + req.AccessToken, ExpiresAt: expiresAt,
			Digest: "digest-" + req.PlaybackSessionID, RelayProof: "relay",
		}, nil
	}
}

// refuse answers every request with a refusal of status and code.
func refuse(status int, code string) func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	return func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
		return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: status, Code: code, Message: code}}, nil
	}
}

// clock is a settable test clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Unix(1_800_000_000, 0)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// mustAllow authorizes and checks the grant carries the core's answer. It
// reports with Errorf, so it may run on any goroutine.
func mustAllow(t *testing.T, g *Grants, session, token string) {
	t.Helper()
	grant, refusal := g.AuthorizeGrant(context.Background(), session, token)
	if refusal != nil || grant == nil {
		t.Errorf("authorize %s: refused %+v", session, refusal)
		return
	}
	if grant.Card.SessionID != session || grant.LoginSessionID != "login-"+token || grant.UserID != 7 ||
		grant.Digest != "digest-"+session || grant.RelayProof != "relay" {
		t.Errorf("grant = %+v", grant)
	}
}

// An allowed decision is reused until two seconds after the call started,
// and then asked for again; a call that took time does not lengthen the
// reuse.
func TestGrantCacheReusesAnAllowedDecisionForTwoSeconds(t *testing.T) {
	clk := newClock()
	core := &fakeCore{}
	core.answer = func(req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
		clk.Advance(300 * time.Millisecond) // the call takes 300 ms
		return allow(0)(req)
	}
	g := NewGrants(core, GrantsOptions{Now: clk.Now})
	mustAllow(t, g, "play-1", "token-a")
	clk.Advance(1600 * time.Millisecond) // 1.9 s after the call started
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 1 {
		t.Fatalf("core calls within 2 s = %d, want 1", got)
	}
	clk.Advance(100 * time.Millisecond) // 2.0 s after the call started
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 2 {
		t.Fatalf("core calls after 2 s = %d, want 2", got)
	}
}

// The reuse ends at the access token's expiry when that comes first, and a
// decision for a token already expired is not kept at all.
func TestGrantCacheExpiresAtTheEarlierTokenExpiry(t *testing.T) {
	clk := newClock()
	core := &fakeCore{answer: allow(clk.Now().Add(time.Second).Unix())}
	g := NewGrants(core, GrantsOptions{Now: clk.Now})
	mustAllow(t, g, "play-1", "token-a")
	clk.Advance(999 * time.Millisecond)
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 1 {
		t.Fatalf("core calls before the token expiry = %d, want 1", got)
	}
	clk.Advance(time.Millisecond)
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 2 {
		t.Fatalf("core calls at the token expiry = %d, want 2", got)
	}
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 3 || g.Len() != 0 {
		t.Fatalf("an expired token's decision was kept: calls %d, entries %d", got, g.Len())
	}
}

// Concurrent misses on one key share one core call, and each gets its own
// copy of the grant.
func TestGrantCacheCoalescesConcurrentMisses(t *testing.T) {
	core := &fakeCore{answer: allow(0), gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := NewGrants(core, GrantsOptions{})
	const n = 16
	var wg sync.WaitGroup
	grants := make([]*playback.RecipeCard, n)
	var started sync.WaitGroup
	started.Add(n)
	for i := range n {
		wg.Go(func() {
			started.Done()
			grant, refusal := g.AuthorizeGrant(context.Background(), "play-1", "token-a")
			if refusal != nil {
				t.Errorf("refused: %+v", refusal)
				return
			}
			grants[i] = &grant.Card
		})
	}
	started.Wait()
	<-core.entered
	// Nothing observable says a request has joined the shared call; give
	// them time to. A late one would make a second call and fail the test,
	// never pass it falsely.
	time.Sleep(100 * time.Millisecond) //nolint:forbidigo // see above
	close(core.gate)
	wg.Wait()
	if got := core.calls.Load(); got != 1 {
		t.Fatalf("core calls = %d, want 1", got)
	}
	for i := 1; i < n; i++ {
		if grants[i] == grants[0] {
			t.Fatal("two requests share one grant")
		}
	}
	// A waiter that goes away is answered at once, retryably, and does not
	// cancel the shared call.
	core.gate = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *nodecontrol.ProxyGrantRefusal, 1)
	go func() {
		_, refusal := g.AuthorizeGrant(ctx, "play-2", "token-a")
		if refusal == nil {
			done <- nil
			return
		}
		done <- &nodecontrol.ProxyGrantRefusal{Status: refusal.Status}
	}()
	<-core.entered
	cancel()
	if r := <-done; r == nil || r.Status != http.StatusServiceUnavailable {
		t.Fatalf("canceled waiter got %+v, want 503", r)
	}
	close(core.gate)
}

// No answer is kept unless the core allowed it: a refusal and a core that
// could not decide are asked again next time, the last as a retryable 503.
func TestGrantCacheNeverRetainsARefusalOrUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error)
		status int
		code   string
		retry  int
	}{
		{"no grant", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: http.StatusNotFound, Code: "playback_session_not_found", Message: "Playback session not found"}}, nil
		}, http.StatusNotFound, "playback_session_not_found", 0},
		{"session ended", refuse(http.StatusGone, "playback_session_ended"), http.StatusGone, "playback_session_ended", 0},
		{"route unbound", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: http.StatusConflict, Code: "playback_route_unbound"}}, nil
		}, http.StatusConflict, "playback_route_unbound", 0},
		{"viewer store down", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: http.StatusServiceUnavailable, Code: "service_unavailable", RetryAfter: 5}}, nil
		}, http.StatusServiceUnavailable, "service_unavailable", 5},
		{"core 503", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return nil, &nodecontrol.StatusError{Path: nodecontrol.PathProxyAuthorize, Status: http.StatusServiceUnavailable, RetryAfter: 1500 * time.Millisecond}
		}, http.StatusServiceUnavailable, "service_unavailable", 2},
		{"core rate limit", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return nil, &nodecontrol.StatusError{Path: nodecontrol.PathProxyAuthorize, Status: http.StatusTooManyRequests}
		}, http.StatusServiceUnavailable, "service_unavailable", 1},
		{"transport error", func(nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
			return nil, errors.New("dial tcp: connection refused")
		}, http.StatusServiceUnavailable, "service_unavailable", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := &fakeCore{answer: tc.answer}
			g := NewGrants(core, GrantsOptions{})
			for range 2 {
				grant, refusal := g.AuthorizeGrant(context.Background(), "play-1", "token-a")
				if grant != nil || refusal == nil || refusal.Status != tc.status || refusal.Code != tc.code || refusal.RetryAfter != tc.retry {
					t.Fatalf("answer = %+v %+v, want %d %s retry %d", grant, refusal, tc.status, tc.code, tc.retry)
				}
			}
			if got := core.calls.Load(); got != 2 || g.Len() != 0 {
				t.Fatalf("core calls = %d, grants %d; want 2 and none kept", got, g.Len())
			}
			// The next allowed answer is served and kept.
			core.mu.Lock()
			core.answer = allow(0)
			core.mu.Unlock()
			mustAllow(t, g, "play-1", "token-a")
			mustAllow(t, g, "play-1", "token-a")
			if got := core.calls.Load(); got != 3 {
				t.Fatalf("core calls after recovery = %d, want 3", got)
			}
		})
	}
}

// Another login's token, and another playback session under the same token,
// are other keys.
func TestGrantCacheSeparatesLoginTokensAndPlaybackSessions(t *testing.T) {
	core := &fakeCore{answer: allow(0)}
	g := NewGrants(core, GrantsOptions{})
	mustAllow(t, g, "play-1", "token-a")
	mustAllow(t, g, "play-1", "token-b")
	mustAllow(t, g, "play-2", "token-a")
	mustAllow(t, g, "play-1", "token-a")
	if got := core.calls.Load(); got != 3 {
		t.Fatalf("core calls = %d, want 3", got)
	}
	// A request may not change the cached grant another one is served.
	grant, _ := g.AuthorizeGrant(context.Background(), "play-1", "token-a")
	grant.Card.InputPath = "/etc/passwd"
	again, _ := g.AuthorizeGrant(context.Background(), "play-1", "token-a")
	if again.Card.InputPath != "/media/play-1" {
		t.Fatalf("cached grant changed to %q", again.Card.InputPath)
	}
}

type entryKey struct{ session, token string }

var allEntryKeys = []entryKey{{"play-1", "token-a"}, {"play-2", "token-a"}, {"play-3", "token-b"}}

// Each invalidation drops what it names, and only that.
func TestGrantCacheInvalidationDropsTheNamedEntries(t *testing.T) {
	fill := func(t *testing.T) (*Grants, *fakeCore) {
		core := &fakeCore{answer: allow(0)}
		g := NewGrants(core, GrantsOptions{})
		mustAllow(t, g, "play-1", "token-a")
		mustAllow(t, g, "play-2", "token-a")
		mustAllow(t, g, "play-3", "token-b")
		return g, core
	}
	for _, tc := range []struct {
		name       string
		invalidate func(*Grants)
		dropped    []entryKey
	}{
		{"session", func(g *Grants) { g.InvalidateSessions("play-1") }, []entryKey{{"play-1", "token-a"}}},
		{"transport", func(g *Grants) { g.InvalidateSessions("tr-play-2") }, []entryKey{{"play-2", "token-a"}}},
		{"login", func(g *Grants) { g.InvalidateLogin(7, "login-token-a") }, []entryKey{{"play-1", "token-a"}, {"play-2", "token-a"}}},
		{"login of another user", func(g *Grants) { g.InvalidateLogin(8, "login-token-a") }, nil},
		{"stale digest", func(g *Grants) { g.InvalidateGrant("play-3", "digest-play-3") }, []entryKey{{"play-3", "token-b"}}},
		{"replaced digest", func(g *Grants) { g.InvalidateGrant("play-3", "an-older-digest") }, nil},
		{"sync answer", func(g *Grants) {
			g.Invalidate(nodecontrol.ProxySyncResponse{
				Denied:        []string{"play-1"},
				RevokedLogins: []nodecontrol.ProxyLogin{{UserID: 7, LoginSessionID: "login-token-b"}},
			})
		}, []entryKey{{"play-1", "token-a"}, {"play-3", "token-b"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, core := fill(t)
			tc.invalidate(g)
			dropped := map[entryKey]bool{}
			for _, key := range tc.dropped {
				dropped[key] = true
			}
			for _, key := range allEntryKeys {
				before := core.calls.Load()
				mustAllow(t, g, key.session, key.token)
				if asked := core.calls.Load() != before; asked != dropped[key] {
					t.Errorf("%v: core asked again = %v, want %v", key, asked, dropped[key])
				}
			}
		})
	}
}

// Snapshot and Logins list what the cache holds, once each, for the sync.
func TestGrantCacheListsItsGrantsAndLogins(t *testing.T) {
	clk := newClock()
	core := &fakeCore{answer: allow(0)}
	g := NewGrants(core, GrantsOptions{Now: clk.Now})
	mustAllow(t, g, "play-1", "token-a")
	mustAllow(t, g, "play-2", "token-a")
	if got := len(g.Snapshot()); got != 2 {
		t.Fatalf("snapshot = %v", g.Snapshot())
	}
	if got := g.Logins(); len(got) != 1 || got[0] != (nodecontrol.ProxyLogin{UserID: 7, LoginSessionID: "login-token-a"}) {
		t.Fatalf("logins = %v", got)
	}
	clk.Advance(2 * time.Second)
	if got := g.Snapshot(); len(got) != 0 || g.Len() != 0 {
		t.Fatalf("expired grants listed: %v", got)
	}
}

// The cache keeps at most MaxEntries grants and MaxBytes bytes, dropping
// the oldest first.
func TestGrantCacheIsBounded(t *testing.T) {
	core := &fakeCore{answer: allow(0)}
	g := NewGrants(core, GrantsOptions{MaxEntries: 2})
	mustAllow(t, g, "play-1", "token-a")
	mustAllow(t, g, "play-2", "token-a")
	mustAllow(t, g, "play-3", "token-a")
	if g.Len() != 2 {
		t.Fatalf("entries = %d, want 2", g.Len())
	}
	before := core.calls.Load()
	mustAllow(t, g, "play-3", "token-a")
	mustAllow(t, g, "play-2", "token-a")
	if core.calls.Load() != before {
		t.Fatal("a newer entry was evicted")
	}
	mustAllow(t, g, "play-1", "token-a")
	if core.calls.Load() != before+1 {
		t.Fatal("the oldest entry was kept")
	}

	small := NewGrants(&fakeCore{answer: allow(0)}, GrantsOptions{MaxBytes: 64})
	mustAllow(t, small, "play-1", "token-a")
	if small.Len() != 0 {
		t.Fatal("a grant over the byte bound was kept")
	}
}

// playbackCard is the fixture's grant for session, running on transport.
func playbackCard(session, transport string) playback.RecipeCard {
	card := proxyauthtest.Card(session, "/media/movie.mkv")
	card.TranscodeTransportID = transport
	return card
}

// mustRefuse authorizes and requires a refusal of status.
func mustRefuse(t *testing.T, g *Grants, session, token string, status int) *proxy.GrantRefusal {
	t.Helper()
	grant, refusal := g.AuthorizeGrant(t.Context(), session, token)
	if grant != nil || refusal == nil || refusal.Status != status {
		t.Fatalf("authorize %s as %s = %+v %+v, want %d", session, token, grant, refusal, status)
	}
	return refusal
}

// Only so many authorize calls are in flight: a request past the bound is
// answered 503 with Retry-After at once, without a call, and is served once
// a call has ended.
func TestAuthorizeCallsInFlightAreBounded(t *testing.T) {
	core := &fakeCore{answer: allow(0), gate: make(chan struct{}), entered: make(chan struct{}, 8)}
	g := NewGrants(core, GrantsOptions{MaxCalls: 2})
	done := make(chan struct{}, 2)
	for i := range 2 {
		go func() {
			mustAllow(t, g, "play-"+strconv.Itoa(i), "token-a")
			done <- struct{}{}
		}()
	}
	<-core.entered
	<-core.entered
	refusal := mustRefuse(t, g, "play-9", "token-a", http.StatusServiceUnavailable)
	if refusal.RetryAfter != 1 || core.calls.Load() != 2 {
		t.Fatalf("past the bound = %+v after %d calls, want 503 Retry-After 1 and no third call", refusal, core.calls.Load())
	}
	close(core.gate)
	<-done
	<-done
	mustAllow(t, g, "play-9", "token-a")
}

// A session the revocation sync has denied is refused on the grant routes
// without asking the core, and so is a grant whose own session or transport
// it denied, whatever the core's authorize answers meanwhile.
func TestKilledSessionIsRefusedOnTheGrantRoutes(t *testing.T) {
	core := newSyncCore()
	core.authorizesDenied = true
	core.cards["play-1"] = playbackCard("play-1", "transport-1")
	core.cards["play-2"] = playbackCard("play-2", "transport-2")
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants})
	grants.SetKillList(rev)

	if grant, refusal := grants.AuthorizeGrant(t.Context(), "play-1", "token"); grant == nil {
		t.Fatalf("a standing session was refused: %+v", refusal)
	}
	core.set(func(c *syncCore) { c.denied["play-1"], c.denied["transport-2"] = true, true })
	// The sync learns of both: play-1 from its cached grant, transport-2
	// from a token route's use.
	if rev.Denied("play-2", "transport-2") {
		t.Fatal("a transport no sync has denied was refused")
	}
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := core.authorizeCalls.Load()
	refusal := mustRefuse(t, grants, "play-1", "token", http.StatusGone)
	if refusal.Code != "playback_session_ended" || core.authorizeCalls.Load() != before {
		t.Fatalf("a killed session = %+v after %d more calls, want playback_session_ended without a call", refusal, core.authorizeCalls.Load()-before)
	}
	// The request names a session that stands; its grant's transport does
	// not, which only the answer shows.
	mustRefuse(t, grants, "play-2", "token", http.StatusGone)
	mustRefuse(t, grants, "play-2", "token", http.StatusGone)
}

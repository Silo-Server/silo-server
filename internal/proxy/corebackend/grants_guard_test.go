package corebackend

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// playbackCard is the fixture's grant for session, running on transport.
func playbackCard(session, transport string) playback.RecipeCard {
	card := proxyauthtest.Card(session, "/media/movie.mkv")
	card.TranscodeTransportID = transport
	return card
}

// mustRefuse authorizes and requires a refusal of status.
func mustRefuse(t *testing.T, g *Grants, ctx context.Context, session, token string, status int) *proxy.GrantRefusal {
	t.Helper()
	grant, refusal := g.AuthorizeGrant(ctx, session, token)
	if grant != nil || refusal == nil || refusal.Status != status {
		t.Fatalf("authorize %s as %s = %+v %+v, want %d", session, token, grant, refusal, status)
	}
	return refusal
}

// A token the core refused is answered again without the core, however
// often it is sent, for at most two seconds and never as allowed: the first
// request after that asks the core, and once the core allows the key the
// refusal is gone. Other tokens and sessions are other keys.
func TestRefusedTokenIsAnsweredAgainWithoutTheCore(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusGone} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			clk := newClock()
			core := &fakeCore{answer: refuse(status, "refused")}
			// The proxy's own setting is far longer than a refusal is kept.
			g := NewGrants(core, GrantsOptions{Now: clk.Now, CacheMillis: func() int { return 60_000 }})
			for range 200 {
				if refusal := mustRefuse(t, g, t.Context(), "play-1", "junk", status); refusal.Code != "refused" {
					t.Fatalf("refusal = %+v, want the core's", refusal)
				}
			}
			if got := core.calls.Load(); got != 1 || g.Len() != 0 {
				t.Fatalf("core calls = %d for 200 requests of one refused token, grants kept %d; want 1 and none", got, g.Len())
			}
			// Another token, and the same token for another session.
			mustRefuse(t, g, t.Context(), "play-1", "other", status)
			mustRefuse(t, g, t.Context(), "play-2", "junk", status)
			if got := core.calls.Load(); got != 3 {
				t.Fatalf("core calls = %d, want one per key", got)
			}

			clk.Advance(DefaultRefusalCacheMillis*time.Millisecond - time.Millisecond)
			mustRefuse(t, g, t.Context(), "play-1", "junk", status)
			if got := core.calls.Load(); got != 3 {
				t.Fatalf("core asked again within the refusal's two seconds (%d calls)", got)
			}
			clk.Advance(time.Millisecond)
			core.mu.Lock()
			core.answer = allow(2000, 0)
			core.mu.Unlock()
			mustAllow(t, g, "play-1", "junk")
			mustAllow(t, g, "play-1", "junk")
			if got := core.calls.Load(); got != 4 {
				t.Fatalf("core calls = %d, want the allowed answer asked for once and kept", got)
			}
		})
	}
}

// The core allowing a key ends a refusal kept for it at once, and a strict
// proxy keeps no refusal at all.
func TestRefusalCacheYieldsToAnAllowAndToStrictMode(t *testing.T) {
	clk := newClock()
	core := &fakeCore{answer: allow(2000, 0)}
	g := NewGrants(core, GrantsOptions{Now: clk.Now})
	key := grantKey{session: "play-1"}
	g.refused.put(key, proxy.GrantRefusal{Status: http.StatusUnauthorized}, clk.Now().Add(time.Hour), clk.Now())
	if !g.store(key, &proxy.AuthorizedGrant{}, clk.Now().Add(time.Second), g.generation.Load()) {
		t.Fatal("grant not kept")
	}
	if _, kept := g.refused.get(key, clk.Now()); kept {
		t.Fatal("a refusal outlived the core allowing its key")
	}

	strict := NewGrants(&fakeCore{answer: refuse(http.StatusUnauthorized, "unauthorized")}, GrantsOptions{CacheMillis: func() int { return 0 }})
	for range 3 {
		mustRefuse(t, strict, t.Context(), "play-1", "junk", http.StatusUnauthorized)
	}
	if core := strict.core.(*fakeCore); core.calls.Load() != 3 || strict.refused.len() != 0 { //nolint:errcheck,forcetypeassert // the fake above
		t.Fatalf("strict mode: %d calls, %d refusals kept; want 3 and none", core.calls.Load(), strict.refused.len())
	}
}

// The refusals kept are bounded, the oldest dropped first, and an oversized
// session id is not kept at all.
func TestRefusalCacheIsBounded(t *testing.T) {
	clk := newClock()
	var kept refusals
	deadline := clk.Now().Add(time.Second)
	for i := range maxRefusals + 10 {
		kept.put(grantKey{session: strconv.Itoa(i)}, proxy.GrantRefusal{Status: http.StatusUnauthorized}, deadline, clk.Now())
	}
	if n := kept.len(); n > maxRefusals {
		t.Fatalf("%d refusals kept, want at most %d", n, maxRefusals)
	}
	if _, ok := kept.get(grantKey{session: "0"}, clk.Now()); ok {
		t.Fatal("the oldest refusal survived the bound")
	}
	if _, ok := kept.get(grantKey{session: strconv.Itoa(maxRefusals + 9)}, clk.Now()); !ok {
		t.Fatal("the newest refusal was not kept")
	}
	long := grantKey{session: string(make([]byte, maxRefusalSessionBytes+1))}
	kept.put(long, proxy.GrantRefusal{Status: http.StatusUnauthorized}, deadline, clk.Now())
	if _, ok := kept.get(long, clk.Now()); ok {
		t.Fatal("a refusal with an oversized session id was kept")
	}
}

// Only so many authorize calls are in flight: a request past the bound is
// answered 503 with Retry-After at once, without a call, and is served once
// a call has ended.
func TestAuthorizeCallsInFlightAreBounded(t *testing.T) {
	for _, strict := range []bool{false, true} {
		core := &fakeCore{answer: allow(2000, 0), gate: make(chan struct{}), entered: make(chan struct{}, 8)}
		opts := GrantsOptions{MaxCalls: 2}
		if strict {
			opts.CacheMillis = func() int { return 0 }
		}
		g := NewGrants(core, opts)
		done := make(chan struct{}, 2)
		for i := range 2 {
			go func() {
				mustAllow(t, g, "play-"+strconv.Itoa(i), "token-a")
				done <- struct{}{}
			}()
		}
		<-core.entered
		<-core.entered
		refusal := mustRefuse(t, g, t.Context(), "play-9", "token-a", http.StatusServiceUnavailable)
		if refusal.RetryAfter != 1 || core.calls.Load() != 2 {
			t.Fatalf("strict %v: past the bound = %+v after %d calls, want 503 Retry-After 1 and no third call", strict, refusal, core.calls.Load())
		}
		close(core.gate)
		<-done
		<-done
		mustAllow(t, g, "play-9", "token-a")
	}
}

func fromClient(t *testing.T, ip string) context.Context {
	t.Helper()
	return clientip.SetContext(t.Context(), ip)
}

// One client address may start only so many authorize calls: past its
// budget a request the proxy has no decision for is answered 429 without a
// call, while other addresses, and requests answered from the cache, are
// not held up. The budget refills with time.
func TestClientAddressBudgetOfAuthorizeCalls(t *testing.T) {
	clk := newClock()
	core := &fakeCore{}
	core.answer = func(req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
		if req.AccessToken == "viewer" {
			return allow(2000, 0)(req)
		}
		return refuse(http.StatusUnauthorized, "unauthorized")(req)
	}
	g := NewGrants(core, GrantsOptions{Now: clk.Now, ClientMissRate: 2, ClientMissBurst: 3})
	flooder, viewer := fromClient(t, "203.0.113.9"), fromClient(t, "198.51.100.7")

	for i := range 3 {
		mustRefuse(t, g, flooder, "play-1", "junk-"+strconv.Itoa(i), http.StatusUnauthorized)
	}
	for i := 3; i < 50; i++ {
		refusal := mustRefuse(t, g, flooder, "play-1", "junk-"+strconv.Itoa(i), http.StatusTooManyRequests)
		if refusal.RetryAfter != 1 || refusal.Code != "rate_limit_exceeded" {
			t.Fatalf("past the budget = %+v, want rate_limit_exceeded with Retry-After 1", refusal)
		}
	}
	if got := core.calls.Load(); got != 3 {
		t.Fatalf("core calls = %d for a flood from one address, want its burst of 3", got)
	}
	// Another address is authorized, and its cached grant costs it nothing.
	for range 10 {
		if grant, refusal := g.AuthorizeGrant(viewer, "play-1", "viewer"); grant == nil {
			t.Fatalf("a viewer at another address was refused during the flood: %+v", refusal)
		}
	}
	if got := core.calls.Load(); got != 4 {
		t.Fatalf("core calls = %d, want one for the viewer's ten requests", got)
	}
	// One second refills two calls.
	clk.Advance(time.Second)
	mustRefuse(t, g, flooder, "play-1", "later-1", http.StatusUnauthorized)
	mustRefuse(t, g, flooder, "play-1", "later-2", http.StatusUnauthorized)
	mustRefuse(t, g, flooder, "play-1", "later-3", http.StatusTooManyRequests)
}

// The address a request is counted under is the client's own: an IPv6
// client by its /64, and not at all when the address is whatever forwarded
// the request (a private or loopback peer, or a forwarder the resolver
// could not see behind), which every viewer behind it shares.
func TestClientAddressOfARequest(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.9":         "203.0.113.9",
		"::ffff:203.0.113.9":  "203.0.113.9",
		"2001:db8:1:2:3:4::5": "2001:db8:1:2::/64",
		"2001:db8:1:2::9":     "2001:db8:1:2::/64",
		"10.0.0.7":            "",
		"172.18.0.2":          "",
		"192.168.1.20":        "",
		"100.104.1.6":         "",
		"127.0.0.1":           "",
		"::1":                 "",
		"fd00::1":             "",
		"fe80::1":             "",
		"":                    "",
		"not-an-address":      "",
	} {
		if got := clientOf(clientip.SetContext(t.Context(), ip)); got != want {
			t.Errorf("client of %q = %q, want %q", ip, got, want)
		}
	}
	if got := clientOf(t.Context()); got != "" {
		t.Errorf("client without a resolver = %q, want none", got)
	}

	// Uncounted addresses are never limited.
	core := &fakeCore{answer: refuse(http.StatusUnauthorized, "unauthorized")}
	g := NewGrants(core, GrantsOptions{ClientMissRate: 1, ClientMissBurst: 1})
	for i := range 5 {
		mustRefuse(t, g, fromClient(t, "172.18.0.2"), "play-1", "junk-"+strconv.Itoa(i), http.StatusUnauthorized)
	}
	// And the counted ones are bounded in number: past the bound a new
	// address is allowed uncounted.
	budget := clientBudget{rate: 1, burst: 1}
	now := time.Unix(1_800_000_000, 0)
	for i := range maxClientBuckets + 5 {
		if !budget.allow("client-"+strconv.Itoa(i), now) {
			t.Fatalf("address %d refused its first call", i)
		}
	}
	if len(budget.buckets) > maxClientBuckets {
		t.Fatalf("%d addresses counted, want at most %d", len(budget.buckets), maxClientBuckets)
	}
}

// A session the revocation sync has denied is refused on the grant routes
// without asking the core, and so is a grant whose own session or transport
// it denied: the core's deny lookup is cached and fails open, so its
// authorize can still allow what its sync has denied.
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
	if _, err := rev.Check(t.Context(), "play-2", "transport-2"); err != nil {
		t.Fatal(err)
	}
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := core.authorizeCalls.Load()
	refusal := mustRefuse(t, grants, t.Context(), "play-1", "token", http.StatusGone)
	if refusal.Code != "playback_session_ended" || core.authorizeCalls.Load() != before {
		t.Fatalf("a killed session = %+v after %d more calls, want playback_session_ended without a call", refusal, core.authorizeCalls.Load()-before)
	}
	// The request names a session that stands; its grant's transport does
	// not, which only the answer shows.
	mustRefuse(t, grants, t.Context(), "play-2", "token", http.StatusGone)
	mustRefuse(t, grants, t.Context(), "play-2", "token", http.StatusGone)
}

package corebackend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/playbacktest"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// syncCore is a core that authorizes every grant (for session ids it holds a
// card for) and answers sync from what it has revoked: denied ids, revoked
// logins and replanned grants. It records every sync request.
type syncCore struct {
	mu        sync.Mutex
	cards     map[string]playback.RecipeCard
	denied    map[string]bool
	revoked   map[nodecontrol.ProxyLogin]bool
	digests   map[string]string // session -> current digest; absent = the authorize answer's
	syncErr   error
	requests  []nodecontrol.ProxySyncRequest
	syncCalls atomic.Int32
	// gate, when set, holds every sync call until it closes; entered
	// receives once per call before the gate.
	gate    chan struct{}
	entered chan struct{}
	// authorizeGate holds authorize calls the same way.
	authorizeGate    chan struct{}
	authorizeEntered chan struct{}
	// authorizesDenied makes authorize allow a session sync denies, as a
	// core whose cached deny lookup has not caught up does.
	authorizesDenied bool
	authorizeCalls   atomic.Int32
}

func newSyncCore() *syncCore {
	return &syncCore{
		cards: map[string]playback.RecipeCard{}, denied: map[string]bool{},
		revoked: map[nodecontrol.ProxyLogin]bool{}, digests: map[string]string{},
	}
}

func (c *syncCore) AuthorizeProxyGrant(ctx context.Context, req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	c.authorizeCalls.Add(1)
	if c.authorizeEntered != nil {
		c.authorizeEntered <- struct{}{}
	}
	if c.authorizeGate != nil {
		select {
		case <-c.authorizeGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	card, ok := c.cards[req.PlaybackSessionID]
	if !ok {
		return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: http.StatusNotFound, Code: "playback_session_not_found"}}, nil
	}
	if c.denied[req.PlaybackSessionID] && !c.authorizesDenied {
		return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{Status: http.StatusGone, Code: "playback_session_ended"}}, nil
	}
	return &nodecontrol.ProxyAuthorizeResponse{
		Allow: true, Grant: &card, UserID: card.UserID, LoginSessionID: "login-" + req.AccessToken,
		CacheMillis: 60_000, Digest: "digest-" + req.PlaybackSessionID,
		RelayProof: "relay", DeliveryProof: "delivery-" + req.PlaybackSessionID,
	}, nil
}

func (c *syncCore) SyncProxy(ctx context.Context, req nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	c.syncCalls.Add(1)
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
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	if c.syncErr != nil {
		return nil, c.syncErr
	}
	answer := &nodecontrol.ProxySyncResponse{}
	for _, id := range slices.Concat(req.Sessions, req.Transports) {
		if c.denied[id] {
			answer.Denied = append(answer.Denied, id)
		}
	}
	for _, login := range req.Logins {
		if c.revoked[login] {
			answer.RevokedLogins = append(answer.RevokedLogins, login)
		}
	}
	for _, grant := range req.Grants {
		if current, ok := c.digests[grant.SessionID]; ok && current != grant.Digest {
			answer.StaleGrants = append(answer.StaleGrants, grant)
		}
	}
	return answer, nil
}

func (c *syncCore) RelayPermit(context.Context, nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	return nil, errors.New("not served")
}

func (c *syncCore) ReportArtifactMissing(context.Context, string) error {
	return errors.New("not served")
}

func (c *syncCore) LeaseDownloadBudget(context.Context, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return nil, errors.New("not served")
}

func (c *syncCore) set(fn func(c *syncCore)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

func (c *syncCore) lastRequest() nodecontrol.ProxySyncRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.requests) == 0 {
		return nodecontrol.ProxySyncRequest{}
	}
	return c.requests[len(c.requests)-1]
}

// proxyRuntime is a proxy's configuration: an optional shared secret (for
// token routes in these tests) and its row id.
type proxyRuntime struct{ cfg *config.Config }

func (r proxyRuntime) Config() *config.Config            { return r.cfg }
func (r proxyRuntime) NodeRowID() (int, bool)            { return proxyauthtest.ProxyID, true }
func (r proxyRuntime) ForceReload(context.Context) error { return nil }

const tokenSecret = "revocations-test-secret"

// keyOnlyProxy is a proxy server wired as a key-only proxy is: grants and
// token-route admission from the core, one open-stream registry shared with
// the revocation sync, and a reporting tracker. Its token routes verify
// HS256 tokens under tokenSecret.
type keyOnlyProxy struct {
	core    *syncCore
	grants  *Grants
	streams *playback.OpenStreams
	rev     *Revocations
	tracker *nodesessions.Tracker
	srv     *proxy.Server
	http    *httptest.Server
}

func newKeyOnlyProxy(t *testing.T, core *syncCore) *keyOnlyProxy {
	t.Helper()
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = tokenSecret
	p := &keyOnlyProxy{core: core, streams: playback.NewOpenStreams()}
	p.grants = NewGrants(core, GrantsOptions{})
	p.rev = NewRevocations(core, RevocationsOptions{Grants: p.grants, Streams: p.streams})
	p.tracker = nodesessions.NewReportingTracker("http://proxy-11", "proxy-11", "proxy")
	p.srv = proxy.NewServer(proxyRuntime{cfg: cfg}, p.tracker)
	p.srv.SetGrantAuthorizer(p.grants)
	p.srv.SetPlaybackAdmission(p.rev)
	p.srv.SetOpenStreams(p.streams)
	p.http = httptest.NewServer(p.srv.Handler())
	t.Cleanup(p.http.Close)
	return p
}

// openStalled opens a /stream/v3 direct play of size bytes as bearer and
// stops reading; see playbacktest.OpenStalled.
func (p *keyOnlyProxy) openStalled(t *testing.T, session, bearer string, size int64) func() bool {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.http.URL+"/stream/v3/"+session, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	return playbacktest.OpenStalled(t, p.http.Client(), req, size)
}

func directToken(t *testing.T, session, path string) string {
	t.Helper()
	token, err := streamtoken.Sign(streamtoken.Claims{SessionID: session, MediaPath: path, PlayMethod: string(playback.PlayDirect)}, tokenSecret, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// get answers a GET of path with its status and Retry-After.
func (p *keyOnlyProxy) get(t *testing.T, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.http.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// A login revoked at the core cuts the /stream/v3 response it authorized
// with the next sync, and only that login's: a response of another login
// keeps serving and its login keeps being reconciled. The response's
// session is reported with its grant's delivery proof.
func TestRevokedLoginCutsOpenV3ResponseWithinOneSync(t *testing.T) {
	const size = 64 << 20
	path := playbacktest.SparseMedia(t, "movie.mp4", size)
	core := newSyncCore()
	core.cards["play-a"] = proxyauthtest.Card("play-a", path)
	core.cards["play-b"] = proxyauthtest.Card("play-b", path)
	p := newKeyOnlyProxy(t, core)

	brokenA := p.openStalled(t, "play-a", "a", size)
	p.openStalled(t, "play-b", "b", size)

	report := p.tracker.ReportSnapshot()
	proofs := map[string]string{}
	for _, session := range report.Sessions {
		proofs[session.SessionID] = session.DeliveryProof
	}
	if proofs["play-a"] != "delivery-play-a" || proofs["play-b"] != "delivery-play-b" {
		t.Fatalf("reported delivery proofs %v, want each grant's", proofs)
	}

	revoked := nodecontrol.ProxyLogin{UserID: proxyauthtest.UserID, LoginSessionID: "login-a"}
	core.set(func(c *syncCore) { c.revoked[revoked] = true })
	if err := p.rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !brokenA() {
		t.Fatal("the revoked login's open response was not cut")
	}
	if !slices.Contains(core.lastRequest().Logins, revoked) {
		t.Fatalf("sync listed logins %v, want the open response's", core.lastRequest().Logins)
	}
	remaining := p.streams.Logins()
	if len(remaining) != 1 || remaining[0].LoginSessionID != "login-b" {
		t.Fatalf("open logins after the sync %v, want login-b's alone", remaining)
	}
	// Its cached grant is gone: the next request asks the core again.
	for _, grant := range p.grants.Snapshot() {
		if grant.SessionID == "play-a" {
			t.Fatal("the revoked login's grant is still cached")
		}
	}
}

// A session the core ended is refused at once from then on and its open
// responses are cut, and the grant cached for it is dropped; a token route
// asks the core nothing more for it.
func TestEndedSessionIsKilledAndItsGrantDropped(t *testing.T) {
	core := newSyncCore()
	core.cards["play-1"] = proxyauthtest.Card("play-1", "/media/movie.mkv")
	core.cards["play-2"] = proxyauthtest.Card("play-2", "/media/movie.mkv")
	streams := playback.NewOpenStreams()
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants, Streams: streams})

	if denied, err := rev.Check(t.Context(), "play-1", "play-1"); err != nil || denied {
		t.Fatalf("first use = %v %v, want admitted", denied, err)
	}
	for _, session := range []string{"play-1", "play-2"} {
		if _, refusal := grants.AuthorizeGrant(t.Context(), session, "token"); refusal != nil {
			t.Fatalf("authorize %s: %+v", session, refusal)
		}
	}
	cut, release := streams.Watch(playback.OpenStream{SessionID: "play-1"})
	defer release()

	core.set(func(c *syncCore) { c.denied["play-1"] = true })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cut:
	default:
		t.Fatal("the ended session's open response was not cut")
	}
	if got := grants.Snapshot(); len(got) != 1 || got[0].SessionID != "play-2" {
		t.Fatalf("cached grants %v, want play-2's alone", got)
	}
	calls := core.syncCalls.Load()
	if denied, err := rev.Check(t.Context(), "play-1", "play-1"); err != nil || !denied {
		t.Fatalf("check after the sync = %v %v, want denied", denied, err)
	}
	if core.syncCalls.Load() != calls {
		t.Fatal("a killed session was checked with the core again")
	}
	// The kill list is not sent again: its responses are already cut.
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(core.lastRequest().Sessions, "play-1") {
		t.Fatal("a killed id was listed again")
	}
}

// A grant the core replanned drops only that cached entry: the session is
// not refused, its open responses keep serving, and the other grants stay.
func TestStaleGrantDigestDropsOnlyThatEntry(t *testing.T) {
	core := newSyncCore()
	core.cards["play-1"] = proxyauthtest.Card("play-1", "/media/movie.mkv")
	core.cards["play-2"] = proxyauthtest.Card("play-2", "/media/movie.mkv")
	streams := playback.NewOpenStreams()
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants, Streams: streams})
	for _, session := range []string{"play-1", "play-2"} {
		if _, refusal := grants.AuthorizeGrant(t.Context(), session, "token"); refusal != nil {
			t.Fatalf("authorize %s: %+v", session, refusal)
		}
	}
	cut, release := streams.Watch(playback.OpenStream{SessionID: "play-1"})
	defer release()

	core.set(func(c *syncCore) { c.digests["play-1"] = "digest-after-the-replan" })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := grants.Snapshot(); len(got) != 1 || got[0].SessionID != "play-2" {
		t.Fatalf("cached grants %v, want play-2's alone", got)
	}
	select {
	case <-cut:
		t.Fatal("a replanned grant cut the session's open response")
	default:
	}
	if denied, err := rev.Check(t.Context(), "play-1", "play-1"); err != nil || denied {
		t.Fatalf("check of a replanned session = %v %v, want admitted", denied, err)
	}
}

// After a restart the proxy has reconciled nothing: a token route's first
// use of an id waits for the core, and a session the core already ended is
// refused 410 before any media.
func TestFirstUseAfterProxyRestartRejectsAlreadyDeniedToken(t *testing.T) {
	path := playbacktest.SparseMedia(t, "movie.mp4", 4096)
	core := newSyncCore()
	core.denied["ended"] = true
	core.gate, core.entered = make(chan struct{}), make(chan struct{}, 4)
	p := newKeyOnlyProxy(t, core)

	answered := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, p.http.URL+"/stream/direct/"+directToken(t, "ended", path), nil)
		resp, err := p.http.Client().Do(req)
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-core.entered
	select {
	case status := <-answered:
		t.Fatalf("answered %d before the core did", status)
	case <-time.After(50 * time.Millisecond):
	}
	close(core.gate)
	if status := <-answered; status != http.StatusGone {
		t.Fatalf("first use of an ended session = %d, want 410", status)
	}
	if status, _ := p.get(t, "/stream/direct/"+directToken(t, "live", path)); status != http.StatusOK {
		t.Fatalf("first use of a live session = %d, want 200", status)
	}
}

// A first use the core cannot check is answered 503 with Retry-After, no
// media; once the core answers, the same token plays.
func TestFailedFirstUseCheckIs503(t *testing.T) {
	path := playbacktest.SparseMedia(t, "movie.mp4", 4096)
	core := newSyncCore()
	core.syncErr = &nodecontrol.StatusError{Path: nodecontrol.PathProxySync, Status: http.StatusTooManyRequests}
	p := newKeyOnlyProxy(t, core)
	token := directToken(t, "play-1", path)

	if status, retry := p.get(t, "/stream/direct/"+token); status != http.StatusServiceUnavailable || retry == "" {
		t.Fatalf("unchecked first use = %d (Retry-After %q), want 503 with Retry-After", status, retry)
	}
	core.set(func(c *syncCore) { c.syncErr = nil })
	if status, _ := p.get(t, "/stream/direct/"+token); status != http.StatusOK {
		t.Fatalf("after the core recovered = %d, want 200", status)
	}
}

// First uses that arrive while a check is in flight share the next call:
// a busy proxy that restarts makes one call at a time, not one per request.
func TestConcurrentFirstUsesShareOneCall(t *testing.T) {
	core := newSyncCore()
	core.gate, core.entered = make(chan struct{}), make(chan struct{}, 8)
	rev := NewRevocations(core, RevocationsOptions{})

	const waiters = 40
	var wg sync.WaitGroup
	errs := make(chan error, waiters+1)
	check := func(session string) {
		defer wg.Done()
		if denied, err := rev.Check(context.Background(), session, session+"-transport"); err != nil || denied {
			errs <- errors.New(session + ": " + strconv.FormatBool(denied) + " " + errString(err))
		}
	}
	wg.Add(1)
	go check("first")
	<-core.entered
	for i := range waiters {
		wg.Add(1)
		go check("play-" + strconv.Itoa(i))
	}
	// Every later request joins the batch behind the call in flight.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rev.mu.Lock()
		joined := 0
		if rev.next != nil {
			joined = len(rev.next.ids)
		}
		rev.mu.Unlock()
		if joined == 2*waiters {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d ids joined the next batch, want %d", joined, 2*waiters)
		}
		// The waiters join from their own goroutines; the batch is the only
		// place that shows they have, so it is polled.
		time.Sleep(time.Millisecond) //nolint:forbidigo // polls observable state (the joined batch) with a deadline
	}
	close(core.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if calls := core.syncCalls.Load(); calls != 2 {
		t.Fatalf("%d sync calls for %d first uses, want 2", calls, waiters+1)
	}
	second := core.requests[1]
	if len(second.Sessions) != waiters || len(second.Transports) != waiters {
		t.Fatalf("second call carried %d sessions and %d transports, want %d each", len(second.Sessions), len(second.Transports), waiters)
	}
	// All of them are admitted now: their next use asks nothing.
	if denied, err := rev.Check(t.Context(), "play-7", "play-7-transport"); err != nil || denied || core.syncCalls.Load() != 2 {
		t.Fatalf("an admitted id was checked again (%v %v, %d calls)", denied, err, core.syncCalls.Load())
	}
}

// A full set of denied ids never turns a denial into an admission. The id
// the core denies is refused from the answer of the check itself, is not
// admitted, and every later use asks the core again; an id a reconcile
// denies leaves the admitted set even when the denial cannot be remembered.
func TestFullKilledSetNeverAdmitsADeniedID(t *testing.T) {
	core := newSyncCore()
	core.denied["ended"] = true
	core.denied["ended-transport"] = true
	rev := NewRevocations(core, RevocationsOptions{})
	fill := func() {
		rev.mu.Lock()
		defer rev.mu.Unlock()
		until := time.Now().Add(time.Hour)
		for i := 0; len(rev.killed) < maxKilled; i++ {
			rev.killed["filler-"+strconv.Itoa(i)] = until
		}
	}
	fill()

	for use := int32(1); use <= 2; use++ {
		denied, err := rev.Check(t.Context(), "ended", "ended")
		if err != nil || !denied {
			t.Fatalf("use %d of a denied id with the set full = %v %v, want denied", use, denied, err)
		}
		if calls := core.syncCalls.Load(); calls != use {
			t.Fatalf("%d sync calls after use %d, want one each: a denial that is not remembered is asked for again", calls, use)
		}
	}
	if denied, err := rev.Check(t.Context(), "live", "ended-transport"); err != nil || !denied {
		t.Fatalf("a live session on a denied transport = %v %v, want denied", denied, err)
	}
	rev.mu.Lock()
	_, sessionAdmitted := rev.admitted["ended"]
	_, transportAdmitted := rev.admitted["ended-transport"]
	rev.mu.Unlock()
	if sessionAdmitted || transportAdmitted {
		t.Fatal("a denied id was admitted because the set was full")
	}

	// An id admitted while it stood, then denied by a reconcile.
	if denied, err := rev.Check(t.Context(), "later", "later"); err != nil || denied {
		t.Fatalf("a standing id = %v %v, want admitted", denied, err)
	}
	fill()
	core.set(func(c *syncCore) { c.denied["later"] = true })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := core.syncCalls.Load()
	if denied, err := rev.Check(t.Context(), "later", "later"); err != nil || !denied {
		t.Fatalf("after the reconcile denied it = %v %v, want denied", denied, err)
	}
	if core.syncCalls.Load() == before {
		t.Fatal("an id whose denial was not remembered was answered without asking the core")
	}
}

// First-use calls are spaced however fast the core answers, so a proxy's
// first-use checks stay inside the sync budget on the core, and after a
// call the core refused the next one waits instead of asking at once: the
// request behind it is answered by that call, not failed.
func TestFirstUseCallsArePaced(t *testing.T) {
	core := newSyncCore()
	rev := NewRevocations(core, RevocationsOptions{})
	const uses = 5
	started := time.Now()
	for i := range uses {
		if denied, err := rev.Check(t.Context(), "play-"+strconv.Itoa(i), ""); err != nil || denied {
			t.Fatalf("first use %d = %v %v, want admitted", i, denied, err)
		}
	}
	if elapsed, least := time.Since(started), (uses-1)*firstUseGap; elapsed < least {
		t.Fatalf("%d first-use calls took %v, want at least %v between their starts", uses, elapsed, least)
	}

	core.set(func(c *syncCore) {
		c.syncErr = &nodecontrol.StatusError{Path: nodecontrol.PathProxySync, Status: http.StatusTooManyRequests}
	})
	if _, err := rev.Check(t.Context(), "refused", ""); err == nil {
		t.Fatal("a first use the core refused was answered")
	}
	core.set(func(c *syncCore) { c.syncErr = nil })
	failed := time.Now()
	before := core.syncCalls.Load()
	if denied, err := rev.Check(t.Context(), "next", ""); err != nil || denied {
		t.Fatalf("the first use behind a refused call = %v %v, want admitted by the next call", denied, err)
	}
	if elapsed := time.Since(failed); elapsed < firstUseRetryGap-10*time.Millisecond {
		t.Fatalf("the call after a refused one started after %v, want about %v", elapsed, firstUseRetryGap)
	}
	if calls := core.syncCalls.Load() - before; calls != 1 {
		t.Fatalf("%d calls for the request behind a refused call, want 1", calls)
	}
	// The core's own Retry-After is kept, to a bound.
	long := &nodecontrol.StatusError{Status: http.StatusTooManyRequests, RetryAfter: time.Minute}
	if got := firstUseRetry(long); got != maxFirstUseRetryGap {
		t.Fatalf("retry gap after Retry-After 1m = %v, want %v", got, maxFirstUseRetryGap)
	}
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// A reconcile that fails revokes nothing: open responses keep serving and
// admitted ids stay admitted until a sync succeeds.
func TestSyncFailureKeepsOpenResponses(t *testing.T) {
	core := newSyncCore()
	streams := playback.NewOpenStreams()
	rev := NewRevocations(core, RevocationsOptions{Streams: streams})
	if denied, err := rev.Check(t.Context(), "play-1", ""); err != nil || denied {
		t.Fatalf("first use = %v %v", denied, err)
	}
	cut, release := streams.Watch(playback.OpenStream{SessionID: "play-1", UserID: 7, LoginSessionID: "login-1"})
	defer release()

	core.set(func(c *syncCore) {
		c.syncErr = errors.New("dial tcp: connection refused")
		c.denied["play-1"] = true // what the core would answer, could it be reached
	})
	if err := rev.Reconcile(t.Context()); err == nil {
		t.Fatal("a failed reconcile reported success")
	}
	select {
	case <-cut:
		t.Fatal("a failed sync cut an open response")
	default:
	}
	calls := core.syncCalls.Load()
	if denied, err := rev.Check(t.Context(), "play-1", ""); err != nil || denied || core.syncCalls.Load() != calls {
		t.Fatalf("admitted id during the outage = %v %v", denied, err)
	}

	// The proxy says how old its knowledge is: nothing has reconciled yet.
	if last := rev.LastReconciled(); !last.IsZero() {
		t.Fatalf("a failed reconcile was dated %v", last)
	}

	core.set(func(c *syncCore) { c.syncErr = nil })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cut:
	default:
		t.Fatal("the first successful sync did not cut the ended session")
	}
	last := rev.LastReconciled()
	if last.IsZero() || testutil.ToFloat64(revocationLastReconcile) != float64(last.UnixNano())/float64(time.Second) {
		t.Fatalf("the successful reconcile was dated %v, gauge %v", last, testutil.ToFloat64(revocationLastReconcile))
	}
}

// An authorize answer that was in flight when a sync revoked its session is
// neither served nor cached: its request asks again and is refused, so the
// late answer cannot bring the revoked authority back.
func TestLateAuthorizeCannotResurrectRevokedGrant(t *testing.T) {
	core := newSyncCore()
	core.cards["play-1"] = proxyauthtest.Card("play-1", "/media/movie.mkv")
	core.authorizeGate, core.authorizeEntered = make(chan struct{}), make(chan struct{}, 1)
	streams := playback.NewOpenStreams()
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants, Streams: streams})
	// The sync must have something to list.
	if denied, err := rev.Check(t.Context(), "play-1", ""); err != nil || denied {
		t.Fatalf("first use = %v %v", denied, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		grants.AuthorizeGrant(context.Background(), "play-1", "token")
	}()
	<-core.authorizeEntered
	core.set(func(c *syncCore) { c.denied["play-1"] = true })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(core.authorizeGate)
	<-done
	if n := grants.Len(); n != 0 {
		t.Fatalf("%d grants cached after the session was revoked mid-authorize", n)
	}
}

// One reconcile lists everything in batches within the route's bounds.
func TestReconcileBatchesWithinBounds(t *testing.T) {
	core := newSyncCore()
	rev := NewRevocations(core, RevocationsOptions{})
	now := time.Now()
	total := nodecontrol.MaxProxySyncEntries + 500
	for i := range total {
		rev.admitted["play-"+strconv.Itoa(i)] = admission{lastUse: now}
	}
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(core.requests) != 2 {
		t.Fatalf("%d calls, want 2", len(core.requests))
	}
	listed := 0
	for _, req := range core.requests {
		if len(req.Sessions) > nodecontrol.MaxProxySyncEntries {
			t.Fatalf("a call listed %d sessions", len(req.Sessions))
		}
		listed += len(req.Sessions)
	}
	if listed != total {
		t.Fatalf("listed %d sessions, want %d", listed, total)
	}
	// Nothing to list, nothing sent.
	idle := NewRevocations(core, RevocationsOptions{})
	if err := idle.Reconcile(t.Context()); err != nil || len(core.requests) != 2 {
		t.Fatalf("an idle proxy synced (%v, %d calls)", err, len(core.requests))
	}
}

// Run reconciles every sync_ms until its context ends.
func TestRunReconcilesEverySyncInterval(t *testing.T) {
	core := newSyncCore()
	core.entered = make(chan struct{}, 16)
	streams := playback.NewOpenStreams()
	rev := NewRevocations(core, RevocationsOptions{Streams: streams, SyncMillis: func() int { return 20 }})
	_, release := streams.Watch(playback.OpenStream{SessionID: "play-1"})
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		rev.Run(ctx)
	}()
	timeout := time.After(5 * time.Second)
	for range 3 {
		select {
		case <-core.entered:
		case <-timeout:
			t.Fatalf("%d reconciles in 5s at sync_ms 20", core.syncCalls.Load())
		}
	}
	cancel()
	<-stopped
}

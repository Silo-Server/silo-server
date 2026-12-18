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
	// authorizesDenied makes authorize allow a session sync denies.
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
		Digest: "digest-" + req.PlaybackSessionID, RelayProof: "relay",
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
	p := &keyOnlyProxy{core: core, streams: playback.NewOpenStreams()}
	p.grants = NewGrants(core, GrantsOptions{})
	p.rev = NewRevocations(core, RevocationsOptions{Grants: p.grants, Streams: p.streams})
	p.tracker = nodesessions.NewReportingTracker("http://proxy-11", "proxy-11", "proxy")
	p.srv = proxy.NewServer(proxyRuntime{cfg: &config.Config{}}, p.tracker)
	// HS256 under tokenSecret stands in for the Ed25519 verifier: these
	// tests are about what happens once a token has verified.
	p.srv.SetTokenVerifier(streamtoken.NewHMAC(func() string { return tokenSecret }))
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
// keeps serving and its login keeps being reconciled.
func TestRevokedLoginCutsOpenV3ResponseWithinOneSync(t *testing.T) {
	const size = 64 << 20
	path := playbacktest.SparseMedia(t, "movie.mp4", size)
	core := newSyncCore()
	core.cards["play-a"] = proxyauthtest.Card("play-a", path)
	core.cards["play-b"] = proxyauthtest.Card("play-b", path)
	p := newKeyOnlyProxy(t, core)

	brokenA := p.openStalled(t, "play-a", "a", size)
	p.openStalled(t, "play-b", "b", size)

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
// responses are cut, and the grant cached for it is dropped.
func TestEndedSessionIsKilledAndItsGrantDropped(t *testing.T) {
	core := newSyncCore()
	core.cards["play-1"] = proxyauthtest.Card("play-1", "/media/movie.mkv")
	core.cards["play-2"] = proxyauthtest.Card("play-2", "/media/movie.mkv")
	streams := playback.NewOpenStreams()
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants, Streams: streams})

	if rev.Denied("play-1", "play-1") {
		t.Fatal("a session no sync has denied was refused")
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
	if !rev.Denied("play-1", "play-1") {
		t.Fatal("the ended session was served after the sync")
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
	if rev.Denied("play-1", "play-1") {
		t.Fatal("a replanned session was refused")
	}
}

// A token route never waits for the core: a token whose session the core
// already ended is served until a sync names it, which the next one does,
// and is refused 410 from then on. A token on a denied transport is refused
// with it.
func TestTokenRouteLearnsOfADenialByTheNextSync(t *testing.T) {
	path := playbacktest.SparseMedia(t, "movie.mp4", 4096)
	core := newSyncCore()
	core.denied["ended"] = true
	p := newKeyOnlyProxy(t, core)
	token := directToken(t, "ended", path)

	if status, _ := p.get(t, "/stream/direct/"+token); status != http.StatusOK {
		t.Fatalf("a token no sync has denied = %d, want 200", status)
	}
	if core.syncCalls.Load() != 0 {
		t.Fatal("a token route asked the core before serving")
	}
	if err := p.rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(core.lastRequest().Sessions, "ended") {
		t.Fatalf("the sync listed %v, want the session the token route served", core.lastRequest().Sessions)
	}
	if status, _ := p.get(t, "/stream/direct/"+token); status != http.StatusGone {
		t.Fatalf("after the sync denied it = %d, want 410", status)
	}
	if status, _ := p.get(t, "/stream/direct/"+directToken(t, "live", path)); status != http.StatusOK {
		t.Fatalf("a live session = %d, want 200", status)
	}
}

// A reconcile that fails revokes nothing: open responses and tokens keep
// serving until a sync succeeds.
func TestSyncFailureKeepsOpenResponses(t *testing.T) {
	core := newSyncCore()
	streams := playback.NewOpenStreams()
	rev := NewRevocations(core, RevocationsOptions{Streams: streams})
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
	if rev.Denied("play-1", "") {
		t.Fatal("a failed sync refused a token")
	}

	// The proxy says how old its knowledge is: nothing has reconciled yet.
	if last := rev.reconciledAt(); !last.IsZero() {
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
	last := rev.reconciledAt()
	if last.IsZero() || testutil.ToFloat64(revocationLastReconcile) != float64(last.UnixNano())/float64(time.Second) {
		t.Fatalf("the successful reconcile was dated %v, gauge %v", last, testutil.ToFloat64(revocationLastReconcile))
	}
}

// An authorize answer that was in flight when a sync revoked its session is
// not served: the kill list refuses it, whatever the late answer says.
func TestLateAuthorizeCannotResurrectRevokedGrant(t *testing.T) {
	core := newSyncCore()
	core.cards["play-1"] = proxyauthtest.Card("play-1", "/media/movie.mkv")
	core.authorizesDenied = true
	core.authorizeGate, core.authorizeEntered = make(chan struct{}), make(chan struct{}, 2)
	streams := playback.NewOpenStreams()
	grants := NewGrants(core, GrantsOptions{})
	rev := NewRevocations(core, RevocationsOptions{Grants: grants, Streams: streams})
	grants.SetKillList(rev)
	// The sync must have something to list.
	rev.Denied("play-1", "")

	answered := make(chan *proxy.GrantRefusal, 1)
	go func() {
		_, refusal := grants.AuthorizeGrant(context.Background(), "play-1", "token")
		answered <- refusal
	}()
	<-core.authorizeEntered
	core.set(func(c *syncCore) { c.denied["play-1"] = true })
	if err := rev.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(core.authorizeGate)
	if refusal := <-answered; refusal == nil || refusal.Status != http.StatusGone {
		t.Fatalf("the late answer was served: %+v, want 410", refusal)
	}
	mustRefuse(t, grants, "play-1", "token", http.StatusGone)
}

// One reconcile lists everything in batches within the route's bounds.
func TestReconcileBatchesWithinBounds(t *testing.T) {
	core := newSyncCore()
	rev := NewRevocations(core, RevocationsOptions{})
	now := time.Now()
	total := nodecontrol.MaxProxySyncEntries + 500
	for i := range total {
		rev.recent["play-"+strconv.Itoa(i)] = recentID{lastUse: now}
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

// On a proxy with more recent ids than one sync call lists, an open
// response's id goes out in the first call, so a later call that fails
// cannot leave it unasked and its response streaming after a stop.
func TestReconcileListsOpenResponsesFirst(t *testing.T) {
	core := newSyncCore()
	streams := playback.NewOpenStreams()
	rev := NewRevocations(core, RevocationsOptions{Streams: streams})
	now := time.Now()
	for i := range nodecontrol.MaxProxySyncEntries + 500 {
		rev.recent["recent-"+strconv.Itoa(i)] = recentID{lastUse: now}
	}
	_, release := streams.Watch(playback.OpenStream{SessionID: "open-1", UserID: 7, LoginSessionID: "login-1"})
	defer release()
	core.set(func(c *syncCore) { c.syncErr = errors.New("context deadline exceeded") })
	_ = rev.Reconcile(t.Context())
	if len(core.requests) == 0 || !slices.Contains(core.requests[0].Sessions, "open-1") {
		t.Fatal("the open response's session was not in the first sync call")
	}
}

// Run reconciles at its interval until its context ends.
func TestRunReconcilesEverySyncInterval(t *testing.T) {
	core := newSyncCore()
	core.entered = make(chan struct{}, 16)
	streams := playback.NewOpenStreams()
	rev := NewRevocations(core, RevocationsOptions{Streams: streams})
	rev.every = 20 * time.Millisecond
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
			t.Fatalf("%d reconciles in 5s at a 20 ms interval", core.syncCalls.Load())
		}
	}
	cancel()
	<-stopped
}

// A full denied set forgets its oldest denial to hold the newest.
func TestFullDeniedSetHoldsTheNewestDenial(t *testing.T) {
	now := time.Now()
	rev := NewRevocations(newSyncCore(), RevocationsOptions{Now: func() time.Time { return now }})
	for i := range maxKilled {
		rev.killed["old-"+strconv.Itoa(i)] = now.Add(killedFor + time.Duration(i)*time.Millisecond)
	}
	rev.apply(&nodecontrol.ProxySyncResponse{Denied: []string{"newest"}})
	if !rev.Killed("newest") {
		t.Fatal("the newest denial was not held by a full set")
	}
	if rev.Killed("old-0") || !rev.Killed("old-1") || len(rev.killed) != maxKilled {
		t.Fatalf("the full set did not drop exactly its oldest denial (%d held)", len(rev.killed))
	}
}

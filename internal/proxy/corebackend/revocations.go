package corebackend

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

// SyncEvery is how often the proxy reconciles with the core.
const SyncEvery = time.Second

const (
	// syncDeadline bounds one reconcile, all its batches together.
	syncDeadline = 5 * time.Second
	// recentFor is how long an id a token route served keeps being
	// reconciled after its last use.
	recentFor = 2 * time.Minute
	// killedFor is how long a denied id stays refused here: as long as the
	// core's deny marker and the longest stream token live.
	killedFor = playback.MaxTokenTTL
	// maxRecent and maxKilled bound the two sets. Past maxRecent an id is
	// not remembered, and is then reconciled only while a response of it is
	// open. Past maxKilled the oldest denial makes room for the newest.
	maxRecent = 100_000
	maxKilled = 65_536
	// maxSyncBackoff bounds how long a failing core is left alone, and
	// unservedBackoff is the wait after a core that does not serve the
	// route (404, 501).
	maxSyncBackoff  = 30 * time.Second
	unservedBackoff = 30 * time.Second
	// revocationWarnEvery throttles the warnings of a failing sync.
	revocationWarnEvery = time.Minute
)

var (
	revocationSyncs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_revocation_syncs_total",
		Help: "Calls of a key-only proxy to the core's self/proxy/sync, by result (ok, error).",
	}, []string{"result"})
	revocationLastReconcile = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "silo_proxy_revocation_last_reconcile_timestamp_seconds",
		Help: "When a key-only proxy last reconciled with the core (self/proxy/sync), as a Unix time; an idle proxy with nothing to list counts. While it stands still the proxy has not heard of any revocation since: open responses and tokens keep serving on what the proxy last knew. 0 until the first reconcile.",
	})
	revocationsApplied = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_revocations_applied_total",
		Help: "What a key-only proxy's sync answers revoked, by kind: denied (a playback session or transport id), login (a login session), stale_grant (a cached grant the core replaced).",
	}, []string{"kind"})
)

// RevocationsOptions configures Revocations. Every field may be nil.
type RevocationsOptions struct {
	// Grants is the grant cache whose entries a sync answer drops, and
	// whose sessions, logins and digests each reconcile lists.
	Grants *Grants
	// Streams are the open responses a sync answer cuts, and whose ids and
	// logins each reconcile lists. Give the proxy server the same registry
	// (proxy.Server.SetOpenStreams).
	Streams *playback.OpenStreams
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Revocations is how a proxy that holds only its node key learns that
// authority it serves under has ended. It implements proxy.PlaybackAdmission
// for the token routes, and Run reconciles everything the proxy serves under
// with the core every SyncEvery over the signed self/proxy/sync route:
//
//   - the playback session and transport ids of open responses, of cached
//     grants, and of the tokens served in the last recentFor;
//   - the login sessions behind open responses and cached grants;
//   - each cached grant's digest.
//
// The answer is applied at once: a denied id is refused here from then on
// and its open responses are cut; a revoked login's open responses are cut;
// both drop their cached grants, and a stale grant drops only that entry
// (Grants.Invalidate). The core keeps no state for it; the proxy lists what
// it serves every time.
//
// A token route never waits for the core: a token whose id the proxy has
// not heard denied is served, and the next reconcile lists it, so a revoked
// session a proxy first sees (after a restart, or a new session) is served
// for at most about a sync interval. A reconcile that fails changes nothing:
// it never invents a revocation, and open responses keep serving until a
// reconcile succeeds, however long that takes. That is deliberate (a core
// that cannot be reached must not end every viewer's playback; see "When
// the core cannot be reached" in docs/architecture/proxy-nodes.md), and
// the last-reconcile gauge says how old the proxy's knowledge is.
type Revocations struct {
	core nodecontrol.ProxyCore
	opts RevocationsOptions

	mu sync.Mutex
	// killed holds the denied ids until they lapse, recent the ids the
	// token routes served, with their last use.
	killed   map[string]time.Time
	recent   map[string]recentID
	lastWarn time.Time
	// every is SyncEvery; a test shortens it.
	every time.Duration
	// lastReconciled is when a reconcile last succeeded.
	lastReconciled time.Time
}

type recentID struct {
	lastUse   time.Time
	transport bool
}

var (
	_ proxy.PlaybackAdmission = (*Revocations)(nil)
	_ KillList                = (*Revocations)(nil)
)

// NewRevocations returns the revocation sync over core. Start Run for the
// periodic reconcile.
func NewRevocations(core nodecontrol.ProxyCore, opts RevocationsOptions) *Revocations {
	return &Revocations{
		core: core, opts: opts, every: SyncEvery,
		killed: make(map[string]time.Time),
		recent: make(map[string]recentID),
	}
}

func (r *Revocations) now() time.Time {
	if r.opts.Now != nil {
		return r.opts.Now()
	}
	return time.Now()
}

// Denied implements proxy.PlaybackAdmission: whether a sync has denied
// playback session sessionID or transport transportID. Ids it has not are
// served, and remembered for the next reconciles.
func (r *Revocations) Denied(sessionID, transportID string) bool {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range [...]string{sessionID, transportID} {
		if until, ok := r.killed[id]; ok && id != "" && now.Before(until) {
			return true
		}
	}
	for i, id := range [...]string{sessionID, transportID} {
		if id == "" || (i == 1 && id == sessionID) {
			continue
		}
		if _, ok := r.recent[id]; ok || len(r.recent) < maxRecent {
			r.recent[id] = recentID{lastUse: now, transport: i == 1}
		}
	}
	return false
}

// Killed implements KillList: whether one of ids is a denied id the proxy
// still refuses.
func (r *Revocations) Killed(ids ...string) bool {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if until, ok := r.killed[id]; ok && id != "" && now.Before(until) {
			return true
		}
	}
	return false
}

// Reconcile lists everything the proxy serves under to the core once and
// applies the answer. A failure applies nothing beyond the batches already
// answered.
func (r *Revocations) Reconcile(ctx context.Context) error {
	sessions, transports := r.reconcileIDs()
	logins := r.logins()
	var grants []nodecontrol.ProxyGrantDigest
	if r.opts.Grants != nil {
		grants = r.opts.Grants.Snapshot()
	}
	if len(sessions)+len(transports)+len(logins)+len(grants) == 0 {
		r.reconciled()
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, syncDeadline)
	defer cancel()
	if err := r.syncAll(ctx, sessions, transports, logins, grants); err != nil {
		return err
	}
	r.reconciled()
	return nil
}

// reconciled dates a reconcile that left nothing unasked.
func (r *Revocations) reconciled() {
	now := r.now()
	r.mu.Lock()
	r.lastReconciled = now
	r.mu.Unlock()
	revocationLastReconcile.Set(float64(now.UnixNano()) / float64(time.Second))
}

// reconciledAt is when the proxy last reconciled with the core; the zero
// time before the first.
func (r *Revocations) reconciledAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastReconciled
}

// reconcileIDs is the session and transport ids a reconcile lists: those of
// open responses and cached grants first, then the ones the token routes
// served recently. The order matters: syncAll sends them in batches and
// stops at the first failure, so the ids whose responses a revocation must
// cut go out in the first batch on a busy proxy. It forgets the recent and
// denied ids that have lapsed.
func (r *Revocations) reconcileIDs() (sessions, transports []string) {
	seen := make(map[string]struct{})
	add := func(list *[]string, id string) {
		if _, ok := seen[id]; id != "" && !ok {
			seen[id] = struct{}{}
			*list = append(*list, id)
		}
	}
	now := r.now()
	r.mu.Lock()
	for id, until := range r.killed {
		if !now.Before(until) {
			delete(r.killed, id)
		} else {
			// Already refused, and its responses already cut.
			seen[id] = struct{}{}
		}
	}
	r.mu.Unlock()
	// An open response's ids are both kinds; the core reads them alike.
	for _, id := range r.opts.Streams.IDs() {
		add(&sessions, id)
	}
	if r.opts.Grants != nil {
		grantSessions, grantTransports := r.opts.Grants.IDs()
		for _, id := range grantSessions {
			add(&sessions, id)
		}
		for _, id := range grantTransports {
			add(&transports, id)
		}
	}
	r.mu.Lock()
	for id, entry := range r.recent {
		switch {
		case now.Sub(entry.lastUse) >= recentFor:
			delete(r.recent, id)
		case entry.transport:
			add(&transports, id)
		default:
			add(&sessions, id)
		}
	}
	r.mu.Unlock()
	return sessions, transports
}

// logins is the logins behind open responses and cached grants, once each.
func (r *Revocations) logins() []nodecontrol.ProxyLogin {
	var logins []nodecontrol.ProxyLogin
	seen := make(map[nodecontrol.ProxyLogin]struct{})
	add := func(login nodecontrol.ProxyLogin) {
		if _, ok := seen[login]; login.UserID > 0 && login.LoginSessionID != "" && !ok {
			seen[login] = struct{}{}
			logins = append(logins, login)
		}
	}
	for _, login := range r.opts.Streams.Logins() {
		add(nodecontrol.ProxyLogin{UserID: login.UserID, LoginSessionID: login.LoginSessionID})
	}
	if r.opts.Grants != nil {
		for _, login := range r.opts.Grants.Logins() {
			add(login)
		}
	}
	return logins
}

// syncAll sends the lists in batches within the route's bounds, one call at
// a time, and applies each answer as it arrives.
func (r *Revocations) syncAll(ctx context.Context, sessions, transports []string, logins []nodecontrol.ProxyLogin, grants []nodecontrol.ProxyGrantDigest) error {
	for len(sessions)+len(transports)+len(logins)+len(grants) > 0 {
		var req nodecontrol.ProxySyncRequest
		req.Sessions, sessions = cut(sessions)
		req.Transports, transports = cut(transports)
		req.Logins, logins = cut(logins)
		req.Grants, grants = cut(grants)
		answer, err := r.core.SyncProxy(ctx, req)
		if err != nil {
			revocationSyncs.WithLabelValues("error").Inc()
			return err
		}
		revocationSyncs.WithLabelValues("ok").Inc()
		if answer != nil {
			r.apply(answer)
		}
	}
	return nil
}

// evictOldestKilledLocked forgets the denied id that lapses first, so a
// full set still holds the newest denial.
func (r *Revocations) evictOldestKilledLocked() {
	var (
		oldest string
		until  time.Time
	)
	for id, at := range r.killed {
		if oldest == "" || at.Before(until) {
			oldest, until = id, at
		}
	}
	delete(r.killed, oldest)
}

// cut splits off the first MaxProxySyncEntries of list.
func cut[T any](list []T) (head, rest []T) {
	n := min(len(list), nodecontrol.MaxProxySyncEntries)
	return list[:n], list[n:]
}

// apply records a sync answer and acts on it: denied ids are refused from
// now on and their responses cut, revoked logins' responses are cut, and
// the grant cache drops what the answer names.
func (r *Revocations) apply(answer *nodecontrol.ProxySyncResponse) {
	if len(answer.Denied)+len(answer.RevokedLogins)+len(answer.StaleGrants) == 0 {
		return
	}
	now := r.now()
	r.mu.Lock()
	for _, id := range answer.Denied {
		if id == "" {
			continue
		}
		delete(r.recent, id)
		if _, ok := r.killed[id]; !ok && len(r.killed) >= maxKilled {
			r.evictOldestKilledLocked()
		}
		r.killed[id] = now.Add(killedFor)
	}
	r.mu.Unlock()

	for _, id := range answer.Denied {
		r.opts.Streams.Cut(id)
	}
	for _, login := range answer.RevokedLogins {
		r.opts.Streams.CutLogin(login.UserID, login.LoginSessionID)
	}
	revocationsApplied.WithLabelValues("denied").Add(float64(len(answer.Denied)))
	revocationsApplied.WithLabelValues("login").Add(float64(len(answer.RevokedLogins)))
	revocationsApplied.WithLabelValues("stale_grant").Add(float64(len(answer.StaleGrants)))
	if r.opts.Grants != nil {
		r.opts.Grants.Invalidate(*answer)
	}
}

// Run reconciles every SyncEvery until ctx ends. A failed reconcile is
// retried after SyncEvery, or after the core's Retry-After when longer, and a
// core that does not serve the route is asked again every 30 seconds; each
// failure is logged at most once a minute.
func (r *Revocations) Run(ctx context.Context) {
	timer := time.NewTimer(r.every)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		wait := r.every
		if err := r.Reconcile(ctx); err != nil && ctx.Err() == nil {
			wait = max(wait, syncBackoff(err))
			r.warn(ctx, err)
		}
		timer.Reset(wait)
	}
}

// syncBackoff is how long a failed reconcile waits beyond SyncEvery.
func syncBackoff(err error) time.Duration {
	switch nodecontrol.Status(err) {
	case http.StatusNotFound, http.StatusNotImplemented:
		return unservedBackoff
	}
	if status, ok := errors.AsType[*nodecontrol.StatusError](err); ok && status.RetryAfter > 0 {
		return min(status.RetryAfter, maxSyncBackoff)
	}
	return 0
}

func (r *Revocations) warn(ctx context.Context, err error) {
	now := r.now()
	r.mu.Lock()
	if !r.lastWarn.IsZero() && now.Sub(r.lastWarn) < revocationWarnEvery {
		r.mu.Unlock()
		return
	}
	r.lastWarn = now
	last := r.lastReconciled
	r.mu.Unlock()
	attrs := []any{"component", "proxy", "error", err}
	if !last.IsZero() {
		attrs = append(attrs, "last_reconciled_seconds_ago", int(now.Sub(last).Seconds()))
	}
	slog.WarnContext(ctx, "revocation sync with the core failed; open responses keep serving until it succeeds", attrs...)
}

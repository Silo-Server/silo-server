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

// DefaultSyncMillis is sync_ms when nothing configures it: the proxy
// reconciles with the core once a second.
const DefaultSyncMillis = 1000

const (
	// minSyncInterval floors sync_ms, which shares its budget on the core
	// with reports and logs.
	minSyncInterval = 100 * time.Millisecond
	// syncDeadline bounds one reconcile, all its batches together, and
	// firstUseDeadline one first-use check.
	syncDeadline     = 5 * time.Second
	firstUseDeadline = 5 * time.Second
	// firstUseGap spaces the starts of consecutive first-use calls. The
	// requests that arrive meanwhile share the next call, so the gap costs
	// a waiting request at most that long, and it holds a proxy's first-use
	// checks to 40 calls a second, inside the sync budget on the core,
	// however fast the core answers and however many requests wait.
	firstUseGap = 25 * time.Millisecond
	// firstUseRetryGap is the wait before the next first-use call after
	// one that failed, or the core's Retry-After when longer, at most
	// maxFirstUseRetryGap. A core that refused the proxy or could not be
	// reached is not asked again at once by the requests behind the failed
	// call: they wait for the next one instead.
	firstUseRetryGap    = 250 * time.Millisecond
	maxFirstUseRetryGap = time.Second
	// admittedFor is how long an id a token route admitted keeps being
	// reconciled after its last use. A use after that checks it again
	// before serving, as a first use does.
	admittedFor = 2 * time.Minute
	// killedFor is how long a denied id stays refused here: as long as the
	// core's deny marker and the longest stream token live.
	killedFor = playback.MaxTokenTTL
	// maxAdmitted and maxKilled bound the two sets. Past a bound an id is
	// not remembered, which costs a first-use check on its next use, never
	// a wrong answer: an id the core denied is never admitted, whether or
	// not there was room to remember the denial.
	maxAdmitted = 100_000
	maxKilled   = 65_536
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
		Help: "Calls of a key-only proxy to the core's self/proxy/sync, by kind (reconcile: the periodic one; first_use: the check of ids a token route has not seen) and result (ok, error).",
	}, []string{"kind", "result"})
	revocationLastReconcile = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "silo_proxy_revocation_last_reconcile_timestamp_seconds",
		Help: "When a key-only proxy last reconciled with the core (self/proxy/sync), as a Unix time; an idle proxy with nothing to list counts. While it stands still the proxy has not heard of any revocation since: open responses and admitted sessions keep serving on what the proxy last knew. 0 until the first reconcile.",
	})
	revocationsApplied = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_revocations_applied_total",
		Help: "What a key-only proxy's sync answers revoked, by kind: denied (a playback session or transport id), login (a login session), stale_grant (a cached grant the core replaced).",
	}, []string{"kind"})
)

// RevocationsOptions configures Revocations. Every field may be nil.
type RevocationsOptions struct {
	// SyncMillis is sync_ms: how often the proxy reconciles. Nil, or 0 or
	// less, is DefaultSyncMillis; it is read before every wait.
	SyncMillis func() int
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
// with the core every sync_ms over the signed self/proxy/sync route:
//
//   - the playback session and transport ids of open responses, of cached
//     grants, and of the tokens admitted in the last admittedFor;
//   - the login sessions behind open responses and cached grants;
//   - each cached grant's digest.
//
// The answer is applied at once: a denied id is refused here from then on
// and its open responses are cut; a revoked login's open responses are cut;
// both drop their cached grants, and a stale grant drops only that entry
// (Grants.Invalidate). The core keeps no state for it; the proxy lists what
// it serves every time.
//
// A token route's first use of an id the proxy has not reconciled (after a
// restart, or a new session) is checked with the core before it serves:
// concurrent first uses share one call, at most one in flight and their
// starts firstUseGap apart, so a busy proxy that restarts stays inside the
// sync budget on the core. A check that fails is answered 503 by the
// server. A reconcile that fails changes nothing: it never invents a
// revocation, and open responses keep serving until a reconcile succeeds,
// however long that takes. That is deliberate (a core that cannot be
// reached must not end every viewer's playback; see "When the core cannot
// be reached" in docs/architecture/proxy-nodes.md), and LastReconciled and
// its gauge say how old the proxy's knowledge is.
type Revocations struct {
	core nodecontrol.ProxyCore
	opts RevocationsOptions

	mu sync.Mutex
	// killed holds the denied ids until they lapse, admitted the ids a
	// sync found standing, with their last use.
	killed   map[string]time.Time
	admitted map[string]admission
	// next is the first-use batch requests join while sending is set and a
	// call is in flight; it is sent when that call ends, no earlier than
	// firstUseAfter.
	next          *firstUseBatch
	sending       bool
	firstUseAfter time.Time
	lastWarn      time.Time
	// lastReconciled is when a reconcile last succeeded.
	lastReconciled time.Time
}

// identity is a playback session or transport id, and which of the two it is.
type identity struct {
	id        string
	transport bool
}

type admission struct {
	lastUse   time.Time
	transport bool
}

// firstUseBatch is the ids of one first-use call and its outcome, which is
// set before done closes: the ids the core denied, or the error of a check
// that could not be made.
type firstUseBatch struct {
	ids    map[string]bool // id -> transport
	done   chan struct{}
	denied map[string]struct{}
	err    error
}

// deniedAny reports whether the batch's own answer denied one of ids. A
// request is answered from it, not from what the proxy could remember.
func (b *firstUseBatch) deniedAny(ids []identity) bool {
	for _, id := range ids {
		if _, ok := b.denied[id.id]; ok {
			return true
		}
	}
	return false
}

var (
	_ proxy.PlaybackAdmission = (*Revocations)(nil)
	_ KillList                = (*Revocations)(nil)
)

// NewRevocations returns the revocation sync over core. Start Run for the
// periodic reconcile.
func NewRevocations(core nodecontrol.ProxyCore, opts RevocationsOptions) *Revocations {
	return &Revocations{
		core: core, opts: opts,
		killed:   make(map[string]time.Time),
		admitted: make(map[string]admission),
	}
}

func (r *Revocations) now() time.Time {
	if r.opts.Now != nil {
		return r.opts.Now()
	}
	return time.Now()
}

// interval is sync_ms as a duration.
func (r *Revocations) interval() time.Duration {
	ms := DefaultSyncMillis
	if r.opts.SyncMillis != nil {
		if configured := r.opts.SyncMillis(); configured > 0 {
			ms = configured
		}
	}
	return max(time.Duration(ms)*time.Millisecond, minSyncInterval)
}

// Check implements proxy.PlaybackAdmission: whether a token route may serve
// a request of playback session sessionID on transport transportID. An id
// refused before is denied at once and one reconciled recently is admitted
// at once; otherwise the request waits for a first-use check with the
// core, and an error is a check that could not be made.
func (r *Revocations) Check(ctx context.Context, sessionID, transportID string) (bool, error) {
	ids := identities(sessionID, transportID)
	if len(ids) == 0 {
		return false, nil
	}
	r.mu.Lock()
	now := r.now()
	if r.killedLocked(ids, now) {
		r.mu.Unlock()
		return true, nil
	}
	if r.admittedLocked(ids, now) {
		r.mu.Unlock()
		return false, nil
	}
	batch := r.joinLocked(ids)
	r.mu.Unlock()

	select {
	case <-batch.done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	if batch.err != nil {
		return false, batch.err
	}
	// The answer of the check this request waited for decides it. The
	// remembered denials are read too, for one a reconcile applied
	// meanwhile.
	if batch.deniedAny(ids) {
		return true, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.killedLocked(ids, r.now()), nil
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

func identities(sessionID, transportID string) []identity {
	var ids []identity
	if sessionID != "" {
		ids = append(ids, identity{id: sessionID})
	}
	if transportID != "" && transportID != sessionID {
		ids = append(ids, identity{id: transportID, transport: true})
	}
	return ids
}

func (r *Revocations) killedLocked(ids []identity, now time.Time) bool {
	for _, id := range ids {
		if until, ok := r.killed[id.id]; ok && now.Before(until) {
			return true
		}
	}
	return false
}

// admittedLocked reports whether every id was reconciled and used recently,
// and dates their use now.
func (r *Revocations) admittedLocked(ids []identity, now time.Time) bool {
	for _, id := range ids {
		entry, ok := r.admitted[id.id]
		if !ok || now.Sub(entry.lastUse) >= admittedFor {
			return false
		}
	}
	for _, id := range ids {
		entry := r.admitted[id.id]
		entry.lastUse = now
		r.admitted[id.id] = entry
	}
	return true
}

// joinLocked adds ids to the next first-use call, starting the sender when
// none runs, and returns the batch to wait on.
func (r *Revocations) joinLocked(ids []identity) *firstUseBatch {
	if r.next == nil {
		r.next = &firstUseBatch{ids: make(map[string]bool), done: make(chan struct{})}
	}
	for _, id := range ids {
		r.next.ids[id.id] = r.next.ids[id.id] || id.transport
	}
	batch := r.next
	if !r.sending {
		r.sending = true
		go r.sendFirstUses()
	}
	return batch
}

// sendFirstUses sends the pending first-use batches one call at a time
// until none is left. Requests that arrive during a call, or during the gap
// before the next one, join the next one. The gap is measured on the wall
// clock, whatever clock the sets are dated with.
func (r *Revocations) sendFirstUses() {
	for {
		r.mu.Lock()
		if r.next == nil {
			r.sending = false
			r.mu.Unlock()
			return
		}
		if wait := time.Until(r.firstUseAfter); wait > 0 {
			r.mu.Unlock()
			<-time.After(wait)
			continue
		}
		batch := r.next
		r.next = nil
		r.mu.Unlock()
		started := time.Now()

		var sessions, transports []string
		for id, transport := range batch.ids {
			if transport {
				transports = append(transports, id)
			} else {
				sessions = append(sessions, id)
			}
		}
		// Detached from any one request: the others in the batch wait on it.
		ctx, cancel := context.WithTimeout(context.Background(), firstUseDeadline)
		batch.denied, batch.err = r.syncAll(ctx, "first_use", sessions, transports, nil, nil, true)
		cancel()
		after := started.Add(firstUseGap)
		if batch.err != nil {
			after = time.Now().Add(firstUseRetry(batch.err))
		}
		r.mu.Lock()
		r.firstUseAfter = after
		r.mu.Unlock()
		close(batch.done)
	}
}

// firstUseRetry is how long the next first-use call waits after one that
// failed with err.
func firstUseRetry(err error) time.Duration {
	if status, ok := errors.AsType[*nodecontrol.StatusError](err); ok && status.RetryAfter > firstUseRetryGap {
		return min(status.RetryAfter, maxFirstUseRetryGap)
	}
	return firstUseRetryGap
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
	if _, err := r.syncAll(ctx, "reconcile", sessions, transports, logins, grants, false); err != nil {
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

// LastReconciled is when the proxy last reconciled with the core; the zero
// time before the first.
func (r *Revocations) LastReconciled() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastReconciled
}

// reconcileIDs is the session and transport ids a reconcile lists: those of
// open responses and cached grants, and the admitted ones still in use. It
// forgets the admitted and denied ids that have lapsed.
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
	for id, entry := range r.admitted {
		switch {
		case now.Sub(entry.lastUse) >= admittedFor:
			delete(r.admitted, id)
		case entry.transport:
			add(&transports, id)
		default:
			add(&sessions, id)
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
// a time, and applies each answer as it arrives. With admit set, the ids of
// a batch the core did not deny are admitted. It returns every id the
// answers denied.
func (r *Revocations) syncAll(ctx context.Context, kind string, sessions, transports []string, logins []nodecontrol.ProxyLogin, grants []nodecontrol.ProxyGrantDigest, admit bool) (map[string]struct{}, error) {
	denied := make(map[string]struct{})
	for len(sessions)+len(transports)+len(logins)+len(grants) > 0 {
		var req nodecontrol.ProxySyncRequest
		req.Sessions, sessions = cut(sessions)
		req.Transports, transports = cut(transports)
		req.Logins, logins = cut(logins)
		req.Grants, grants = cut(grants)
		answer, err := r.core.SyncProxy(ctx, req)
		if err != nil {
			revocationSyncs.WithLabelValues(kind, "error").Inc()
			return nil, err
		}
		revocationSyncs.WithLabelValues(kind, "ok").Inc()
		if answer != nil {
			for _, id := range answer.Denied {
				denied[id] = struct{}{}
			}
		}
		var admitted []identity
		if admit {
			for _, id := range req.Sessions {
				admitted = append(admitted, identity{id: id})
			}
			for _, id := range req.Transports {
				admitted = append(admitted, identity{id: id, transport: true})
			}
		}
		r.apply(answer, admitted)
	}
	return denied, nil
}

// cut splits off the first MaxProxySyncEntries of list.
func cut[T any](list []T) (head, rest []T) {
	n := min(len(list), nodecontrol.MaxProxySyncEntries)
	return list[:n], list[n:]
}

// apply records a sync answer and acts on it: denied ids are refused from
// now on and their responses cut, revoked logins' responses are cut, and
// the grant cache drops what the answer names. Then the admitted ids the
// answer did not deny are admitted. A denied id is never admitted: not by
// the answer that denies it, whether or not the denial could be remembered,
// and not while it is refused, whichever answer arrives last. A denial
// there was no room to remember leaves the id unknown, so its next use asks
// the core again.
func (r *Revocations) apply(answer *nodecontrol.ProxySyncResponse, admitted []identity) {
	if answer == nil {
		answer = &nodecontrol.ProxySyncResponse{}
	}
	now := r.now()
	denied := make(map[string]struct{}, len(answer.Denied))
	swept := false
	r.mu.Lock()
	for _, id := range answer.Denied {
		if id == "" {
			continue
		}
		denied[id] = struct{}{}
		delete(r.admitted, id)
		if _, ok := r.killed[id]; !ok && len(r.killed) >= maxKilled && !swept {
			// Once an answer: a full set of live denials is not walked
			// again for each id.
			r.forgetLapsedLocked(now)
			swept = true
		}
		if _, ok := r.killed[id]; ok || len(r.killed) < maxKilled {
			r.killed[id] = now.Add(killedFor)
		}
	}
	for _, id := range admitted {
		if _, ok := denied[id.id]; ok {
			continue
		}
		if until, ok := r.killed[id.id]; ok && now.Before(until) {
			continue
		}
		if _, ok := r.admitted[id.id]; ok || len(r.admitted) < maxAdmitted {
			r.admitted[id.id] = admission{lastUse: now, transport: id.transport}
		}
	}
	r.mu.Unlock()

	for _, id := range answer.Denied {
		r.opts.Streams.Cut(id)
	}
	for _, login := range answer.RevokedLogins {
		r.opts.Streams.CutLogin(login.UserID, login.LoginSessionID)
	}
	if len(answer.Denied)+len(answer.RevokedLogins)+len(answer.StaleGrants) == 0 {
		return
	}
	revocationsApplied.WithLabelValues("denied").Add(float64(len(answer.Denied)))
	revocationsApplied.WithLabelValues("login").Add(float64(len(answer.RevokedLogins)))
	revocationsApplied.WithLabelValues("stale_grant").Add(float64(len(answer.StaleGrants)))
	if r.opts.Grants != nil {
		r.opts.Grants.Invalidate(*answer)
	}
}

// forgetLapsedLocked drops the denied ids whose refusal has lapsed, to make
// room in a full set.
func (r *Revocations) forgetLapsedLocked(now time.Time) {
	for id, until := range r.killed {
		if !now.Before(until) {
			delete(r.killed, id)
		}
	}
}

// Run reconciles every sync_ms until ctx ends. A failed reconcile is
// retried after sync_ms, or after the core's Retry-After when longer, and a
// core that does not serve the route is asked again every 30 seconds; each
// failure is logged at most once a minute.
func (r *Revocations) Run(ctx context.Context) {
	timer := time.NewTimer(r.interval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		wait := r.interval()
		if err := r.Reconcile(ctx); err != nil && ctx.Err() == nil {
			wait = max(wait, syncBackoff(err))
			r.warn(ctx, err)
		}
		timer.Reset(wait)
	}
}

// syncBackoff is how long a failed reconcile waits beyond sync_ms.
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

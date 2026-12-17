// Package corebackend implements the seams of internal/proxy (backend.go)
// for a proxy that holds only its node key: every answer comes from the
// core, over the signed self/proxy routes (nodecontrol.ProxyCore).
package corebackend

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// Default bounds of the grant cache. A grant carries a whole recipe; a
// proxy at its busiest holds a few thousand distinct viewers' sessions for
// two seconds.
const (
	DefaultMaxGrantEntries = 4096
	DefaultMaxGrantBytes   = 16 << 20
)

// authorizeTimeout bounds the one core call a group of coalesced requests
// waits for, apart from any one request's own context.
const authorizeTimeout = 10 * time.Second

// GrantsOptions tunes Grants. The zero value is the default.
type GrantsOptions struct {
	// CacheMillis is this proxy's own grant_cache_ms, applied on top of the
	// cache_ms each core answer carries (the shorter wins). 0 or less is
	// strict: no cache and no coalescing. Nil follows the core's answers
	// alone.
	CacheMillis func() int
	// MaxEntries and MaxBytes bound what the cache retains; 0 is the
	// default.
	MaxEntries, MaxBytes int
	// MaxCalls bounds the authorize calls in flight at once; 0 is
	// DefaultMaxAuthorizeCalls. A request past it is answered 503.
	MaxCalls int
	// ClientMissRate and ClientMissBurst are the authorize calls one client
	// address may start, a second and at once; 0 is the default, and a
	// negative rate turns the limit off. A request past it is answered 429.
	ClientMissRate, ClientMissBurst int
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Grants is the proxy.GrantAuthorizer of a proxy that holds only its node
// key: each /stream/v3 decision is one self/proxy/authorize call, and an
// allowed decision is reused for up to cache_ms (2 s by default), never past
// the access token's expiry.
//
// The cache is keyed by SHA-256 of the access token and the playback session
// id; a raw token is never retained. An allowed decision is kept as a grant.
// A refusal about the token or the session (401, 403, 410) is kept apart,
// as a refusal, for at most DefaultRefusalCacheMillis, and is dropped when
// the core allows the key; no other refusal is kept, and a core that could
// not decide (503, a transport error) answers 503 and is asked again next
// time. Concurrent misses on one key wait for one call. Invalidate and its
// relatives drop entries as the core revokes them (WP8), and a session or
// transport the revocation sync has denied is refused here without a call
// (SetKillList).
//
// A request that needs a call is held to three bounds, since it needs no
// credential to cost one: its client address's budget of calls (429), the
// calls in flight (503), and the core's own budget for this proxy (503).
type Grants struct {
	core nodecontrol.ProxyCore
	opts GrantsOptions

	flight singleflight.Group
	// generation advances on every invalidation. A call that started before
	// one does not cache its answer, and a request that waited through one
	// asks again, so a late answer cannot bring back authority the core has
	// just revoked.
	generation atomic.Uint64
	// calls holds one slot per authorize call in flight.
	calls   chan struct{}
	clients clientBudget
	refused refusals
	// kills is the revocation sync's denied ids; nil refuses none.
	kills KillList

	mu      sync.Mutex
	entries map[grantKey]*grantEntry
	// oldest and newest are the ends of the entries in insertion order.
	oldest, newest *grantEntry
	bytes          int
}

type grantKey struct {
	token   [sha256.Size]byte
	session string
}

type grantEntry struct {
	key        grantKey
	grant      *proxy.AuthorizedGrant
	deadline   time.Time
	size       int
	prev, next *grantEntry // insertion order: prev is older
}

var _ proxy.GrantAuthorizer = (*Grants)(nil)

// NewGrants returns the authorizer over core.
func NewGrants(core nodecontrol.ProxyCore, opts GrantsOptions) *Grants {
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = DefaultMaxGrantEntries
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultMaxGrantBytes
	}
	if opts.MaxCalls <= 0 {
		opts.MaxCalls = DefaultMaxAuthorizeCalls
	}
	if opts.ClientMissRate == 0 {
		opts.ClientMissRate = DefaultClientMissRate
	}
	if opts.ClientMissBurst <= 0 {
		opts.ClientMissBurst = DefaultClientMissBurst
	}
	return &Grants{
		core: core, opts: opts, entries: make(map[grantKey]*grantEntry),
		calls:   make(chan struct{}, opts.MaxCalls),
		clients: clientBudget{rate: float64(opts.ClientMissRate), burst: float64(opts.ClientMissBurst)},
	}
}

// SetKillList gives the cache the revocation sync's denied ids: a request
// for one, and a grant that names one, is refused 410 without asking the
// core, whose own deny lookup is cached and fails open. It must be called
// during construction, before the first request.
func (g *Grants) SetKillList(kills KillList) {
	g.kills = kills
}

// killed reports whether the revocation sync has denied one of ids.
func (g *Grants) killed(ids ...string) bool {
	return g.kills != nil && g.kills.Killed(ids...)
}

// unlessKilled is grant, or the refusal of a grant whose own session or
// transport the revocation sync has denied.
func (g *Grants) unlessKilled(grant *proxy.AuthorizedGrant) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	if g.killed(grant.Card.SessionID, proxyauth.TransportID(&grant.Card)) {
		grantGuards.WithLabelValues("killed").Inc()
		return nil, ended()
	}
	return grant, nil
}

func (g *Grants) now() time.Time {
	if g.opts.Now != nil {
		return g.opts.Now()
	}
	return time.Now()
}

// strict reports whether this proxy's own grant_cache_ms turns the cache
// and coalescing off. A core answer of cache_ms 0 keeps that one answer out
// of the cache, but concurrent identical misses still share its call.
func (g *Grants) strict() bool {
	return g.opts.CacheMillis != nil && g.opts.CacheMillis() <= 0
}

// AuthorizeGrant implements proxy.GrantAuthorizer.
func (g *Grants) AuthorizeGrant(ctx context.Context, playbackSessionID, accessToken string) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	if g.killed(playbackSessionID) {
		grantGuards.WithLabelValues("killed").Inc()
		return nil, ended()
	}
	key := grantKey{token: sha256.Sum256([]byte(accessToken)), session: playbackSessionID}
	strict := g.strict()
	// An allowed answer is served only when no invalidation ran between
	// this request's arrival and the answer: the decision may be older than
	// the revocation, whether this request started the call or joined one
	// in flight. Such a request asks once more, and is answered 503 when
	// that answer is overtaken as well.
	for attempt := 0; ; attempt++ {
		arrived := g.generation.Load()
		var (
			grant   *proxy.AuthorizedGrant
			refusal *proxy.GrantRefusal
		)
		if strict {
			grant, refusal, _ = g.authorize(ctx, key, playbackSessionID, accessToken, false)
		} else {
			if cached, ok := g.cached(key); ok {
				return g.unlessKilled(cached)
			}
			if kept, ok := g.refused.get(key, g.now()); ok {
				grantGuards.WithLabelValues("refused").Inc()
				return nil, kept
			}
			grant, refusal = g.shared(ctx, key, arrived, playbackSessionID, accessToken)
		}
		if refusal != nil || grant == nil {
			if refusal == nil {
				refusal = unavailable(0)
			}
			return nil, refusal
		}
		if g.generation.Load() == arrived {
			return g.unlessKilled(grant)
		}
		if attempt > 0 {
			grantGuards.WithLabelValues("raced").Inc()
			return nil, unavailable(0)
		}
	}
}

// shared authorizes key through the one call the concurrent misses on it
// wait for. Only requests that arrived in the same generation share a call:
// one that arrives after an invalidation never joins a call that started
// before it.
func (g *Grants) shared(ctx context.Context, key grantKey, arrived uint64, playbackSessionID, accessToken string) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	type result struct {
		grant   *proxy.AuthorizedGrant
		refusal *proxy.GrantRefusal
	}
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], arrived)
	flightKey := string(key.token[:]) + string(generation[:]) + playbackSessionID
	ch := g.flight.DoChan(flightKey, func() (any, error) {
		// The call is shared, so it runs apart from the context of the
		// request that happened to start it: that viewer going away must not
		// fail the others waiting on the same answer.
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), authorizeTimeout)
		defer cancel()
		grant, refusal, _ := g.authorize(callCtx, key, playbackSessionID, accessToken, true)
		return result{grant, refusal}, nil
	})
	select {
	case res := <-ch:
		r, ok := res.Val.(result)
		if !ok {
			return nil, unavailable(0)
		}
		return copyGrant(r.grant), r.refusal
	case <-ctx.Done():
		return nil, unavailable(0)
	}
}

// authorize asks the core and, when cache is set and the answer allows it,
// keeps the decision. The bool reports whether it was kept.
func (g *Grants) authorize(ctx context.Context, key grantKey, playbackSessionID, accessToken string, cache bool) (*proxy.AuthorizedGrant, *proxy.GrantRefusal, bool) {
	generation := g.generation.Load()
	started := g.now()
	if !g.clients.allow(clientOf(ctx), started) {
		grantGuards.WithLabelValues("client_limit").Inc()
		return nil, tooMany(), false
	}
	select {
	case g.calls <- struct{}{}:
		defer func() { <-g.calls }()
	default:
		grantGuards.WithLabelValues("busy").Inc()
		return nil, unavailable(0), false
	}
	answer, err := g.core.AuthorizeProxyGrant(ctx, nodecontrol.ProxyAuthorizeRequest{
		PlaybackSessionID: playbackSessionID, AccessToken: accessToken,
	})
	if err != nil {
		return nil, coreFailure(ctx, playbackSessionID, err), false
	}
	if !answer.Allow {
		r := answer.Refusal
		refusal := &proxy.GrantRefusal{Status: r.Status, Code: r.Code, Message: r.Message, RetryAfter: r.RetryAfter}
		if cache && reusableRefusal(refusal.Status) {
			if reuse := g.refusalReuse(); reuse > 0 {
				g.refused.put(key, *refusal, started.Add(reuse), g.now())
			}
		}
		return nil, refusal, false
	}
	grant := &proxy.AuthorizedGrant{
		Card: *answer.Grant, LoginSessionID: answer.LoginSessionID, UserID: answer.UserID,
		Digest: answer.Digest, RelayProof: answer.RelayProof, DeliveryProof: answer.DeliveryProof,
	}
	if !cache {
		return grant, nil, false
	}
	deadline, ok := g.deadline(started, answer)
	if !ok {
		return grant, nil, false
	}
	return grant, nil, g.store(key, grant, deadline, generation)
}

// refusalReuse is how long a refusal is answered again without a call: the
// proxy's own grant_cache_ms, at most DefaultRefusalCacheMillis.
func (g *Grants) refusalReuse() time.Duration {
	ms := DefaultRefusalCacheMillis
	if g.opts.CacheMillis != nil {
		ms = min(ms, g.opts.CacheMillis())
	}
	return time.Duration(max(ms, 0)) * time.Millisecond
}

// deadline is when a decision asked for at started stops being reusable:
// the earliest of the core's cache_ms, this proxy's own setting and the
// access token's expiry, all counted from before the call, so the time the
// call took is never added to the reuse.
func (g *Grants) deadline(started time.Time, answer *nodecontrol.ProxyAuthorizeResponse) (time.Time, bool) {
	ms := answer.CacheMillis
	if g.opts.CacheMillis != nil {
		ms = min(ms, g.opts.CacheMillis())
	}
	if ms <= 0 {
		return time.Time{}, false
	}
	deadline := started.Add(time.Duration(ms) * time.Millisecond)
	if answer.ExpiresAt > 0 {
		if expires := time.Unix(answer.ExpiresAt, 0); expires.Before(deadline) {
			deadline = expires
		}
	}
	return deadline, deadline.After(g.now())
}

// coreFailure is the viewer's answer when the core could not decide: always
// a retryable 503, whatever the core or the network said, since none of it
// is about the viewer. A rejected proxy key is the client's to report.
func coreFailure(ctx context.Context, playbackSessionID string, err error) *proxy.GrantRefusal {
	retry := 0
	var status *nodecontrol.StatusError
	if errors.As(err, &status) && status.RetryAfter > 0 {
		retry = int((status.RetryAfter + time.Second - 1) / time.Second)
	}
	if ctx.Err() == nil {
		slog.WarnContext(ctx, "core grant authorization failed", "component", "proxy", "error", err, "playback_session_id", playbackSessionID)
	}
	return unavailable(retry)
}

func unavailable(retryAfter int) *proxy.GrantRefusal {
	if retryAfter <= 0 {
		retryAfter = 1
	}
	return &proxy.GrantRefusal{
		Status: http.StatusServiceUnavailable, Code: proxyauth.CodeUnavailable,
		Message:    "Playback could not be authorized right now; try again shortly",
		RetryAfter: retryAfter,
	}
}

// cached returns a live entry for key.
func (g *Grants) cached(key grantKey) (*proxy.AuthorizedGrant, bool) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.deadline) {
		g.removeLocked(entry)
		return nil, false
	}
	return copyGrant(entry.grant), true
}

// store keeps grant under key until deadline, unless an invalidation ran
// since generation was read.
func (g *Grants) store(key grantKey, grant *proxy.AuthorizedGrant, deadline time.Time, generation uint64) bool {
	size := grantSize(key, grant)
	if size > g.opts.MaxBytes {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generation.Load() != generation {
		return false
	}
	// The core allows the key now: a refusal kept for it is over.
	g.refused.drop(key)
	if old, ok := g.entries[key]; ok {
		g.removeLocked(old)
	}
	g.evictLocked(size)
	entry := &grantEntry{key: key, grant: grant, deadline: deadline, size: size, prev: g.newest}
	if g.newest != nil {
		g.newest.next = entry
	} else {
		g.oldest = entry
	}
	g.newest = entry
	g.entries[key] = entry
	g.bytes += size
	return true
}

// evictLocked makes room for one entry of size bytes: expired entries
// first, then the oldest. Every entry lives at most cache_ms, so the oldest
// is the one closest to expiring.
func (g *Grants) evictLocked(size int) {
	now := g.now()
	for entry := g.oldest; entry != nil; {
		next := entry.next
		if !now.Before(entry.deadline) {
			g.removeLocked(entry)
		}
		entry = next
	}
	for g.oldest != nil && (len(g.entries) >= g.opts.MaxEntries || g.bytes+size > g.opts.MaxBytes) {
		g.removeLocked(g.oldest)
	}
}

func (g *Grants) removeLocked(entry *grantEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		g.oldest = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		g.newest = entry.prev
	}
	entry.prev, entry.next = nil, nil
	delete(g.entries, entry.key)
	g.bytes -= entry.size
}

// grantSize estimates the bytes an entry retains: the card's JSON plus the
// strings beside it.
func grantSize(key grantKey, grant *proxy.AuthorizedGrant) int {
	size := len(key.session) + len(key.token) + len(grant.LoginSessionID) + len(grant.Digest) + len(grant.RelayProof) + len(grant.DeliveryProof) + 128
	if data, err := json.Marshal(grant.Card); err == nil {
		size += len(data)
	}
	return size
}

// copyGrant hands each request its own grant: the serve paths take the
// card's address and may not share it with a concurrent request.
func copyGrant(grant *proxy.AuthorizedGrant) *proxy.AuthorizedGrant {
	if grant == nil {
		return nil
	}
	c := *grant
	return &c
}

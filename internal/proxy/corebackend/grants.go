// Package corebackend implements the seams of internal/proxy (backend.go)
// for a proxy that holds only its node key: every answer comes from the
// core, over the signed self/proxy routes (nodecontrol.ProxyCore).
package corebackend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// GrantCacheFor is how long an allowed decision is reused before the core
// is asked again, never past the access token's expiry. Revocations reach
// the cache sooner, by the revocation sync (SyncEvery).
const GrantCacheFor = 2 * time.Second

// Default bounds of the grant cache and of the calls behind it. A grant
// carries a whole recipe; a proxy at its busiest holds a few thousand
// distinct viewers' sessions for two seconds. A core that answers in 20 ms
// serves 200 authorize calls a second through four in flight; the bound is
// what a slow core is not asked past.
const (
	DefaultMaxGrantEntries   = 4096
	DefaultMaxGrantBytes     = 16 << 20
	DefaultMaxAuthorizeCalls = 64
)

// authorizeTimeout bounds the one core call a group of coalesced requests
// waits for, apart from any one request's own context.
const authorizeTimeout = 10 * time.Second

var grantGuards = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_proxy_grant_guard_total",
	Help: "Header-authenticated media requests a key-only proxy answered without the core's decision, by guard: killed (the revocation sync had denied the session), busy (the authorize calls in flight were at their bound, 503).",
}, []string{"guard"})

// KillList is the denied playback session and transport ids a revocation
// sync holds. *Revocations implements it.
type KillList interface {
	// Killed reports whether one of ids is refused.
	Killed(ids ...string) bool
}

// GrantsOptions tunes Grants. The zero value is the default.
type GrantsOptions struct {
	// MaxEntries and MaxBytes bound what the cache retains; 0 is the
	// default.
	MaxEntries, MaxBytes int
	// MaxCalls bounds the authorize calls in flight at once; 0 is
	// DefaultMaxAuthorizeCalls. A request past it is answered 503.
	MaxCalls int
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Grants is the proxy.GrantAuthorizer of a proxy that holds only its node
// key: each /stream/v3 decision is one self/proxy/authorize call, and an
// allowed decision is reused for GrantCacheFor, never past the access
// token's expiry.
//
// The cache is keyed by SHA-256 of the access token and the playback session
// id; a raw token is never retained. Only an allowed decision is kept: a
// refusal is asked about again, and a core that could not decide (503, a
// transport error) answers 503. Concurrent misses on one key wait for one
// call, at most MaxCalls calls are in flight (503 past that), and the core
// holds this proxy's authorize calls to a budget of their own. Invalidate
// drops entries as the core revokes them, and a session or transport the
// revocation sync has denied is refused here without a call (SetKillList).
// An answer that was in flight while its authority was revoked may be kept;
// the next sync lists it and drops it.
type Grants struct {
	core nodecontrol.ProxyCore
	opts GrantsOptions

	flight singleflight.Group
	// calls holds one slot per authorize call in flight.
	calls chan struct{}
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
	return &Grants{
		core: core, opts: opts, entries: make(map[grantKey]*grantEntry),
		calls: make(chan struct{}, opts.MaxCalls),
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

// AuthorizeGrant implements proxy.GrantAuthorizer.
func (g *Grants) AuthorizeGrant(ctx context.Context, playbackSessionID, accessToken string) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	if g.killed(playbackSessionID) {
		grantGuards.WithLabelValues("killed").Inc()
		return nil, ended()
	}
	key := grantKey{token: sha256.Sum256([]byte(accessToken)), session: playbackSessionID}
	if cached, ok := g.cached(key); ok {
		return g.unlessKilled(cached)
	}
	type result struct {
		grant   *proxy.AuthorizedGrant
		refusal *proxy.GrantRefusal
	}
	ch := g.flight.DoChan(string(key.token[:])+playbackSessionID, func() (any, error) {
		// The call is shared, so it runs apart from the context of the
		// request that happened to start it: that viewer going away must not
		// fail the others waiting on the same answer.
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), authorizeTimeout)
		defer cancel()
		grant, refusal := g.authorize(callCtx, key, playbackSessionID, accessToken)
		return result{grant, refusal}, nil
	})
	select {
	case res := <-ch:
		r, ok := res.Val.(result)
		if !ok || (r.grant == nil && r.refusal == nil) {
			return nil, unavailable(0)
		}
		if r.refusal != nil {
			return nil, r.refusal
		}
		return g.unlessKilled(copyGrant(r.grant))
	case <-ctx.Done():
		return nil, unavailable(0)
	}
}

// authorize asks the core and keeps an allowed decision.
func (g *Grants) authorize(ctx context.Context, key grantKey, playbackSessionID, accessToken string) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	started := g.now()
	select {
	case g.calls <- struct{}{}:
		defer func() { <-g.calls }()
	default:
		grantGuards.WithLabelValues("busy").Inc()
		return nil, unavailable(0)
	}
	answer, err := g.core.AuthorizeProxyGrant(ctx, nodecontrol.ProxyAuthorizeRequest{
		PlaybackSessionID: playbackSessionID, AccessToken: accessToken,
	})
	if err != nil {
		return nil, coreFailure(ctx, playbackSessionID, err)
	}
	if !answer.Allow {
		r := answer.Refusal
		return nil, &proxy.GrantRefusal{Status: r.Status, Code: r.Code, Message: r.Message, RetryAfter: r.RetryAfter}
	}
	grant := &proxy.AuthorizedGrant{
		Card: *answer.Grant, LoginSessionID: answer.LoginSessionID, UserID: answer.UserID,
		Digest: answer.Digest, RelayProof: answer.RelayProof,
	}
	// Counted from before the call, so the time the call took is never
	// added to the reuse.
	deadline := started.Add(GrantCacheFor)
	if answer.ExpiresAt > 0 {
		if expires := time.Unix(answer.ExpiresAt, 0); expires.Before(deadline) {
			deadline = expires
		}
	}
	if deadline.After(g.now()) {
		g.store(key, grant, deadline)
	}
	return grant, nil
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

// ended is the refusal of a session the revocation sync has denied, as the
// core answers one.
func ended() *proxy.GrantRefusal {
	return &proxy.GrantRefusal{Status: http.StatusGone, Code: proxyauth.CodeEnded, Message: "Playback session ended"}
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

// store keeps grant under key until deadline.
func (g *Grants) store(key grantKey, grant *proxy.AuthorizedGrant, deadline time.Time) {
	size := grantSize(key, grant)
	if size > g.opts.MaxBytes {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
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
}

// evictLocked makes room for one entry of size bytes: expired entries
// first, then the oldest. Every entry lives at most GrantCacheFor, so the
// oldest is the one closest to expiring.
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
	size := len(key.session) + len(key.token) + len(grant.LoginSessionID) + len(grant.Digest) + len(grant.RelayProof) + 128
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

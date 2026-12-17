package corebackend

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// What keeps /stream/v3 requests that need no credential from spending the
// proxy's authorize budget on the core, which every header-authenticated
// viewer of the proxy shares: a refusal is answered again for a short time
// without a call (refusals), one client address may start only so many
// calls (clientBudget), and only so many calls are in flight at once
// (Grants.calls). The revocation sync has a budget of its own on the core,
// so none of this is what keeps revocation working; it keeps the other
// viewers authorized.

// Defaults of the guards.
const (
	// DefaultRefusalCacheMillis is the longest a refusal is answered again
	// without asking the core: the grant cache's default length. The
	// proxy's own grant_cache_ms shortens it, and 0 turns it off with the
	// grant cache.
	DefaultRefusalCacheMillis = 2000
	// DefaultMaxAuthorizeCalls bounds the authorize calls in flight. A core
	// that answers in 20 ms serves 200 calls a second, the whole budget,
	// through four of them; the bound is what a slow core is not asked
	// past.
	DefaultMaxAuthorizeCalls = 64
	// DefaultClientMissRate and DefaultClientMissBurst are the authorize
	// calls one client address may start, a second and at once. A viewer
	// costs one call per grant_cache_ms and session, so the rate is a
	// hundred viewers behind one address at the default cache, and a
	// quarter of the proxy's budget on one API server.
	DefaultClientMissRate  = 50
	DefaultClientMissBurst = 100
)

const (
	// maxRefusals bounds the refusals kept, the oldest dropped first.
	maxRefusals = 4096
	// maxRefusalSessionBytes and maxRefusalTextBytes bound one kept
	// refusal: the session id comes from the request's URL, and the code
	// and message from the core.
	maxRefusalSessionBytes = 256
	maxRefusalTextBytes    = 512
	// maxClientBuckets bounds the client addresses counted. Past it an
	// address that is not counted is not limited.
	maxClientBuckets = 16_384
)

var grantGuards = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_proxy_grant_guard_total",
	Help: "Header-authenticated media requests a key-only proxy answered without the core's decision, by guard: killed (the revocation sync had denied the session), refused (a refusal answered again within the refusal cache), client_limit (the client address started too many authorize calls, 429), busy (the authorize calls in flight were at their bound, 503), raced (a revocation was applied while the decision was in flight, twice, 503).",
}, []string{"guard"})

// KillList is the denied playback session and transport ids a revocation
// sync holds. *Revocations implements it.
type KillList interface {
	// Killed reports whether one of ids is refused.
	Killed(ids ...string) bool
}

// reusableRefusal reports whether a refusal of the core may be answered
// again without asking: one about the token or the session that a new
// playback plan does not change. A missing grant (404) and an unbound route
// (409) are what a new plan fixes, so a client that asks for one must hear
// the new answer on its next request; a 503 or a 429 is no decision at all.
func reusableRefusal(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return true
	}
	return false
}

// refusals is the negative side of the grant cache: the refusals the core
// decided, kept under the same key as a grant and never past
// DefaultRefusalCacheMillis, so a refused token cannot be answered as
// refused for longer than an allowed one is reused.
type refusals struct {
	mu      sync.Mutex
	entries map[grantKey]refusalEntry
	// order is the kept keys, oldest first, each with the deadline it was
	// kept under: a slot whose deadline is not its entry's is stale.
	order []refusalSlot
}

type refusalEntry struct {
	refusal  proxy.GrantRefusal
	deadline time.Time
}

type refusalSlot struct {
	key      grantKey
	deadline time.Time
}

// get returns the refusal kept for key, when it is still current.
func (r *refusals) get(key grantKey, now time.Time) (*proxy.GrantRefusal, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.deadline) {
		delete(r.entries, key)
		return nil, false
	}
	refusal := entry.refusal
	return &refusal, true
}

// put keeps refusal for key until deadline.
func (r *refusals) put(key grantKey, refusal proxy.GrantRefusal, deadline, now time.Time) {
	if len(key.session) > maxRefusalSessionBytes || len(refusal.Code)+len(refusal.Message) > maxRefusalTextBytes {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[grantKey]refusalEntry)
	}
	for len(r.order) > 0 && (len(r.order) >= maxRefusals || !now.Before(r.order[0].deadline)) {
		oldest := r.order[0]
		r.order = r.order[1:]
		if entry, ok := r.entries[oldest.key]; ok && entry.deadline.Equal(oldest.deadline) {
			delete(r.entries, oldest.key)
		}
	}
	r.entries[key] = refusalEntry{refusal: refusal, deadline: deadline}
	r.order = append(r.order, refusalSlot{key: key, deadline: deadline})
}

// drop forgets the refusal kept for key: the core has allowed it since.
func (r *refusals) drop(key grantKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}

func (r *refusals) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// clientBudget is one token bucket per client address, for the authorize
// calls an address may start.
type clientBudget struct {
	rate, burst float64

	mu      sync.Mutex
	buckets map[string]*clientBucket
	swept   time.Time
}

type clientBucket struct {
	tokens float64
	at     time.Time
}

// allow takes one call from client's bucket, or reports that it is empty.
// A client it cannot name, or cannot count because the buckets are at their
// bound, is allowed.
func (b *clientBudget) allow(client string, now time.Time) bool {
	if client == "" || b.rate <= 0 || b.burst < 1 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	bucket, ok := b.buckets[client]
	if !ok {
		if len(b.buckets) >= maxClientBuckets && !b.sweepLocked(now) {
			return true
		}
		if b.buckets == nil {
			b.buckets = make(map[string]*clientBucket)
		}
		bucket = &clientBucket{tokens: b.burst, at: now}
		b.buckets[client] = bucket
	}
	if elapsed := now.Sub(bucket.at).Seconds(); elapsed > 0 {
		bucket.tokens = min(b.burst, bucket.tokens+elapsed*b.rate)
		bucket.at = now
	}
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

// sweepLocked drops the buckets that have refilled, at most once a second,
// and reports whether there is room for another.
func (b *clientBudget) sweepLocked(now time.Time) bool {
	if now.Sub(b.swept) >= time.Second {
		b.swept = now
		for client, bucket := range b.buckets {
			if bucket.tokens+now.Sub(bucket.at).Seconds()*b.rate >= b.burst {
				delete(b.buckets, client)
			}
		}
	}
	return len(b.buckets) < maxClientBuckets
}

// sharedAddressSpace is 100.64.0.0/10 (RFC 6598): carrier-grade NAT's inner
// addresses and overlay networks, never a client's address on the internet.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// clientOf is the address a request's authorize calls are counted under, or
// "" for one that is not counted: the client address the trusted-proxy
// resolver stands behind, an IPv6 address by its /64. A request forwarded
// for a client the resolver could not name, and one from a private or
// loopback address, carries the address of whatever forwarded it (a reverse
// proxy that is not among the trusted proxies), which every viewer behind
// it shares; counting those would refuse all of them together.
func clientOf(ctx context.Context) string {
	if clientip.ForwardedClientUnknown(ctx) {
		return ""
	}
	addr, err := netip.ParseAddr(clientip.FromContext(ctx))
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || sharedAddressSpace.Contains(addr) {
		return ""
	}
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

// ended is the refusal of a session the revocation sync has denied, as the
// core answers one.
func ended() *proxy.GrantRefusal {
	return &proxy.GrantRefusal{Status: http.StatusGone, Code: proxyauth.CodeEnded, Message: "Playback session ended"}
}

// tooMany is the refusal of a client address past its budget of calls.
func tooMany() *proxy.GrantRefusal {
	return &proxy.GrantRefusal{
		Status: http.StatusTooManyRequests, Code: "rate_limit_exceeded",
		Message: "Too many requests. Please retry after 1 seconds.", RetryAfter: 1,
	}
}

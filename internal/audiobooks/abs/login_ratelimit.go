package abs

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// loginLimitBurst caps the number of authentication attempts a single client
// address can make in quick succession. The token bucket refills at
// loginLimitPerToken (10/min ≈ one every 6s), so a bursty client can spend
// the burst and then must wait. Tuned to be invisible to legitimate listeners
// (who attempt login once and succeed) while making credential-stuffing
// expensive.
//
// loginPeerBudgetMultiplier sizes the shared transport-peer budget charged on
// proxied requests (where the resolved client differs from the transport peer
// on the default network path), matching the native listener's
// authPeerBudgetMultiplier. One client over its own limit does not spend the
// peer budget or lock out other clients behind the same proxy, while rotating
// forwarding headers through a trusted proxy is still bounded by the peer cap.
const (
	loginLimitBurst           = 10
	loginLimitPerToken        = 6 * time.Second
	loginPeerBudgetMultiplier = 10
	loginPeerLimitBurst       = loginLimitBurst * loginPeerBudgetMultiplier
	loginPeerLimitPerToken    = loginLimitPerToken / loginPeerBudgetMultiplier
	loginLimitIdle            = 10 * time.Minute
	loginLimitGCEvery         = 5 * time.Minute
)

type loginLimiterEntry struct {
	limiter *rate.Limiter
	last    time.Time
}

// LoginLimiter is a process-local per-client rate limiter for the ABS
// authentication paths (/login, /auth/refresh, /api/me/password). Each
// resolved client address gets its own bucket; proxied requests on the default
// network path also spend a looser shared transport-peer bucket.
//
// Construct one per process (in server wiring) and inject via
// Dependencies.LoginLimiter. Constructing one per Handler would leak a
// janitor goroutine on every reconfigure.
type LoginLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*loginLimiterEntry
	stopCh   chan struct{}
	stopOnce sync.Once
}

// NewLoginLimiter builds a limiter and starts its background janitor. The
// janitor exits when Stop() is called.
func NewLoginLimiter() *LoginLimiter {
	l := &LoginLimiter{
		buckets: make(map[string]*loginLimiterEntry),
		stopCh:  make(chan struct{}),
	}
	go l.janitor()
	return l
}

// Stop terminates the janitor goroutine. Safe to call multiple times.
func (l *LoginLimiter) Stop() { l.stopOnce.Do(func() { close(l.stopCh) }) }

func (l *LoginLimiter) allowRequest(r *http.Request) bool {
	if l == nil {
		return true
	}
	clientKey, peerKey := loginRateLimitKeys(r)
	return l.allowPair(clientKey, peerKey)
}

func (l *LoginLimiter) allowPair(clientKey, peerKey string) bool {
	if clientKey == "" {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	ck := "client:" + clientKey
	ce := l.buckets[ck]
	if ce != nil {
		ce.last = now
		if ce.limiter.TokensAt(now) < 1 {
			return false
		}
	}

	if peerKey != "" {
		pk := "peer:" + peerKey
		pe := l.buckets[pk]
		if pe == nil {
			pe = &loginLimiterEntry{
				limiter: rate.NewLimiter(rate.Every(loginPeerLimitPerToken), loginPeerLimitBurst),
			}
			l.buckets[pk] = pe
		}
		pe.last = now
		if !pe.limiter.AllowN(now, 1) {
			return false
		}
	}

	if ce == nil {
		ce = &loginLimiterEntry{
			limiter: rate.NewLimiter(rate.Every(loginLimitPerToken), loginLimitBurst),
			last:    now,
		}
		l.buckets[ck] = ce
	}
	return ce.limiter.AllowN(now, 1)
}

func (l *LoginLimiter) janitor() {
	ticker := time.NewTicker(loginLimitGCEvery)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-loginLimitIdle)
			l.mu.Lock()
			for k, e := range l.buckets {
				if e.last.Before(cutoff) {
					delete(l.buckets, k)
				}
			}
			l.mu.Unlock()
		}
	}
}

// loginRateLimitKeys returns the per-client rate-limit key and, for proxied
// requests on the default network path, the transport peer's key.
//
// When clientip.Middleware has run, FromContext holds the resolved client IP
// (forwarding headers are trusted only from a configured trusted proxy or a
// network access provider) and PeerIP holds the pre-overwrite transport peer.
// Public IPv6 addresses count by their /64 (ratelimit.SourceKey). When client and
// peer differ on the default network path, peerKey is returned so the shared
// peer cap bounds forwarding-header rotation; network access ingress writes
// the header itself and skips the peer cap, matching the native listener.
// Without clientip.Middleware, r.RemoteAddr is used directly and forwarding
// headers are never consulted.
func loginRateLimitKeys(r *http.Request) (clientKey, peerKey string) {
	if r == nil {
		return "", ""
	}
	ctx := r.Context()
	client := normalizeAddr(clientip.FromContext(ctx))
	peer := clientip.PeerIP(ctx)
	if client == "" {
		client = normalizeAddr(r.RemoteAddr)
	}
	if client == "" {
		client = peer
	}
	if client == "" {
		return "", ""
	}
	if peer != "" && peer != client && netaccess.PathFromContext(ctx).IsDefault() {
		peerKey = ratelimit.SourceKey(peer)
	}
	return ratelimit.SourceKey(client), peerKey
}

func normalizeAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	if len(addr) > 1 && addr[0] == '[' && addr[len(addr)-1] == ']' {
		addr = addr[1 : len(addr)-1]
	}
	if ip := net.ParseIP(addr); ip != nil {
		return ip.String()
	}
	return addr
}

// clientIP returns the transport-peer rate-limit key for a request, counting a
// public IPv6 peer by its /64 as on the native listener (ratelimit.SourceKey).
// Used by single-bucket unauthenticated slug limiters (public shares and RSS
// feeds) that do not maintain a separate transport-peer cap.
//
// r.RemoteAddr is not that peer once clientip.Middleware has run — it has been
// replaced with the header-derived viewer address. PeerFromContext carries the
// pre-overwrite address; RemoteAddr is only correct when the middleware is
// absent.
func clientIP(r *http.Request) string {
	addr := r.RemoteAddr
	if peer := clientip.PeerFromContext(r.Context()); peer != "" {
		addr = peer
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ratelimit.SourceKey(addr)
	}
	return ratelimit.SourceKey(host)
}

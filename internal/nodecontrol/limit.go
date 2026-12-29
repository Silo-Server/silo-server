package nodecontrol

import (
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Per-node request budget for the node's background calls (config, report,
// logs, health-changed and revoke-recipes) on one API replica. A healthy node
// sends about one and a half a second (a report every second, a log batch
// every two, a configuration poll every thirty seconds, a rare health change
// or revoke), plus retries and split log batches, so the budget sits well
// above that and only a node that has gone wrong, or a stolen key, meets it.
const (
	nodeWriteRate  rate.Limit = 20
	nodeWriteBurst int        = 60
)

// Per-node budget for registration on one API replica, far below the
// background budget. A node registers once when it starts and, against a core
// that would not take it, every thirty seconds. A changed declaration commits
// a configuration revision and makes every API server reload its node pools,
// so a node that kept changing one must not be able to do that twenty times a
// second. The burst covers a node restarting several times in a row.
const (
	nodeRegistrationBurst int = 6
	// maxRegistrationBodyBytes bounds a registration: a dozen short fields.
	maxRegistrationBodyBytes = 16 << 10
)

// nodeRegistrationRate refills one registration every ten seconds.
var nodeRegistrationRate = rate.Every(10 * time.Second)

// Per-node request budget for the calls on a viewer's path (resolve and
// sources/open) on one API replica, separate from the background budget so a
// burst of either never refuses the other.
//
// Every progressive remux GET or HEAD resolves once, every job start opens
// its source once, and a lost session's rebuild does both. A node at 64
// concurrent jobs, all progressive remux, whose players each send two range
// requests a second, resolves 128 times a second; source renewals add one
// call per source every 20 minutes. The worst burst is a restarted node whose
// 64 sessions all rebuild at once while their players seek: a resolve, an
// open and about four range requests each, 384 calls. The rate and burst sit
// above both, so a busy node never meets them, while a loop on a stolen key is
// held to a few hundred catalog reads a second instead of whatever the
// Postgres pool can be made to serve.
const (
	nodePlaybackRate  rate.Limit = 200
	nodePlaybackBurst int        = 600
)

// Per-proxy budget of self/proxy/authorize on one API replica, apart from
// every other budget. A header-authenticated media request whose bearer the
// proxy holds no decision for costs one authorize call, and that request
// needs no credential at all: anyone who can reach the proxy can spend this
// budget with junk tokens. On a budget of its own a flood refuses only other
// header-authenticated requests on that proxy, never its revocation sync,
// its relays, its downloads or its token routes. The numbers are the
// viewer-path ones: a proxy reuses an allowed decision for two seconds, so
// 200 a second is 400 viewers' decisions on one replica.
const (
	proxyAuthorizeRate  rate.Limit = 200
	proxyAuthorizeBurst int        = 600
)

// Per-proxy budget of self/proxy/download-budget on one API replica, apart
// from every other budget. A capped transfer through a proxy asks for a lease
// about every 250 ms, four calls a second, so a proxy sending 100 capped
// downloads at once asks 400 times a second; on the viewer-path budget that
// shared with relay permits, about 50 such transfers would refuse the relays
// of every HLS and remux viewer on the proxy. Each call is one reservation in
// the shared Redis buckets, so a loop on a stolen key is held to that.
const (
	proxyDownloadBudgetRate  rate.Limit = 400
	proxyDownloadBudgetBurst int        = 1200
)

// Per-proxy budget of self/proxy/sync on one API replica, apart from every
// other budget: the sync is how a proxy learns that authority it serves
// under has ended, so nothing viewers send may refuse it. A proxy sends one
// reconcile a second, in as many calls as its lists need at 2,000 entries
// each (50 at its bound of 100,000 recent ids), so a proxy at every bound
// stays under the rate.
const (
	proxySyncRate  rate.Limit = 100
	proxySyncBurst int        = 200
)

// Per-node byte budget for log batches on one API replica. The request budget
// alone would let a node send its 1 MiB body bound twenty times a second into
// operational_logs. A node's log lines, FFmpeg output included, come to a few
// kilobytes a second per session, so the rate sits far above a busy node, and
// the burst takes the backlog a node ships after the core was unreachable.
// Only a node that has gone wrong, or a stolen key, meets it.
const (
	nodeLogBytesRate  rate.Limit = 128 << 10
	nodeLogBytesBurst int        = 4 << 20
)

// Per-node budget of the delivery keys a proxy's reports may create on one
// API replica. Each key lives up to nodesessions.DeliveryWindow (36 minutes),
// so this budget, not the request budget, is what bounds the keys a node can
// leave behind. A proxy creates keys only when a session it serves first gets
// a media or contact record (three keys at most: media, its legacy mirror and
// contact); extending a key that exists is free. The rate is far above a busy
// proxy's new sessions, and the burst takes a full report's worth of sessions
// at once, as after a Redis restart. A proxy pinned at the rate leaves at most
// 50 x 36 x 60 = 108,000 keys on one replica's account.
const (
	nodeDeliveryKeyRate  rate.Limit = 50
	nodeDeliveryKeyBurst int        = 3 * MaxReportSessions
)

// nodeLimiter holds one token bucket per authenticated node. Its keys are
// verified node ids, so it grows only with the number of nodes.
type nodeLimiter struct {
	limit rate.Limit
	burst int
	now   func() time.Time

	mu      sync.Mutex
	buckets map[int]*rate.Limiter
}

func newNodeLimiter(limit rate.Limit, burst int) *nodeLimiter {
	return &nodeLimiter{limit: limit, burst: burst, now: time.Now, buckets: make(map[int]*rate.Limiter)}
}

func (l *nodeLimiter) allow(nodeID int) bool { return l.allowN(nodeID, 1) }

// allowN takes n tokens from nodeID's bucket, or none when it holds fewer.
func (l *nodeLimiter) allowN(nodeID, n int) bool {
	l.mu.Lock()
	bucket, ok := l.buckets[nodeID]
	if !ok {
		bucket = rate.NewLimiter(l.limit, l.burst)
		l.buckets[nodeID] = bucket
	}
	l.mu.Unlock()
	return bucket.AllowN(l.now(), n)
}

// available is how many whole tokens nodeID's bucket holds now, taking none.
func (l *nodeLimiter) available(nodeID int) int {
	l.mu.Lock()
	bucket, ok := l.buckets[nodeID]
	if !ok {
		bucket = rate.NewLimiter(l.limit, l.burst)
		l.buckets[nodeID] = bucket
	}
	l.mu.Unlock()
	return max(int(bucket.TokensAt(l.now())), 0)
}

// LimitNode answers 429 to a node that spends its background budget on this
// replica. It runs after RequireNode, which supplies the node's id; a request
// without one is refused as RequireNode would.
func (s *Server) LimitNode(next http.Handler) http.Handler {
	return limitWith(s.limiter, next)
}

// LimitNodePlayback answers 429 to a node that spends its viewer-path budget
// (a transcode node's resolve and sources/open; a proxy's relay-permits) on
// this replica. The node treats that 429 as any other answer it can retry: a
// 503 to the relay, a retried renewal.
func (s *Server) LimitNodePlayback(next http.Handler) http.Handler {
	return limitWith(s.playbackLimiter, next)
}

// LimitProxyAuthorize answers 429 to a proxy that spends its authorize
// budget on this replica. The proxy answers that viewer 503.
func (s *Server) LimitProxyAuthorize(next http.Handler) http.Handler {
	return limitWith(s.authorizeLimiter, next)
}

// LimitProxyDownloadBudget answers 429 to a proxy that spends its
// download-budget budget on this replica. For download-budget the proxy waits
// for the Retry-After and asks again. For download-transfers it answers a
// starting client 503, or asks again at the next renewal.
func (s *Server) LimitProxyDownloadBudget(next http.Handler) http.Handler {
	return limitWith(s.budgetLimiter, next)
}

// LimitProxySync answers 429 to a proxy that spends its sync budget on this
// replica. The proxy keeps what it has and asks again.
func (s *Server) LimitProxySync(next http.Handler) http.Handler {
	return limitWith(s.syncLimiter, next)
}

// LimitNodeRegistration answers 429 to a node that spends its registration
// budget on this replica. The node retries a 429 with its usual backoff.
func (s *Server) LimitNodeRegistration(next http.Handler) http.Handler {
	return limitWith(s.registrationLimiter, next)
}

func limitWith(limiter *nodeLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := NodeID(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !limiter.allow(id) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

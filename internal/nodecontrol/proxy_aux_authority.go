package nodecontrol

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// ArtifactMissReporter is the authoritative transition of a remote download
// artifact its origin node no longer holds (*downloads.ArtifactManager): it
// requeues the artifact while the exact locator still owns its ready row, and
// does nothing otherwise, so a repeated or stale report changes nothing.
type ArtifactMissReporter interface {
	ReportRemoteArtifactMissing(ctx context.Context, artifactID, originNodeURL, originArtifactID string) error
}

// ProxyArtifactMisses is the core's authority of POST
// self/proxy/artifact-missing. The proxy sends nothing but the client's
// download token: the artifact row, origin node and origin artifact all come
// from the verified token, never from the proxy, and the token must be bound
// to the calling proxy.
type ProxyArtifactMisses struct {
	tokens   streamtoken.Verifier
	reporter ArtifactMissReporter
}

var _ ProxyArtifactAuthority = (*ProxyArtifactMisses)(nil)

// NewProxyArtifactMisses returns the authority. tokens verifies download
// tokens as this core minted them.
func NewProxyArtifactMisses(tokens streamtoken.Verifier, reporter ArtifactMissReporter) *ProxyArtifactMisses {
	return &ProxyArtifactMisses{tokens: tokens, reporter: reporter}
}

// ReportArtifactMissing implements ProxyArtifactAuthority. A token that does
// not verify, or is no download token, is 403 invalid_token; one bound to
// another proxy, or to none, 403 wrong_proxy; one that names no artifact row
// or remote artifact, 404 not_found.
func (a *ProxyArtifactMisses) ReportArtifactMissing(ctx context.Context, proxyID int, req ArtifactMissingRequest) error {
	if a == nil || a.tokens == nil || a.reporter == nil {
		return errors.New("artifact-missing: authority not configured")
	}
	claims, err := a.tokens.Verify(req.DownloadToken)
	if err != nil || claims == nil {
		return &ProxyRouteError{Status: http.StatusForbidden, Reason: ProxyRefusalInvalidToken}
	}
	switch claims.PlayMethod {
	case streamtoken.PlayMethodDownload, streamtoken.PlayMethodToneMapDownload:
	default:
		return &ProxyRouteError{Status: http.StatusForbidden, Reason: ProxyRefusalInvalidToken}
	}
	if downloadTokenProxy(claims) != proxyID || proxyID <= 0 {
		return &ProxyRouteError{Status: http.StatusForbidden, Reason: ProxyRefusalWrongProxy}
	}
	if strings.TrimSpace(claims.DownloadArtifactRowID) == "" || strings.TrimSpace(claims.TranscodeNode) == "" ||
		!downloadprepare.ValidArtifactID(claims.DownloadArtifactID) {
		return &ProxyRouteError{Status: http.StatusNotFound, Reason: ProxyRefusalNotFound}
	}
	return a.reporter.ReportRemoteArtifactMissing(ctx, claims.DownloadArtifactRowID, claims.TranscodeNode, claims.DownloadArtifactID) //nolint:wrapcheck // Answered as 503.
}

// downloadTokenProxy is the proxy a download token is bound to: pxnid, or
// renid in a token that names its egress proxy that way. A token that names
// two different proxies is bound to none.
func downloadTokenProxy(claims *streamtoken.Claims) int {
	switch {
	case claims.ProxyNodeID > 0 && claims.RoutingEgressNodeID > 0 && claims.ProxyNodeID != claims.RoutingEgressNodeID:
		return 0
	case claims.ProxyNodeID > 0:
		return claims.ProxyNodeID
	case claims.RoutingEgressNodeID > 0:
		return claims.RoutingEgressNodeID
	}
	return 0
}

// DownloadBudgetReserver takes download bytes from the budgets every server
// shares (*downloads.BandwidthManager): up to one lease for an account,
// asked for by a proxy, the wait before the bytes may be sent, and 0 bytes
// with the wait before asking again when the reservation would wait too long
// or the server-wide budget already owes that proxy a lease.
type DownloadBudgetReserver interface {
	Reserve(ctx context.Context, proxyID, userID, bytes int) (int, time.Duration, error)
}

// Bounds on the accounts one proxy leases for. A proxy names the accounts
// itself and the core does not look them up; each distinct account costs a
// per-account bucket (a Redis key, or an in-process limiter), so one proxy
// may name at most MaxProxyBudgetAccounts distinct accounts per
// proxyBudgetAccountWindow on each API server. Leases for more are refused
// until the window turns. A proxy relays downloads for far fewer accounts at
// once than this.
const (
	MaxProxyBudgetAccounts   = 512
	proxyBudgetAccountWindow = time.Minute
)

var (
	proxyBudgetLeasedBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_download_budget_leased_bytes_total",
		Help: "Download bytes this API server leased to a key-only proxy from the shared download budgets, by proxy node id.",
	}, []string{shadowNodeLabel})
	proxyBudgetAccountsRefused = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_download_budget_accounts_refused_total",
		Help: "Download budget lease items refused because the proxy named more distinct accounts within a minute than one proxy may, by proxy node id.",
	}, []string{shadowNodeLabel})
)

// proxyAccountWindow is the distinct accounts one proxy leased for since
// start.
type proxyAccountWindow struct {
	start    time.Time
	accounts map[int]struct{}
}

// proxyBudgetDeadline bounds one lease call on the core, well inside the
// proxy's own wait for it.
const proxyBudgetDeadline = 1500 * time.Millisecond

// ProxyDownloadBudget is the core's authority of POST
// self/proxy/download-budget: each item is one reservation from the shared
// buckets, charged once, the same buckets the core's own transfers pay from.
type ProxyDownloadBudget struct {
	reserver DownloadBudgetReserver
	valid    time.Duration
	now      func() time.Time

	mu      sync.Mutex
	windows map[int]*proxyAccountWindow
}

var _ ProxyBudgetAuthority = (*ProxyDownloadBudget)(nil)

// NewProxyDownloadBudget returns the authority. valid is how long a grant
// stays spendable after the answer (downloads.BudgetLeaseValidity).
func NewProxyDownloadBudget(reserver DownloadBudgetReserver, valid time.Duration) *ProxyDownloadBudget {
	return &ProxyDownloadBudget{reserver: reserver, valid: valid, now: time.Now, windows: map[int]*proxyAccountWindow{}}
}

// admitAccount reports whether proxyID may lease for userID now, counting the
// account into the proxy's window, and otherwise the wait until the window
// turns. Windows of proxies that have not asked for a window's length are
// dropped when another proxy starts one.
func (b *ProxyDownloadBudget) admitAccount(proxyID, userID int, now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	window := b.windows[proxyID]
	if window == nil {
		for id, other := range b.windows {
			if now.Sub(other.start) >= 2*proxyBudgetAccountWindow {
				delete(b.windows, id)
			}
		}
		window = &proxyAccountWindow{start: now, accounts: map[int]struct{}{}}
		b.windows[proxyID] = window
	}
	if now.Sub(window.start) >= proxyBudgetAccountWindow {
		window.start = now
		clear(window.accounts)
	}
	if _, seen := window.accounts[userID]; seen {
		return true, 0
	}
	if len(window.accounts) >= MaxProxyBudgetAccounts {
		return false, window.start.Add(proxyBudgetAccountWindow).Sub(now)
	}
	window.accounts[userID] = struct{}{}
	return true, 0
}

// LeaseDownloadBudget implements ProxyBudgetAuthority. Every reservation is
// made for the calling proxy (proxyID): the reserver lets the server-wide
// bucket owe it at most one lease, and an account beyond the proxy's
// MaxProxyBudgetAccounts for the window is refused without a reservation.
// A failed reservation fails the call (503): the proxy then spends what it
// holds and paces by its own caps. Reservations already made in that call
// are not handed back, so a failure can only over-charge the budget, never
// under-charge it.
func (b *ProxyDownloadBudget) LeaseDownloadBudget(ctx context.Context, proxyID int, req DownloadBudgetRequest) (*DownloadBudgetResponse, error) {
	if b == nil || b.reserver == nil || b.valid <= 0 || proxyID <= 0 {
		return nil, errors.New("download-budget: authority not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, proxyBudgetDeadline)
	defer cancel()
	node := strconv.Itoa(proxyID)
	leased := 0
	defer func() {
		if leased > 0 {
			proxyBudgetLeasedBytes.WithLabelValues(node).Add(float64(leased))
		}
	}()
	answer := &DownloadBudgetResponse{Grants: make([]DownloadBudgetGrant, 0, len(req.Requests)), ValidMillis: int(b.valid / time.Millisecond)}
	for _, item := range req.Requests {
		if ok, wait := b.admitAccount(proxyID, item.UserID, b.now()); !ok {
			proxyBudgetAccountsRefused.WithLabelValues(node).Inc()
			answer.Grants = append(answer.Grants, DownloadBudgetGrant{UserID: item.UserID, RetryAfterMillis: millisCeil(wait)})
			continue
		}
		bytes, wait, err := b.reserver.Reserve(ctx, proxyID, item.UserID, item.Bytes)
		if err != nil {
			return nil, err //nolint:wrapcheck // Answered as 503.
		}
		granted := min(max(bytes, 0), item.Bytes)
		leased += granted
		answer.Grants = append(answer.Grants, DownloadBudgetGrant{UserID: item.UserID, Bytes: granted, RetryAfterMillis: millisCeil(wait)})
	}
	return answer, nil
}

// millisCeil is d in whole milliseconds, rounded up.
func millisCeil(d time.Duration) int {
	return int((d + time.Millisecond - 1) / time.Millisecond)
}

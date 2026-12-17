package nodecontrol

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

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
// shares (*downloads.BandwidthManager): up to one lease for an account, the
// wait before the bytes may be sent, and 0 bytes with the wait before asking
// again when the reservation would wait too long.
type DownloadBudgetReserver interface {
	Reserve(ctx context.Context, userID, bytes int) (int, time.Duration, error)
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
}

var _ ProxyBudgetAuthority = (*ProxyDownloadBudget)(nil)

// NewProxyDownloadBudget returns the authority. valid is how long a grant
// stays spendable after the answer (downloads.BudgetLeaseValidity).
func NewProxyDownloadBudget(reserver DownloadBudgetReserver, valid time.Duration) *ProxyDownloadBudget {
	return &ProxyDownloadBudget{reserver: reserver, valid: valid}
}

// LeaseDownloadBudget implements ProxyBudgetAuthority. A failed reservation
// fails the call (503): the proxy then spends what it holds and paces by its
// own caps. Reservations already made in that call are not handed back, so a
// failure can only over-charge the budget, never under-charge it.
func (b *ProxyDownloadBudget) LeaseDownloadBudget(ctx context.Context, _ int, req DownloadBudgetRequest) (*DownloadBudgetResponse, error) {
	if b == nil || b.reserver == nil || b.valid <= 0 {
		return nil, errors.New("download-budget: authority not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, proxyBudgetDeadline)
	defer cancel()
	answer := &DownloadBudgetResponse{Grants: make([]DownloadBudgetGrant, 0, len(req.Requests)), ValidMillis: int(b.valid / time.Millisecond)}
	for _, item := range req.Requests {
		bytes, wait, err := b.reserver.Reserve(ctx, item.UserID, item.Bytes)
		if err != nil {
			return nil, err //nolint:wrapcheck // Answered as 503.
		}
		answer.Grants = append(answer.Grants, DownloadBudgetGrant{
			UserID: item.UserID, Bytes: min(max(bytes, 0), item.Bytes), RetryAfterMillis: int((wait + time.Millisecond - 1) / time.Millisecond),
		})
	}
	return answer, nil
}

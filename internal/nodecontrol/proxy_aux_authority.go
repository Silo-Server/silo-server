package nodecontrol

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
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
	claims, err := VerifyDownloadToken(a.tokens, proxyID, req.DownloadToken)
	if err != nil {
		return err
	}
	if strings.TrimSpace(claims.DownloadArtifactRowID) == "" || strings.TrimSpace(claims.TranscodeNode) == "" ||
		!downloadprepare.ValidArtifactID(claims.DownloadArtifactID) {
		return &ProxyRouteError{Status: http.StatusNotFound, Reason: ProxyRefusalNotFound}
	}
	return a.reporter.ReportRemoteArtifactMissing(ctx, claims.DownloadArtifactRowID, claims.TranscodeNode, claims.DownloadArtifactID) //nolint:wrapcheck // Answered as 503.
}

// VerifyDownloadToken returns the claims of a client's download token that is
// bound to proxyID, or the refusal of any other.
func VerifyDownloadToken(tokens streamtoken.Verifier, proxyID int, token string) (*streamtoken.Claims, error) {
	claims, err := tokens.Verify(token)
	if err != nil || !claims.AuthorizesDownload() {
		return nil, &ProxyRouteError{Status: http.StatusForbidden, Reason: ProxyRefusalInvalidToken}
	}
	if downloadTokenProxy(claims) != proxyID || proxyID <= 0 {
		return nil, &ProxyRouteError{Status: http.StatusForbidden, Reason: ProxyRefusalWrongProxy}
	}
	return claims, nil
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
// shares (*downloads.BandwidthManager): up to one lease for an account, and
// the wait before the bytes may be sent.
type DownloadBudgetReserver interface {
	Reserve(ctx context.Context, userID, bytes int) (int, time.Duration, error)
}

var proxyBudgetLeasedBytes = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_proxy_download_budget_leased_bytes_total",
	Help: "Download bytes this API server leased to a key-only proxy from the shared download budgets, by proxy node id.",
}, []string{nodeLabel})

// ProxyDownloadBudget is the core's authority of POST
// self/proxy/download-budget: one reservation from the shared buckets,
// charged once, the same buckets the core's own transfers pay from.
type ProxyDownloadBudget struct {
	reserver DownloadBudgetReserver
}

var _ ProxyBudgetAuthority = (*ProxyDownloadBudget)(nil)

// NewProxyDownloadBudget returns the authority.
func NewProxyDownloadBudget(reserver DownloadBudgetReserver) *ProxyDownloadBudget {
	return &ProxyDownloadBudget{reserver: reserver}
}

// LeaseDownloadBudget implements ProxyBudgetAuthority. A failed reservation
// fails the call (503), and the proxy paces that lease by its own caps.
func (b *ProxyDownloadBudget) LeaseDownloadBudget(ctx context.Context, proxyID int, req DownloadBudgetRequest) (*DownloadBudgetResponse, error) {
	if b == nil || b.reserver == nil || proxyID <= 0 {
		return nil, errors.New("download-budget: authority not configured")
	}
	bytes, wait, err := b.reserver.Reserve(ctx, req.UserID, req.Bytes)
	if err != nil {
		return nil, err //nolint:wrapcheck // Answered as 503.
	}
	granted := min(max(bytes, 0), req.Bytes)
	proxyBudgetLeasedBytes.WithLabelValues(strconv.Itoa(proxyID)).Add(float64(granted))
	return &DownloadBudgetResponse{Bytes: granted, RetryAfterMillis: int((wait + time.Millisecond - 1) / time.Millisecond)}, nil
}

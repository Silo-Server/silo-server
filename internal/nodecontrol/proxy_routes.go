package nodecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
)

// ProxyOptions are the authorities behind the proxy-only routes, one per
// route. A nil one answers its route 501, which is what a core that mounts
// the route without serving it says. Each takes the calling proxy's id as
// RequireNode verified it, never from the body.
type ProxyOptions struct {
	// Grants decides POST self/proxy/authorize.
	Grants ProxyGrantAuthority
	// Sync answers POST self/proxy/sync.
	Sync ProxySyncAuthority
	// Relays issues POST self/proxy/relay-permits.
	Relays ProxyRelayAuthority
	// Artifacts takes POST self/proxy/artifact-missing.
	Artifacts ProxyArtifactAuthority
	// Budget leases POST self/proxy/download-budget.
	Budget ProxyBudgetAuthority
	// Transfers answers POST self/proxy/download-transfers.
	Transfers ProxyTransferAuthority
}

// ProxyGrantAuthority decides whether a viewer may play a session on proxy
// proxyID. A viewer it refuses is an answer with Allow false and no error;
// see ProxyAuthorizeResponse.
type ProxyGrantAuthority interface {
	AuthorizeProxyGrant(ctx context.Context, proxyID int, req ProxyAuthorizeRequest) (*ProxyAuthorizeResponse, error)
}

// ProxySyncAuthority says what of the authority proxy proxyID serves under
// no longer stands.
type ProxySyncAuthority interface {
	SyncProxy(ctx context.Context, proxyID int, req ProxySyncRequest) (*ProxySyncResponse, error)
}

// ProxyRelayAuthority issues proxy proxyID a relay permit.
type ProxyRelayAuthority interface {
	RelayPermit(ctx context.Context, proxyID int, req RelayPermitRequest) (*RelayPermitResponse, error)
}

// ProxyArtifactAuthority takes proxy proxyID's report of a download artifact
// its origin node no longer has.
type ProxyArtifactAuthority interface {
	ReportArtifactMissing(ctx context.Context, proxyID int, req ArtifactMissingRequest) error
}

// ProxyBudgetAuthority leases proxy proxyID download bytes.
type ProxyBudgetAuthority interface {
	LeaseDownloadBudget(ctx context.Context, proxyID int, req DownloadBudgetRequest) (*DownloadBudgetResponse, error)
}

// ProxyTransferAuthority holds the slot of a download proxy proxyID sends.
type ProxyTransferAuthority interface {
	HoldDownloadTransfer(ctx context.Context, proxyID int, req DownloadTransferRequest) (*DownloadTransferResponse, error)
}

// ProxyRouteError is the error an authority returns to refuse a request
// with a status and reason of its own: Status is 403, 404, 409 or 410 with a
// ProxyRefusal* reason, or 429 or 503 with RetryAfter for a request worth
// sending again. Any other error is answered 503.
//
// Status is never 401. On these routes a 401 means the proxy's key was
// rejected, and the proxy acts on it.
type ProxyRouteError struct {
	Status int
	Reason string
	// RetryAfter is the Retry-After to send, in seconds; 0 sends none.
	RetryAfter int
}

func (e *ProxyRouteError) Error() string {
	return fmt.Sprintf("refused with status %d (%s)", e.Status, e.Reason)
}

// proxyCaller is the calling proxy's id, or false after answering 401
// outside a RequireNode chain.
func proxyCaller(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, ok := NodeID(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return 0, false
	}
	return id, true
}

// proxyRouteNotServed answers a proxy route whose authority this core was
// not given.
func proxyRouteNotServed(w http.ResponseWriter) {
	http.Error(w, "this server does not serve the route", http.StatusNotImplemented)
}

// decodeProxyRequest reads a proxy route's JSON body into req, or answers
// 400 and returns false.
func decodeProxyRequest(w http.ResponseWriter, r *http.Request, req any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes)).Decode(req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

// writeProxyAnswer answers a proxy route with what its authority returned:
// body as JSON on success (204 for a nil body), the status and reason of a
// ProxyRouteError, and 503 for any other error, logged at most once a
// minute per proxy and route.
func (s *Server) writeProxyAnswer(w http.ResponseWriter, r *http.Request, proxyID int, route string, body any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		s.writeProxyRefusal(w, r, proxyID, route, err)
		return
	}
	if body == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.DebugContext(r.Context(), "write proxy route answer", "component", "nodecontrol", "node_id", proxyID, "route", route, "error", err)
	}
}

func (s *Server) writeProxyRefusal(w http.ResponseWriter, r *http.Request, proxyID int, route string, err error) {
	refusal, ok := errors.AsType[*ProxyRouteError](err)
	if !ok || refusal.Status < http.StatusBadRequest || refusal.Status == http.StatusUnauthorized {
		// Not a refusal of the request: the authority could not answer, or
		// named a status that would read as the proxy's key being rejected.
		if r.Context().Err() == nil && s.warnings.Allow(reportWarning{nodeID: proxyID, kind: "proxy " + route}) {
			slog.WarnContext(r.Context(), "proxy route unavailable", "component", "nodecontrol", "node_id", proxyID, "route", route, "error", err)
		}
		w.Header().Set("Retry-After", "1")
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if refusal.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(refusal.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(refusal.Status)
	if err := json.NewEncoder(w).Encode(ProxyRefusal{Reason: refusal.Reason}); err != nil {
		slog.DebugContext(r.Context(), "write proxy route refusal", "component", "nodecontrol", "node_id", proxyID, "route", route, "error", err)
	}
}

package nodecontrol

import (
	"errors"
	"net/http"
)

// Entries of the two routes in the worker protocol registry.
const (
	proxyArtifactMissingDescription = "The calling proxy reports that the transcode node a download token names no longer has the token's artifact, or has another one, so the core prepares it again. download_token is the client's token as presented: the core takes the artifact's row, origin node and origin artifact from it, and requires it to be bound to the calling proxy. Repeating a report changes nothing more. A refusal carries its reason as JSON: 403 invalid_token or wrong_proxy, 404 not_found. 400: no token. 429: the proxy exceeded its request budget on this server. 501: this server mounts the route without serving it. 503 is transient."
	proxyDownloadBudgetDescription  = "Reserve download bytes for the calling proxy from the server-wide and per-account budgets every server shares. requests asks for bytes per account, at most 256 accounts; grants answers each in order with the bytes given (0 is a refusal) and retry_after_ms, the wait before they may be sent or asked for again. Leases are made for the calling proxy: the server-wide budget owes one proxy at most one lease, so a lease that would wait on it while the proxy's previous lease still does is refused, and one proxy may name at most 512 distinct accounts a minute on each server; an item for another account is refused until the minute turns. A grant not spent within valid_ms of the answer is lost. Each answer spends budget, so a repeated request reserves again. 400: a malformed request. 429: the proxy exceeded its viewer-path budget on this server. 501: this server mounts the route without serving it. 503 is transient: the proxy spends what it still holds and then paces downloads by its own caps."
)

// HandleProxyArtifactMissing serves POST
// /api/internal/nodes/self/proxy/artifact-missing: a proxy's report that a
// download artifact is gone from its origin node.
func (s *Server) HandleProxyArtifactMissing(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Artifacts
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req ArtifactMissingRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	if req.DownloadToken == "" {
		http.Error(w, "download_token is required", http.StatusBadRequest)
		return
	}
	s.writeProxyAnswer(w, r, id, "artifact-missing", nil, authority.ReportArtifactMissing(r.Context(), id, req))
}

// HandleProxyDownloadBudget serves POST
// /api/internal/nodes/self/proxy/download-budget: a short lease of download
// bytes from the budgets every server shares.
func (s *Server) HandleProxyDownloadBudget(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Budget
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req DownloadBudgetRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	if len(req.Requests) == 0 || len(req.Requests) > MaxDownloadBudgetItems {
		http.Error(w, "between 1 and 256 requests are required", http.StatusBadRequest)
		return
	}
	for _, item := range req.Requests {
		if item.UserID < 0 || item.Bytes <= 0 {
			http.Error(w, "each request needs a user_id and a positive bytes", http.StatusBadRequest)
			return
		}
	}
	lease, err := authority.LeaseDownloadBudget(r.Context(), id, req)
	if err == nil && (lease == nil || len(lease.Grants) != len(req.Requests)) {
		err = errors.New("download-budget: the lease does not answer every request")
	}
	if err != nil {
		s.writeProxyAnswer(w, r, id, "download-budget", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "download-budget", lease, nil)
}

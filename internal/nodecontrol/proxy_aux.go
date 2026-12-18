package nodecontrol

import "net/http"

// Entries of the two routes in the worker protocol registry.
const (
	proxyArtifactMissingDescription = "The calling proxy reports that the transcode node a download token names no longer has the token's artifact, or has another one, so the core prepares it again. download_token is the client's token as presented: the core takes the artifact's row, origin node and origin artifact from it, and requires it to be bound to the calling proxy. Repeating a report changes nothing more. A refusal carries its reason as JSON: 403 invalid_token or wrong_proxy, 404 not_found. 400: no token. 429: the proxy exceeded its request budget on this server. 501: this server mounts the route without serving it. 503 is transient."
	proxyDownloadBudgetDescription  = "Reserve download bytes for the calling proxy from the server-wide and per-account budgets every server shares, as one of this server's own transfers does. The request names the account and the bytes; the answer gives the bytes reserved (at most 250 ms of the strictest cap) and retry_after_ms, the wait before they may be sent. Each answer spends budget, so a repeated request reserves again. 400: a malformed request. 429 with Retry-After: the proxy exceeded its download-budget request budget on this server; the proxy waits and asks again. 501: this server has no shared budget (no Redis), and it then keeps capped downloads off proxies. 503 is transient. On any failure other than a 429 the proxy paces that lease by its own caps."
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
// /api/internal/nodes/self/proxy/download-budget: a lease of download bytes
// from the budgets every server shares.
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
	if req.UserID < 0 || req.Bytes <= 0 {
		http.Error(w, "a user_id and a positive bytes are required", http.StatusBadRequest)
		return
	}
	lease, err := authority.LeaseDownloadBudget(r.Context(), id, req)
	if err != nil {
		s.writeProxyAnswer(w, r, id, "download-budget", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "download-budget", lease, nil)
}

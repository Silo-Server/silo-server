package nodecontrol

import "net/http"

// proxySyncDescription is the route's entry in the worker protocol registry.
const proxySyncDescription = "What of the authority the calling proxy serves under no longer stands. The proxy lists the playback sessions and transports of its open responses and recent tokens, the logins of its header-authenticated responses, and the grants it has cached with their digests, at most 2,000 of each; the core answers with the ids that are denied, the logins that are revoked or gone, and the grants whose digest is no longer the session's. The request reads only and changes nothing, so any API server answers it. 413: a list over its bound. 429: the proxy exceeded its request budget on this server. 501: this server mounts the route without serving it. 503 is transient: the proxy keeps what it has and asks again."

// HandleProxySync serves POST /api/internal/nodes/self/proxy/sync: the
// revocations a proxy reconciles its open responses and cached grants with.
func (s *Server) HandleProxySync(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Sync
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req ProxySyncRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	if len(req.Sessions) > MaxProxySyncEntries || len(req.Transports) > MaxProxySyncEntries ||
		len(req.Logins) > MaxProxySyncEntries || len(req.Grants) > MaxProxySyncEntries {
		http.Error(w, "too many entries", http.StatusRequestEntityTooLarge)
		return
	}
	answer, err := authority.SyncProxy(r.Context(), id, req)
	if err == nil && answer == nil {
		answer = &ProxySyncResponse{}
	}
	if err != nil {
		s.writeProxyAnswer(w, r, id, "sync", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "sync", answer, nil)
}

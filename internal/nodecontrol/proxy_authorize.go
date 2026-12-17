package nodecontrol

import (
	"errors"
	"net/http"
)

// proxyAuthorizeDescription is the route's entry in the worker protocol
// registry.
const proxyAuthorizeDescription = "Whether the viewer who presented access_token in an Authorization header may play playback_session_id on the calling proxy, and from which recipe. The answer is 200 for a viewer who is allowed and for one who is refused: allow false carries the status, error code and message the proxy answers that viewer with, and never an HTTP 401, which is only ever about the proxy's own key. cache_ms is how long the proxy may reuse an allowed decision; 0 is not at all. 400: no session id or token. 429: the proxy exceeded its viewer-path budget on this server. 501: this server mounts the route without serving it. 503 is transient: the core cannot decide right now, and the proxy answers its viewer 503."

// HandleProxyAuthorize serves POST /api/internal/nodes/self/proxy/authorize:
// the decision on one header-authenticated media request a proxy received.
func (s *Server) HandleProxyAuthorize(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Grants
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req ProxyAuthorizeRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	if req.PlaybackSessionID == "" || req.AccessToken == "" {
		http.Error(w, "playback_session_id and access_token are required", http.StatusBadRequest)
		return
	}
	decision, err := authority.AuthorizeProxyGrant(r.Context(), id, req)
	if err == nil {
		decision, err = checkedProxyDecision(decision)
	}
	if err != nil {
		s.writeProxyAnswer(w, r, id, "authorize", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "authorize", decision, nil)
}

// checkedProxyDecision holds an authority's decision to the shape the proxy
// relies on: a refusal carries nothing but the refusal, and an allowed
// decision carries a grant. Anything else is not a decision.
func checkedProxyDecision(decision *ProxyAuthorizeResponse) (*ProxyAuthorizeResponse, error) {
	switch {
	case decision == nil:
		return nil, errors.New("authorize: no decision")
	case !decision.Allow:
		if decision.Refusal == nil || decision.Refusal.Status < http.StatusBadRequest {
			return nil, errors.New("authorize: a refusal without a status")
		}
		return &ProxyAuthorizeResponse{Refusal: decision.Refusal}, nil
	case decision.Grant == nil || decision.Refusal != nil:
		return nil, errors.New("authorize: an allowed decision without a grant, or with a refusal")
	}
	return decision, nil
}

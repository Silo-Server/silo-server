package nodecontrol

import (
	"errors"
	"net/http"
)

// proxyRelayPermitDescription is the route's entry in the worker protocol
// registry.
const proxyRelayPermitDescription = "A credential for the calling proxy to relay one transcode transport, or one prepared download artifact, from the transcode node that holds it. The request names exactly one of transport_id and artifact_id and carries the client's stream or download token, or the relay_proof of an authorized grant: the core never trusts a bare id. The answer names the node the core's own records give (token_node is only a hint), a permit for that node, and the key that signs requests under it, encrypted to the proxy's own node key. failed_nodes (at most 8) are nodes the proxy could not reach; a transport still on one of them is moved first. A refusal carries its reason as JSON: 404 not_found, 410 denied, 403 invalid_token or wrong_proxy, 409 node_unavailable. 400: a malformed request. 429: the proxy exceeded its viewer-path budget on this server. 501: this server mounts the route without serving it. 503 is transient."

// HandleProxyRelayPermit serves POST
// /api/internal/nodes/self/proxy/relay-permits: a credential for one relay
// to a transcode node.
func (s *Server) HandleProxyRelayPermit(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Relays
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req RelayPermitRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	switch {
	case (req.TransportID == "") == (req.ArtifactID == ""):
		http.Error(w, "exactly one of transport_id and artifact_id is required", http.StatusBadRequest)
		return
	case req.StreamToken == "" && req.RelayProof == "":
		http.Error(w, "stream_token or relay_proof is required", http.StatusBadRequest)
		return
	case len(req.FailedNodes) > MaxRelayFailedNodes:
		http.Error(w, "too many failed_nodes", http.StatusBadRequest)
		return
	}
	permit, err := authority.RelayPermit(r.Context(), id, req)
	if err == nil && permit == nil {
		err = errors.New("relay-permits: no permit")
	}
	if err != nil {
		s.writeProxyAnswer(w, r, id, "relay-permits", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "relay-permits", permit, nil)
}

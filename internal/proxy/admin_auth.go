package proxy

import (
	"net/http"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// SetOwnNodeKey gives this proxy its own node key, the key it was started
// with. API servers sign their requests to its admin routes with that key,
// and the proxy accepts nothing else: there is no shared secret and no
// bearer. Health then says node_key_auth. A replaced key takes a restart.
// Call it during construction, before the server handles requests.
func (s *Server) SetOwnNodeKey(key string) {
	s.ownNodeKey = key
}

// SetKeyRejected wires the report of whether the core refuses this proxy's
// key on the calls the proxy signs to it, which health carries as
// key_rejected. The core stops routing to a proxy that says so. Call it
// during construction.
func (s *Server) SetKeyRejected(rejected func() bool) {
	s.keyRejected = rejected
}

// verifyAdmin checks that an API server signed r with this proxy's own key.
// A proxy that was given no key refuses every request.
func (s *Server) verifyAdmin(r *http.Request) error {
	return nodeauth.VerifySigned(r, s.ownNodeKey)
}

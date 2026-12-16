package proxy

import (
	"net/http"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// OwnNodeKeys answers this proxy's own node key, by its stream_nodes id.
// *nodepool.KeyRegistry implements it.
//
// Both methods answer "" for a row that is not a proxy's. A proxy finds its
// row by URL or name and can land on a transcode node's; that node's key is
// held by every API server and proxy, so it must never pass as this proxy's
// own.
type OwnNodeKeys interface {
	// LoadedProxyKey returns the key as last loaded, or "" when the proxy has
	// none. It is asked on every admin request, so it must not do I/O.
	LoadedProxyKey(nodeID int) string
	// ReloadProxyKey reloads the keys and returns the proxy's key then. It is
	// asked for a signed request that neither the loaded key nor the shared
	// secret made, which no caller has authenticated, so it must bound how
	// often it reloads, and apart from the reloads other lookups wait for.
	ReloadProxyKey(nodeID int) string
}

// SetOwnNodeKeys wires the source of this proxy's own node key, so its admin
// routes accept a request an API server signed with that key, and its health
// answer says so (node_key_auth) once the proxy knows which row is its own.
// Without it the proxy verifies with the shared secret only, as it did before
// proxies took keys. Call it during construction, before the server handles
// requests.
func (s *Server) SetOwnNodeKeys(keys OwnNodeKeys) {
	s.ownNodeKeys = keys
}

// SetKeyRejected wires the report of whether the core refuses this proxy's
// key on the calls the proxy signs to it, which health carries as
// key_rejected. The core stops routing to a proxy that holds a key and says
// so. Only a proxy that depends on those calls should wire it: one that still
// serves from the database would otherwise be taken out of service by an API
// server too old to know proxy keys. Call it during construction.
func (s *Server) SetKeyRejected(rejected func() bool) {
	s.keyRejected = rejected
}

// adminAuth verifies the requests API servers sign to a proxy's admin routes.
//
// An API server signs with the proxy's own node key once the proxy's row
// holds one, and with the shared secret until then. API servers do not all
// learn of a new key at the same moment, and one from before proxy keys never
// does, so a proxy that holds the shared secret accepts both for as long as
// it holds it. A proxy without the shared secret (sharedSecret returns "")
// accepts its own key only.
type adminAuth struct {
	// sharedSecret returns auth.jwt_secret, or "" on a proxy that has none.
	sharedSecret func() string
	// nodeRowID is this proxy's stream_nodes id, false while it is unknown.
	nodeRowID func() (int, bool)
	// ownKeys is nil on a proxy that was not given its key source.
	ownKeys OwnNodeKeys
}

// verifiesOwnKey reports whether this proxy can check a request against its
// own key now: it was given its key source and it knows which row is its own.
// It is what health reports as node_key_auth, and it is exactly the condition
// ownKeyFor looks a key up under. The two must agree: the core issues a key
// only to a proxy that says it verifies with one, and from then on signs with
// nothing else, so a proxy that said so without knowing its row would refuse
// every signed call while its unsigned health check stayed green.
func (a adminAuth) verifiesOwnKey() bool {
	if a.ownKeys == nil || a.nodeRowID == nil {
		return false
	}
	_, known := a.nodeRowID()
	return known
}

// VerifyAdmin checks r against the key that signed it. A request signed with
// the proxy's own key must be a signed one; the legacy bearer is accepted
// only for the shared secret, as nodeauth.Verify accepts it.
func (a adminAuth) VerifyAdmin(r *http.Request) error {
	shared := ""
	if a.sharedSecret != nil {
		shared = a.sharedSecret()
	}
	if own := a.ownKeyFor(r, shared); own != "" {
		return nodeauth.VerifySigned(r, own)
	}
	return nodeauth.Verify(r, shared)
}

// ownKeyFor returns this proxy's own key when it made r's signature, and ""
// when r is to be checked against the shared secret: it was signed with that,
// carries no signature, or matches nothing this proxy holds.
//
// A signed request that matches neither key may be signed with a key issued
// after this proxy last loaded its own, by the API server that issued it. So
// the keys are reloaded once, at most as often as the source allows, before
// the request is refused: otherwise that server's requests would fail until
// this proxy's next periodic reload.
func (a adminAuth) ownKeyFor(r *http.Request, shared string) string {
	if !a.verifiesOwnKey() {
		return ""
	}
	id, _ := a.nodeRowID()
	own := a.ownKeys.LoadedProxyKey(id)
	switch index, signed := nodeauth.MatchSignature(r, own, shared); {
	case index == 0:
		return own
	case index == 1, !signed:
		return ""
	}
	if fresh := a.ownKeys.ReloadProxyKey(id); fresh != own {
		if index, _ := nodeauth.MatchSignature(r, fresh); index == 0 {
			return fresh
		}
	}
	return ""
}

// adminAuth is this proxy's admin verifier, over its live configuration.
func (s *Server) adminAuth() adminAuth {
	return adminAuth{
		sharedSecret: func() string { return s.watcher.Config().Auth.JWTSecret },
		nodeRowID:    s.currentNodeRowID,
		ownKeys:      s.ownNodeKeys,
	}
}

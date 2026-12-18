package proxy

import "time"

// CoreStatus is the state of a proxy's dealings with the core, for an
// operator checking it in the signed /status. It carries no key, token or
// address.
type CoreStatus struct {
	// NodeID is the node id the proxy's key names.
	NodeID int `json:"node_id"`
	// KeyRejected is health's key_rejected: the core refuses the key.
	KeyRejected bool `json:"key_rejected"`
	// StreamTokenKeys counts the public keys of the last configuration
	// document: the keys the proxy verifies stream tokens with.
	StreamTokenKeys int `json:"stream_token_keys"`
	// GrantCacheMS and SyncMS are the grant cache time and the revocation
	// sync interval in effect.
	GrantCacheMS int `json:"grant_cache_ms"`
	SyncMS       int `json:"sync_ms"`
	// CachedGrants counts the /stream/v3 grants held now.
	CachedGrants int `json:"cached_grants"`
	// Report is the last report to the core.
	Report CoreCall `json:"report"`
}

// CoreCall is how the last call of one kind to the core fared.
type CoreCall struct {
	// At is when the last call ended; zero before the first.
	At time.Time `json:"at,omitzero"`
	// Outcome is "ok", or why the call failed: unauthorized, error.
	Outcome string `json:"outcome,omitempty"`
	// LastOK is when a call of this kind last succeeded.
	LastOK time.Time `json:"last_ok,omitzero"`
}

// SetCoreStatus wires the report of this proxy's dealings with the core,
// which /status carries as core. It never changes how the proxy serves or
// whether health says it is ok. Call it during construction.
func (s *Server) SetCoreStatus(status func() CoreStatus) {
	s.coreStatus = status
}

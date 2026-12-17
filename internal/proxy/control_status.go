package proxy

import "time"

// The control planes a proxy reports in health, the values of
// SILO_PROXY_CONTROL. See docs/architecture/proxy-nodes.md#modes.
const (
	// ControlDatabase is a proxy that serves from the database and Redis and
	// holds the shared secret. A proxy binary from before the modes reports
	// nothing, which means the same.
	ControlDatabase = "database"
	// ControlShadow is a database proxy that also runs the key-based control
	// plane beside the database, without acting on its answers.
	ControlShadow = "shadow"
	// ControlCore is a proxy that holds only its node key and serves from
	// what the core answers.
	ControlCore = "core"
)

// ControlStatus is what a proxy says about its control plane: Control in
// health, which takes no credential, and Shadow or Core in the signed
// /status.
type ControlStatus struct {
	// Control is one of the Control constants, or "" when nothing was wired,
	// and health then says nothing.
	Control string
	Shadow  *ShadowStatus
	Core    *CoreStatus
}

// CoreStatus is the state of a proxy that works from its node key alone, for
// an operator checking it. It carries no key, token or address.
type CoreStatus struct {
	// NodeID is the node id the proxy's key names.
	NodeID int `json:"node_id"`
	// KeyRejected is health's key_rejected: the core refuses the key.
	KeyRejected bool `json:"key_rejected"`
	// StreamTokenKeys counts the public keys of the last configuration
	// document, and Ed25519Tokens says whether the proxy advertises
	// stream_token_ed25519_v1: it has keys and knows its row.
	StreamTokenKeys int  `json:"stream_token_keys"`
	Ed25519Tokens   bool `json:"ed25519_tokens"`
	// GrantCacheMS and SyncMS are the grant cache time and the revocation
	// sync interval in effect.
	GrantCacheMS int `json:"grant_cache_ms"`
	SyncMS       int `json:"sync_ms"`
	// CachedGrants counts the /stream/v3 grants held now.
	CachedGrants int `json:"cached_grants"`
	// Report is the last report to the core.
	Report ShadowCall `json:"report"`
	// Relays is "permits" when relays to transcode nodes are authorized by
	// the core's relay permits, "unavailable" while this proxy refuses them.
	Relays string `json:"relays"`
}

// ShadowStatus is the state of a proxy's shadow control plane, for an
// operator verifying it before the proxy runs on its key alone. It carries
// outcomes and the names of mismatched fields, never their values.
type ShadowStatus struct {
	// NodeID is the node id the proxy's key names.
	NodeID int `json:"node_id"`
	// Config is the last read of the configuration document.
	Config ShadowCall `json:"config"`
	// ConfigMatch is true when the last read document gives every field
	// the proxy reads the value its database watcher gives it.
	ConfigMatch bool `json:"config_match"`
	// ConfigMismatches names the fields that have differed for longer than
	// a reload takes to reach both sides.
	ConfigMismatches []string   `json:"config_mismatches,omitempty"`
	Registration     ShadowCall `json:"registration"`
	Report           ShadowCall `json:"report"`
	// Reporting is whether reports are being sent: only while the key names
	// this proxy's row.
	Reporting bool `json:"reporting"`
	// ReportLoss is what the core answered a real report with the content
	// of the last shadow report would have lost; absent when nothing.
	ReportLoss *ShadowReportLoss `json:"report_loss,omitempty"`
	// Stopped is "panic" once a panic stopped the shadow; it stays off until
	// the proxy restarts.
	Stopped string `json:"stopped,omitempty"`
}

// ShadowReportLoss is what a real report would have lost, as the core
// answered a shadow report (nodecontrol.ShadowReportResult).
type ShadowReportLoss struct {
	// Truncated: the report left out sessions, transfers or deliveries to
	// stay within its bounds.
	Truncated bool `json:"truncated,omitzero"`
	// UnlistedDeliveries are delivery records of sessions the report did
	// not list, which a real report drops.
	UnlistedDeliveries int `json:"unlisted_deliveries,omitzero"`
	// OverBudgetDeliveries are delivery records that would have created a
	// key past the node's budget of new keys.
	OverBudgetDeliveries int `json:"over_budget_deliveries,omitzero"`
}

// ShadowCall is how the last call of one kind to the core fared.
type ShadowCall struct {
	// At is when the last call ended; zero before the first.
	At time.Time `json:"at,omitzero"`
	// Outcome is "ok", "partial" for a report a real one would have lost
	// records of (see ShadowStatus.ReportLoss), or why the call failed:
	// unreachable, unauthorized, forbidden, unsupported, conflict, refused,
	// throttled, core_error, error.
	Outcome string `json:"outcome,omitempty"`
	// LastOK is when a call of this kind last succeeded.
	LastOK time.Time `json:"last_ok,omitzero"`
}

// SetControlStatus wires the report of this proxy's control plane, which
// health carries as control and /status as shadow. It never changes how the
// proxy serves or whether health says it is ok. Call it during construction.
func (s *Server) SetControlStatus(status func() ControlStatus) {
	s.controlStatus = status
}

// currentControlStatus is the wired status, or the zero one.
func (s *Server) currentControlStatus() ControlStatus {
	if s.controlStatus == nil {
		return ControlStatus{}
	}
	return s.controlStatus()
}

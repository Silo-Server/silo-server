package proxy

import "time"

// ControlShadow is the control plane a proxy reports in health while it
// serves from the database and runs the key-based control plane beside it,
// without acting on its answers. See docs/architecture/proxy-nodes.md.
const ControlShadow = "shadow"

// ControlStatus is what a proxy says about its control plane: Control in
// health, which takes no credential, and Shadow in the signed /status.
type ControlStatus struct {
	// Control is ControlShadow, or "" for a proxy that only reads the
	// database, whose health then says nothing.
	Control string
	Shadow  *ShadowStatus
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
}

// ShadowCall is how the last call of one kind to the core fared.
type ShadowCall struct {
	// At is when the last call ended; zero before the first.
	At time.Time `json:"at,omitzero"`
	// Outcome is "ok" or why the call failed: unreachable, unauthorized,
	// forbidden, unsupported, conflict, refused, throttled, core_error.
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

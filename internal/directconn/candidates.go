package directconn

import (
	"github.com/darthShadow/shunpike/engine"
)

// Source names of an endpoint candidate, as the status read shows them.
const (
	candidateAnnounced   = "announced"
	candidateSTUN        = "stun"
	candidatePortMapping = "port_mapping"
	candidateSTUNLocal   = "stun_local_port"
	candidateLocal       = "local"
	candidateUnknown     = "unknown"
)

// EndpointCandidate is one address the engine registers with the source that
// found it.
type EndpointCandidate struct {
	// Endpoint is the address as host:port.
	Endpoint string
	// Source is announced, stun, port_mapping, stun_local_port, local or unknown.
	Source string
}

// candidateSource maps the engine's source to its status name. magicsock keeps
// only the first source of an address, so the label is that source.
func candidateSource(s engine.EndpointSource) string {
	switch s {
	case engine.SourceAdvertised:
		return candidateAnnounced
	case engine.SourceSTUN:
		return candidateSTUN
	case engine.SourcePortMapped:
		return candidatePortMapping
	case engine.SourceSTUNLocalPort:
		return candidateSTUNLocal
	case engine.SourceLocal:
		return candidateLocal
	default:
		return candidateUnknown
	}
}

// endpointCandidates returns a copy of the list this process's current engine
// stored, or nil when the status shows none: no engine record, a closed grant
// fence, or no list stored yet. The caller holds s.mu and not the lifecycle
// lock, the order overlayReachability uses.
func (s *Service) endpointCandidates() []EndpointCandidate {
	l := s.lifecycle
	l.mu.Lock()
	rec := l.outside
	l.mu.Unlock()
	if rec == nil || !rec.fence.open() {
		return nil
	}
	endpoints, ok := rec.readEndpoints()
	if !ok {
		return nil
	}
	out := make([]EndpointCandidate, len(endpoints))
	for i, e := range endpoints {
		out[i] = EndpointCandidate{Endpoint: e.Addr.String(), Source: candidateSource(e.Source)}
	}
	return out
}

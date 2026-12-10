package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/directconn"
)

// DirectConnectionsService reports the API host and optionally refreshes it.
type DirectConnectionsService interface {
	Status(context.Context, bool) (directconn.Status, error)
	// Peers lists the devices with a direct path to the API host now, and reports
	// whether this process runs the engine with its coordination service attached.
	// The list and the report come from one engine; an empty list with true means
	// no device has a direct path to that engine now.
	Peers(context.Context) ([]directconn.Peer, bool)
}

// DirectConnectionsStatus is the administrator-only readiness report.
type DirectConnectionsStatus struct {
	Enabled bool                          `json:"enabled"`
	Hosts   []DirectConnectionsHostStatus `json:"hosts"`
}

// DirectConnectionsHostStatus contains only observations from the named host.
type DirectConnectionsHostStatus struct {
	Host      NetworkAccessHostRef        `json:"host"`
	CheckedAt Instant                     `json:"checked_at"`
	Features  []DirectConnectionsFeature  `json:"features"`
	Listeners []DirectConnectionsListener `json:"listeners,omitempty"`
	Knobs     []DirectConnectionsKnob     `json:"knobs"`
	// EndpointCandidates lists the addresses this server's engine registers, each
	// with the source that found it. It is present only while enabled is true, this
	// process holds the running engine with a valid lease, and the engine has
	// reported a list. After direct connections turn on, it appears once a check has
	// completed and the engine has reported. After they turn off, it disappears as
	// soon as this process has applied the setting (on its settings-change event,
	// else within the one-minute settings recheck) and stopped its engine, while
	// enabled turns false when the next check completes, up to 15 seconds later,
	// so a read in between shows enabled: true without it.
	EndpointCandidates *DirectConnectionsEndpointCandidates `json:"endpoint_candidates,omitempty"`
}

// DirectConnectionsEndpointCandidates is the engine's registered address list.
type DirectConnectionsEndpointCandidates struct {
	Items []DirectConnectionsEndpointCandidate `json:"items"`
}

// DirectConnectionsEndpointCandidate is one registered address and how it was found.
type DirectConnectionsEndpointCandidate struct {
	Endpoint string `json:"endpoint" doc:"The address as host:port; not validated as a URI"`
	Source   string `json:"source" enum:"announced,stun,port_mapping,stun_local_port,local,unknown" doc:"The first source that found the address: announced is an entry of the announced endpoints setting; a changed address can show twice for about five minutes. A client treats an unknown value as unknown"`
}

// DirectConnectionsFeature uses the shared service and log feature vocabulary.
// ObservedAt is when an enrolled device outside the server's networks last
// reached this server directly; only the reachability row carries it.
type DirectConnectionsFeature struct {
	directconn.Feature
	ObservedAt *Instant `json:"observed_at,omitempty"`
}

// DirectConnectionsListener reports a bound TCP listener.
type DirectConnectionsListener struct {
	Listener   string                      `json:"listener" enum:"api,jellyfin,abs,proxy"`
	Requested  string                      `json:"requested"`
	Granted    string                      `json:"granted"`
	State      string                      `json:"state"`
	Reason     string                      `json:"reason"`
	Errno      string                      `json:"errno,omitempty"`
	SendBuffer DirectConnectionsSendBuffer `json:"send_buffer"`
}

// DirectConnectionsSendBuffer reports a TCP socket's requested and usable granted bytes.
type DirectConnectionsSendBuffer directconn.SendBuffer

// DirectConnectionsKnob reports a process startup tuning value, including
// optional min and max bounds for numeric knobs.
type DirectConnectionsKnob directconn.Knob

type DirectConnectionsStatusInput struct {
	Refresh bool `query:"refresh" default:"false" doc:"Run a new check, or wait for the in-flight check. The settings read and the check have separate fifteen-second bounds, so a request can take about thirty seconds"`
}

type DirectConnectionsStatusOutput struct{ Body DirectConnectionsStatus }

// DirectConnectionsCapabilities describes the readiness operations supported
// by this build. State reports service wiring, not probe health or enablement.
type DirectConnectionsCapabilities struct {
	Capability
	Status  bool `json:"status"`
	Refresh bool `json:"refresh"`
}

type DirectConnectionsCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         DirectConnectionsCapabilities
}

func registerDirectConnections(reg *Registry) {
	registerDirectConnectionsCoordination(reg)
	registerDirectConnectionPeers(reg)
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/direct-connections/capabilities", "getAdminDirectConnectionsCapabilities", "direct-connections", "Discover direct-connection readiness operations and service configuration, independently of probe health and the direct_connections.enabled setting."), Class: ClassActingAdmin, ServiceBacked: true}, func(context.Context, *CapabilityInput) (*DirectConnectionsCapabilitiesOutput, error) {
		return &DirectConnectionsCapabilitiesOutput{Body: DirectConnectionsCapabilities{
			Capability: Capability{State: configuredCapabilityState(reg.deps.DirectConnections != nil)},
			Status:     true, Refresh: true,
		}}, nil
	})
	op := Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/direct-connections/status", "getAdminDirectConnectionsStatus", "direct-connections", "Read the API host's direct-connection readiness. Network probes run only when the direct_connections.enabled setting is on. Refresh joins an in-flight check or starts a new one. The settings read and the check have separate fifteen-second bounds, so a request can take about thirty seconds."), Class: ClassActingAdmin, ServiceBacked: true}
	Register(reg, op, func(ctx context.Context, in *DirectConnectionsStatusInput) (*DirectConnectionsStatusOutput, error) {
		if reg.deps.DirectConnections == nil {
			return nil, unavailable("direct connections")
		}
		status, err := reg.deps.DirectConnections.Status(ctx, in.Refresh)
		if err != nil {
			if ctx.Err() != nil {
				return nil, serviceProblem(err)
			}
			// The service fails only when it cannot read settings in time, or while
			// it shuts down: a temporary dependency failure.
			return nil, unavailable("direct connections")
		}
		features := make([]DirectConnectionsFeature, len(status.Features))
		for i, f := range status.Features {
			features[i] = DirectConnectionsFeature{Feature: f}
			if !f.ObservedAt.IsZero() {
				observed := NewInstant(f.ObservedAt)
				features[i].ObservedAt = &observed
			}
		}
		listeners := make([]DirectConnectionsListener, len(status.Listeners))
		for i, l := range status.Listeners {
			listeners[i] = DirectConnectionsListener{Listener: l.Listener, Requested: l.Requested, Granted: l.Granted, State: l.State, Reason: l.Reason, Errno: l.Errno, SendBuffer: DirectConnectionsSendBuffer(l.SendBuffer)}
		}
		knobs := make([]DirectConnectionsKnob, len(status.Knobs))
		for i, k := range status.Knobs {
			knobs[i] = DirectConnectionsKnob(k)
		}
		host := DirectConnectionsHostStatus{Host: NetworkAccessHostRef{ID: "api", Role: "api", Name: "API"}, CheckedAt: NewInstant(status.CheckedAt), Features: features, Listeners: listeners, Knobs: knobs}
		if status.EndpointCandidates != nil {
			items := make([]DirectConnectionsEndpointCandidate, len(status.EndpointCandidates))
			for i, c := range status.EndpointCandidates {
				items[i] = DirectConnectionsEndpointCandidate{Endpoint: c.Endpoint, Source: c.Source}
			}
			host.EndpointCandidates = &DirectConnectionsEndpointCandidates{Items: items}
		}
		return &DirectConnectionsStatusOutput{Body: DirectConnectionsStatus{Enabled: status.Enabled, Hosts: []DirectConnectionsHostStatus{host}}}, nil
	})
}

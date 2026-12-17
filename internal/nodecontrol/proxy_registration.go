package nodecontrol

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// nodeRegistrationFieldsIgnored counts the registrations in which a proxy
// declared over its key a value its row did not take: a public_url or group
// other than the row's (only an administrator sets either), or a max_jobs or
// max_bandwidth_kbps above the row's (a key may lower a cap, never raise
// it). A proxy that keeps sending one is counted every minute it
// re-registers.
var nodeRegistrationFieldsIgnored = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_registration_ignored_total",
	Help: "Registrations over a proxy's key that declared a field value its row did not take, by node id and field: a public_url or group other than the row's, or a cap above the row's. Only an administrator sets a proxy's public_url and group or raises its caps.",
}, []string{shadowNodeLabel, "field"})

// registrationIgnoredWarning is the report-warning kind of an ignored
// declared field, spaced like the report warnings.
const registrationIgnoredWarning = "registration_ignored"

// proxyDeclared is what a proxy declared over its key in the fields the core
// may not take from it, kept to compare with the row afterwards.
type proxyDeclared struct {
	publicURL, group          *string
	maxJobs, maxBandwidthKbps *int
}

// withoutProxyOrigin takes public_url and group out of a proxy's
// registration before it is validated or applied, and returns what the
// proxy declared (nil for a transcode node). A proxy's key cannot move where
// its clients are sent, nor which group's placements it joins: only an
// administrator sets either. The store applies the same rule under the row
// lock (nodepool's declaredWithNodeKey), where it also keeps a cap from
// being raised and leaves the row's locks as they were. A transcode node
// keeps its input and is refused a public_url by the store.
func (s *Server) withoutProxyOrigin(ctx context.Context, id int, input *nodepool.UpdateNodeInput) (*proxyDeclared, error) {
	if input.PublicURL == nil && input.Group == nil && input.MaxJobs == nil && input.MaxBandwidthKbps == nil {
		return nil, nil
	}
	node, err := s.identity(ctx, id)
	if err != nil {
		return nil, err
	}
	if node.Type != nodepool.NodeTypeProxy {
		return nil, nil
	}
	declared := &proxyDeclared{publicURL: input.PublicURL, group: input.Group, maxJobs: input.MaxJobs, maxBandwidthKbps: input.MaxBandwidthKbps}
	input.PublicURL, input.Group = nil, nil
	return declared, nil
}

// noteIgnoredFields counts and warns about each field a proxy declared that
// its row did not take: a public_url or group other than the row's, or a
// cap the row kept lower. A value equal to the row's, in any spelling the
// store folds, is silent. The warning names the node and the fields only,
// never a declared value, and comes at most once a minute per node.
func (s *Server) noteIgnoredFields(ctx context.Context, node *nodepool.Node, declared *proxyDeclared) {
	if declared == nil || node == nil {
		return
	}
	var ignored []string
	if declared.publicURL != nil && !sameOrigin(*declared.publicURL, deref(node.PublicURL)) {
		ignored = append(ignored, nodepool.FieldPublicURL)
	}
	if declared.group != nil && strings.TrimSpace(*declared.group) != strings.TrimSpace(deref(node.Group)) {
		ignored = append(ignored, nodepool.FieldGroup)
	}
	if declared.maxJobs != nil && capValue(declared.maxJobs) != capValue(node.MaxJobs) {
		ignored = append(ignored, nodepool.FieldMaxJobs)
	}
	if declared.maxBandwidthKbps != nil && capValue(declared.maxBandwidthKbps) != capValue(node.MaxBandwidthKbps) {
		ignored = append(ignored, nodepool.FieldMaxBandwidthKbps)
	}
	if len(ignored) == 0 {
		return
	}
	for _, field := range ignored {
		nodeRegistrationFieldsIgnored.WithLabelValues(strconv.Itoa(node.ID), field).Inc()
	}
	if s.warnings.Allow(reportWarning{nodeID: node.ID, kind: registrationIgnoredWarning}) {
		slog.WarnContext(ctx, "ignored fields a proxy declared over its key; only an administrator sets a proxy's public_url and group or raises its caps",
			"component", "nodecontrol", "node_id", node.ID, "fields", ignored)
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// capValue is a cap as the store keeps it: 0 for unset or unlimited.
func capValue(value *int) int {
	if value == nil || *value < 0 {
		return 0
	}
	return *value
}

// sameOrigin reports whether two public URLs name the same address.
func sameOrigin(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return a == b
	}
	return nodepool.CanonicalNodeURL(a) == nodepool.CanonicalNodeURL(b)
}

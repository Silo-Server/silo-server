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

// nodeRegistrationOriginsIgnored counts the registrations in which a proxy
// declared a public_url other than its row's. Only an administrator sets a
// proxy's public_url, so the value is dropped; a proxy that keeps sending one
// is counted every minute it re-registers.
var nodeRegistrationOriginsIgnored = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_registration_public_url_ignored_total",
	Help: "Registrations over a proxy's key that declared a public_url other than the row's, by node id. The value is ignored: only an administrator sets a proxy's public_url.",
}, []string{shadowNodeLabel})

// registrationOriginWarning is the report-warning kind of an ignored
// public_url, spaced like the report warnings.
const registrationOriginWarning = "registration_public_url"

// withoutProxyOrigin takes public_url out of a proxy's registration before it
// is validated or applied, and returns the value the proxy declared (nil when
// it declared none). A proxy's key cannot move where its clients are sent:
// only an administrator sets a proxy's public_url. The store applies the same
// rule under the row lock (nodepool's declaredWithNodeKey), which also keeps
// a public_url lock the proxy's database declaration holds. A transcode node,
// which has no public_url, keeps its input and is refused it by the store.
func (s *Server) withoutProxyOrigin(ctx context.Context, id int, input *nodepool.UpdateNodeInput) (*string, error) {
	if input.PublicURL == nil {
		return nil, nil
	}
	node, err := s.identity(ctx, id)
	if err != nil {
		return nil, err
	}
	if node.Type != nodepool.NodeTypeProxy {
		return nil, nil
	}
	declared := input.PublicURL
	input.PublicURL = nil
	return declared, nil
}

// noteIgnoredOrigin counts and warns about a proxy's declared public_url
// that differs from the one its row kept. A value equal to the row's, in any
// spelling CanonicalNodeURL folds, is silent. The warning names the node
// only, never the declared value, and comes at most once a minute per node.
func (s *Server) noteIgnoredOrigin(ctx context.Context, node *nodepool.Node, declared *string) {
	if declared == nil || node == nil {
		return
	}
	stored := ""
	if node.PublicURL != nil {
		stored = *node.PublicURL
	}
	if sameOrigin(*declared, stored) {
		return
	}
	nodeRegistrationOriginsIgnored.WithLabelValues(strconv.Itoa(node.ID)).Inc()
	if s.warnings.Allow(reportWarning{nodeID: node.ID, kind: registrationOriginWarning}) {
		slog.WarnContext(ctx, "ignored the public_url a proxy declared over its key; only an administrator sets a proxy's public_url",
			"component", "nodecontrol", "node_id", node.ID)
	}
}

// sameOrigin reports whether two public URLs name the same address.
func sameOrigin(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return a == b
	}
	return nodepool.CanonicalNodeURL(a) == nodepool.CanonicalNodeURL(b)
}

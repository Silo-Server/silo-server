package nodecontrol

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// shadowNodeLabel is nodeShadowReports' node id label.
const shadowNodeLabel = "node"

// Outcomes of a shadow report, the label of nodeShadowReports.
const (
	// shadowAccepted: checked, fenced and discarded.
	shadowAccepted = "accepted"
	// shadowInvalid: refused with 400 or 413, as a real report would be.
	shadowInvalid = "invalid"
	// shadowConflict: refused with 409 by the shadow fence.
	shadowConflict = "conflict"
)

// nodeShadowReports counts the shadow reports this API server answered. A
// shadow report writes nothing, so this counter is the only trace it leaves
// on the core: an operator comparing a proxy's database mode with what it
// would report reads the refusals here, and the proxy's own log for the
// differences it finds.
var nodeShadowReports = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_shadow_reports_total",
	Help: "Shadow reports from nodes, by node id and outcome: accepted (checked, fenced and discarded), invalid or conflict.",
}, []string{shadowNodeLabel, "outcome"})

// countShadow counts a shadow report of node id with outcome; a report that
// is not a shadow report is not counted.
func (s *Server) countShadow(shadow bool, id int, outcome string) {
	if shadow {
		nodeShadowReports.WithLabelValues(strconv.Itoa(id), outcome).Inc()
	}
}

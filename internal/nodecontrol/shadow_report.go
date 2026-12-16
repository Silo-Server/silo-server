package nodecontrol

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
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
	// shadowPartial: checked, fenced and discarded, but a real report with
	// the same content would have lost something: it was truncated, or
	// delivery records would have been dropped.
	shadowPartial = "partial"
)

// nodeShadowReports counts the shadow reports this API server answered. A
// shadow report writes nothing, so this counter is the only trace it leaves
// on the core: an operator comparing a proxy's database mode with what it
// would report reads the refusals here, and the proxy's own log for the
// differences it finds.
var nodeShadowReports = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_shadow_reports_total",
	Help: "Shadow reports from nodes, by node id and outcome: accepted (checked, fenced and discarded), partial (accepted, but a real report would have been truncated or lost delivery records), invalid or conflict.",
}, []string{shadowNodeLabel, "outcome"})

// nodeShadowDeliveriesDropped counts the delivery records of shadow reports a
// real report would have dropped, by the reasons of nodeDeliveriesDropped.
// Nothing is dropped or written: a shadow report writes nothing.
var nodeShadowDeliveriesDropped = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_shadow_report_deliveries_dropped_total",
	Help: "Delivery records in nodes' shadow reports a real report would have dropped, by node id and reason: unlisted_session or over_budget.",
}, []string{shadowNodeLabel, "reason"})

// countShadow counts a shadow report of node id with outcome; a report that
// is not a shadow report is not counted.
func (s *Server) countShadow(shadow bool, id int, outcome string) {
	if shadow {
		nodeShadowReports.WithLabelValues(strconv.Itoa(id), outcome).Inc()
	}
}

// discardShadowReport answers a shadow report that passed its fence: it checks
// the sessions and telemetry as ingest would, works out what a real report
// would have lost (its truncation, and the delivery records a proxy's real
// report would drop, see ingestDeliveries), counts the report and answers 200
// with a ShadowReportResult. It writes nothing; the delivery key budget it
// draws on is the shadow one, never the real one.
func (s *Server) discardShadowReport(w http.ResponseWriter, r *http.Request, id int, nodeType string, report Report, now, latest time.Time) {
	err := nodesessions.ValidateNodeSessions(report.Sessions)
	if err == nil && report.Telemetry != nil {
		err = streamtelemetry.ValidateNodeSnapshot(*report.Telemetry, now, latest)
	}
	if err != nil {
		s.countShadow(true, id, shadowInvalid)
		s.reportFailed(w, r, id, err, true)
		return
	}
	result := ShadowReportResult{Truncated: report.Truncated}
	if nodeType == nodepool.NodeTypeProxy {
		records, unlisted := nodesessions.ScopeDeliveries(report.Deliveries, report.Sessions)
		result.UnlistedDeliveries = unlisted
		preview, previewErr := nodesessions.PreviewDeliveriesBudgeted(r.Context(), s.opts.Redis, records, s.shadowDeliveryKeys.available(id))
		if previewErr != nil {
			s.reportFailed(w, r, id, previewErr, errors.Is(previewErr, nodesessions.ErrInvalidDelivery))
			return
		}
		if preview.Created > 0 {
			s.shadowDeliveryKeys.allowN(id, min(preview.Created, s.shadowDeliveryKeys.available(id)))
		}
		result.OverBudgetDeliveries = preview.Skipped
	}
	node := strconv.Itoa(id)
	if result.UnlistedDeliveries > 0 {
		nodeShadowDeliveriesDropped.WithLabelValues(node, deliveryUnlistedSession).Add(float64(result.UnlistedDeliveries))
	}
	if result.OverBudgetDeliveries > 0 {
		nodeShadowDeliveriesDropped.WithLabelValues(node, deliveryOverBudget).Add(float64(result.OverBudgetDeliveries))
	}
	outcome := shadowAccepted
	if result.Lost() {
		outcome = shadowPartial
	}
	body, _ := json.Marshal(result) // a bool and two ints
	s.countShadow(true, id, outcome)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

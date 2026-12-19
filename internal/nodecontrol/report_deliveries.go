package nodecontrol

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/nodesessions"
)

// nodeLabel is the node id label of the node control counters.
const nodeLabel = "node"

// Reasons a proxy's delivery record is dropped, the label of
// nodeDeliveriesDropped.
const (
	// deliveryUnlistedSession: the report does not list the record's session.
	deliveryUnlistedSession = "unlisted_session"
	// deliveryOverBudget: the record would have created a key past the node's
	// delivery key budget on this replica.
	deliveryOverBudget = "over_budget"
)

// nodeDeliveriesDropped counts the delivery records of proxies' reports this
// API server did not write.
var nodeDeliveriesDropped = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_node_report_deliveries_dropped_total",
	Help: "Delivery records in proxies' reports this API server did not write, by node id and reason: unlisted_session (the report does not list the session) or over_budget (past the node's budget of new delivery keys).",
}, []string{nodeLabel, "reason"})

// ingestDeliveries writes the delivery records of proxy id's report. Only
// records of sessions the same report lists are written, so a proxy can date
// only sessions it reports serving, at most two records each; and keys that do
// not exist yet are created only within the node's deliveryKeys budget, which
// bounds the keys a node can leave behind for DeliveryWindow. Dropped records
// are counted and logged at most once a minute per node and reason.
//
// The proxy reports a session for as long as its tracker counts it, a
// lingering direct play and a recently touched HLS session included, and
// lists a delivery only with its session (nodesessions.Tracker.ReportSnapshot).
// A session that ended with a delivery this server has not accepted yet stays
// in the reports until a report carrying it is accepted, so an honest proxy's
// reports hold no record this drops.
func (s *Server) ingestDeliveries(ctx context.Context, id int, report Report) error {
	records, unlisted := nodesessions.ScopeDeliveries(report.Deliveries, report.Sessions)
	s.dropDeliveries(ctx, id, deliveryUnlistedSession, unlisted)
	if len(records) == 0 {
		return nil
	}
	written, err := nodesessions.IngestDeliveriesBudgeted(ctx, s.opts.Redis, records, s.deliveryKeys.available(id))
	if err != nil {
		return err
	}
	if written.Created > 0 {
		// Taken after the write, as only the script knows which keys were
		// new; a concurrent report of the same node can overspend by one
		// report's worth, which the fence makes rare.
		s.deliveryKeys.allowN(id, min(written.Created, s.deliveryKeys.available(id)))
	}
	s.dropDeliveries(ctx, id, deliveryOverBudget, written.Skipped)
	return nil
}

// dropDeliveries counts n delivery records of node id dropped for reason.
func (s *Server) dropDeliveries(ctx context.Context, id int, reason string, n int) {
	if n <= 0 {
		return
	}
	nodeDeliveriesDropped.WithLabelValues(strconv.Itoa(id), reason).Add(float64(n))
	if s.shouldWarn(id, "deliveries_"+reason) {
		slog.WarnContext(ctx, "dropped delivery records from a proxy's report",
			"component", "nodecontrol", "node_id", id, "reason", reason, "records", n)
	}
}

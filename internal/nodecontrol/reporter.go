package nodecontrol

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/logthrottle"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

// reportFailureLogInterval spaces the warning about failing reports: the
// node reports every second, and a core that is down would otherwise fill the
// node's log with one line per report.
const reportFailureLogInterval = time.Minute

// conflictWarnAfter is how many reports in a row the core may refuse as not
// newer (409) before the reporter warns. One refusal is a retried or
// reordered report; this many in a row mean none of this node's reports pass
// the fence. Either the clock was set back across a restart (the boot id is
// below the last one the core accepted, which it remembers for
// reportFenceTTL), or a second process runs with this node's key.
const conflictWarnAfter = 10

// nodeReportsTruncated counts, on the node, the reports it built that could
// not carry everything.
var nodeReportsTruncated = promauto.NewCounter(prometheus.CounterOpts{
	Name: "silo_node_reports_truncated_total",
	Help: "Reports to the core this node built that left out sessions, transfers or delivery records to fit the bounds of one report.",
})

// ReportPoster sends one encoded report to the core. *Client implements it.
type ReportPoster interface {
	PostReport(ctx context.Context, report []byte) error
}

// Reporter sends a node's sessions, stream telemetry and, for a proxy,
// delivery records to the core every ReportInterval, in place of the node
// writing them to Redis.
type Reporter struct {
	client ReportPoster
	bootID string
	seq    atomic.Uint64
	// sessions lists the node's active sessions, newest first.
	sessions func() []nodesessions.SessionInfo
	// telemetry sweeps the node's stream telemetry; nil sends none.
	telemetry func() streamtelemetry.Snapshot
	// deliveries lists the delivery records to send; nil sends none. See
	// SetDeliveries.
	deliveries func() []nodesessions.DeliveryRecord
	// sessionReports gives the sessions and delivery records together, in
	// place of sessions and deliveries; see SetSessionReports. carried is the
	// part of it the report built last holds, to acknowledge once the core
	// accepts that report.
	sessionReports func() *nodesessions.SessionReport
	carried        *nodesessions.SessionReport
	// shadow marks every report a shadow report; see SetShadow.
	shadow bool
	// onResult is told how each report Run sent fared; see SetOnResult.
	onResult func(err error)
	// maxBody bounds an encoded report; MaxBodyBytes outside tests.
	maxBody int

	// warnings spaces the failure and conflict warnings, keyed by kind. Run
	// alone touches it and the counters below.
	warnings  *logthrottle.Throttle[string]
	failures  int
	conflicts int
}

// NewReporter returns the reporter of the node client signs for. The boot id
// is now, in Unix nanoseconds: a restarted node's reports pass the core's
// fence, and replays of its previous process's never do.
func NewReporter(client ReportPoster, sessions func() []nodesessions.SessionInfo, telemetry func() streamtelemetry.Snapshot) *Reporter {
	return &Reporter{
		client:    client,
		bootID:    strconv.FormatInt(time.Now().UnixNano(), 10),
		sessions:  sessions,
		telemetry: telemetry,
		maxBody:   MaxBodyBytes,
		warnings:  logthrottle.New[string](reportFailureLogInterval),
	}
}

// SetDeliveries has every report carry the delivery records fn lists, for a
// proxy that reports them instead of writing them to Redis. fn is called once
// per report, from Run's goroutine. A record whose session the report does not
// list is left out, as the core would drop it. The reporter cannot tell fn
// which reports the core accepted; a proxy's tracker is wired with
// SetSessionReports instead. Call before Run.
func (r *Reporter) SetDeliveries(fn func() []nodesessions.DeliveryRecord) {
	r.deliveries = fn
}

// SetSessionReports has every report take its sessions and delivery records
// from fn, read together, in place of the sessions func and SetDeliveries: a
// proxy passes its tracker's ReportSnapshot. fn is called once per report,
// from Run's goroutine. A report that cannot carry every session carries the
// first ones fn lists with their delivery records, and what the core accepted
// is acknowledged, so the tracker lists the rest, and whatever a failed
// report carried, again. Call before Run.
func (r *Reporter) SetSessionReports(fn func() *nodesessions.SessionReport) {
	r.sessionReports = fn
}

// SetShadow marks every report a shadow report: the core checks and fences it
// like a real one, on a fence of its own, and writes nothing. A proxy that
// still writes its own records to Redis uses it to show what it would report.
// Call before Run.
func (r *Reporter) SetShadow(shadow bool) {
	r.shadow = shadow
}

// SetOnResult has fn told how each report Run sends fared: nil when the core
// accepted it, otherwise the error, a StatusError for an answer other than
// 204. A report cut off because ctx ended is not passed on. fn runs on Run's
// goroutine and must not block. Call before Run.
func (r *Reporter) SetOnResult(fn func(err error)) {
	r.onResult = fn
}

// Run reports every ReportInterval until ctx ends. A report the core refuses
// as not newer (409) is passed over, since the next one carries a higher
// sequence; conflictWarnAfter refusals in a row, and any other failure, are
// logged at most once a minute.
func (r *Reporter) Run(ctx context.Context) {
	ticker := time.NewTicker(ReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		r.reportOnce(ctx)
	}
}

func (r *Reporter) reportOnce(ctx context.Context) {
	body, err := r.next()
	if err == nil {
		callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		err = r.client.PostReport(callCtx, body)
		cancel()
		r.acknowledge(err)
	}
	if ctx.Err() == nil && r.onResult != nil {
		r.onResult(err)
	}
	if err == nil || ctx.Err() != nil {
		r.failures, r.conflicts = 0, 0
		return
	}
	if Status(err) == http.StatusConflict {
		r.failures = 0
		r.conflicts++
		if r.conflicts < conflictWarnAfter || !r.warnings.Allow("conflict") {
			return
		}
		slog.WarnContext(ctx, "the core keeps refusing this node's reports as not newer than one it accepted; "+
			"either this node's clock was set back across a restart, which clears within minutes, or another process runs with this node's key",
			"component", "nodecontrol", "consecutive_conflicts", r.conflicts)
		return
	}
	r.conflicts = 0
	r.failures++
	if !r.warnings.Allow("failure") {
		return
	}
	if r.shadow {
		// Nothing reads a shadow report, so nothing is missed: the node
		// serves and records its sessions as before.
		slog.WarnContext(ctx, "shadow report to the core failed; this node keeps serving and recording its sessions as before",
			"component", "nodecontrol", "consecutive_failures", r.failures, "error", err)
		return
	}
	slog.WarnContext(ctx, "report to the core failed; the admin views miss this node's sessions until a report succeeds",
		"component", "nodecontrol", "consecutive_failures", r.failures, "error", err)
}

// acknowledge tells the node's tracker that the core accepted the report built
// last, when it did.
func (r *Reporter) acknowledge(err error) {
	if err == nil && r.carried != nil {
		r.carried.Acknowledge()
	}
	r.carried = nil
}

// next builds the next report. It carries the first MaxReportSessions
// sessions its source lists (the newest, or for a proxy's tracker the most
// recently served), the delivery records of those sessions only, and the
// MaxReportTransfers most recently active transfers. It is marked truncated
// when there were more, and halves the bounds only while the encoding still
// exceeds MaxBodyBytes. A truncated report is counted and logged at most once
// a minute.
func (r *Reporter) next() ([]byte, error) {
	var (
		sessions   []nodesessions.SessionInfo
		deliveries []nodesessions.DeliveryRecord
		tracked    *nodesessions.SessionReport
	)
	switch {
	case r.sessionReports != nil:
		tracked = r.sessionReports()
		sessions = tracked.Sessions
	case r.sessions != nil:
		sessions = r.sessions()
	}
	var snapshot streamtelemetry.Snapshot
	if r.telemetry != nil {
		snapshot = r.telemetry()
	}
	if tracked == nil && r.deliveries != nil {
		// Newest first, so a bound keeps the records that matter most.
		deliveries = slices.SortedStableFunc(slices.Values(r.deliveries()), func(a, b nodesessions.DeliveryRecord) int {
			return cmp.Compare(a.AgeMillis, b.AgeMillis)
		})
	}
	report := Report{BootID: r.bootID, Seq: r.seq.Add(1), Shadow: r.shadow}
	maxSessions, maxTransfers, maxDeliveries := MaxReportSessions, MaxReportTransfers, MaxReportDeliveries
	for {
		report.Sessions = sessions[:min(len(sessions), maxSessions)]
		if tracked != nil {
			// At most two records a session, so within maxDeliveries.
			r.carried = tracked.Limit(maxSessions)
			report.Deliveries = r.carried.Deliveries
		} else {
			// The core drops a record whose session the report does not
			// list, and counts it against the node.
			report.Deliveries, _ = nodesessions.ScopeDeliveries(deliveries, report.Sessions)
		}
		report.Truncated = len(sessions) > maxSessions || len(report.Deliveries) > maxDeliveries
		report.Deliveries = report.Deliveries[:min(len(report.Deliveries), maxDeliveries)]
		report.Telemetry = nil
		if r.telemetry != nil {
			wire, omitted, err := streamtelemetry.EncodeNodeSnapshot(snapshot, maxSessions, maxTransfers)
			if err != nil {
				return nil, err
			}
			report.Telemetry = &wire
			report.Truncated = report.Truncated || omitted
		}
		body, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		if len(body) <= r.maxBody || (maxSessions == 0 && maxTransfers == 0 && maxDeliveries == 0) {
			if report.Truncated {
				r.noteTruncated(len(sessions), len(report.Sessions))
			}
			return body, nil
		}
		maxSessions, maxTransfers, maxDeliveries = maxSessions/2, maxTransfers/2, maxDeliveries/2
	}
}

// noteTruncated counts a report that left something out and warns about it at
// most once a minute: the core warns too, but only whoever reads the node's
// own log and metrics can tell which node is past what a report carries.
func (r *Reporter) noteTruncated(sessions, sent int) {
	nodeReportsTruncated.Inc()
	if r.warnings.Allow("truncated") {
		slog.Warn("this node has more sessions, transfers or delivery records than one report to the core carries; "+
			"the admin views miss what the report leaves out",
			"component", "nodecontrol", "sessions", sessions, "sessions_reported", sent,
			"max_sessions", MaxReportSessions, "max_report_bytes", r.maxBody)
	}
}

// Flush sends one report now. Call it once Run has returned, at shutdown,
// after the node's sessions are gone, so the core drops their records instead
// of letting them expire.
func (r *Reporter) Flush(ctx context.Context) error {
	body, err := r.next()
	if err != nil {
		return err
	}
	err = r.client.PostReport(ctx, body)
	r.acknowledge(err)
	return err
}

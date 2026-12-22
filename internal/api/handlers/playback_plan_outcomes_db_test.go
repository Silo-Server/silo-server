package handlers

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

// planOutcomeRow is a plan row without its session id and creation time:
// the part that must not depend on the order events arrive in. Null columns
// read as "-".
type planOutcomeRow struct {
	PlanID                string
	UserID                int
	PlayMethod            string
	AdaptationReasons     string
	RouteConflict         bool
	DeviceModel           string
	FirstFrame            bool
	Failed                bool
	FailureClassification string
	Summaries             int
	UnverifiedSummaries   int
	PlayedMs              int64
	StallCount            int64
	StallTotalMs          int64
}

// blankPlanRow is a row no evidence has reached: every nullable column null.
func blankPlanRow(plan string, user int) planOutcomeRow {
	return planOutcomeRow{PlanID: plan, UserID: user, PlayMethod: "-", AdaptationReasons: "-", DeviceModel: "-", FailureClassification: "-"}
}

type planOutcomeFold struct {
	pool        *pgxpool.Pool
	store       playback.PlanStoreV3
	connections *connectionstore.Store
	user        int
}

func newPlanOutcomeFold(t *testing.T) *planOutcomeFold {
	t.Helper()
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, "plan-outcome-"+uuid.NewString()).Scan(&user); err != nil {
		t.Fatal(err)
	}
	// The route events, plan rows and connection rows go with the account.
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user) })
	return &planOutcomeFold{pool: pool, store: planstore.NewPostgres(pool), connections: &connectionstore.Store{Pool: pool}, user: user}
}

// apply stores events as the route event queue does.
func (f *planOutcomeFold) apply(events ...playback.RouteEventRecordV3) {
	for _, event := range events {
		recordRouteEventV3(f.store, event, f.connections)
	}
}

// client is an event a client reported for a session: no route snapshot, and
// the session the server read from the attempt identity.
func (f *planOutcomeFold) client(attempt, session, plan, event, clientName string, diagnostics map[string]string) playback.RouteEventRecordV3 {
	return playback.RouteEventRecordV3{
		RouteEventV3:     playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: attempt, SessionID: session, PlanID: plan, Event: event, Diagnostics: diagnostics},
		EventID:          uuid.NewString(),
		UserID:           f.user,
		ProfileID:        "profile-1",
		ClientName:       clientName,
		OutcomeSessionID: session,
	}
}

// server is an event the server emitted after it committed a route.
func (f *planOutcomeFold) server(attempt, session, plan, event, method string, reasons ...string) playback.RouteEventRecordV3 {
	return playback.RouteEventRecordV3{
		RouteEventV3:  playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: attempt, SessionID: session, PlanID: plan, Event: event},
		UserID:        f.user,
		ProfileID:     "profile-1",
		ClientName:    "Silo Android",
		RouteSnapshot: &playback.PlanRouteSnapshotV3{PlayMethod: method, AdaptationReasons: reasons},
	}
}

func (f *planOutcomeFold) rows(t *testing.T, session string) []planOutcomeRow {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `
		SELECT plan_id, user_id, COALESCE(play_method, '-'), COALESCE(array_to_string(adaptation_reasons, ','), '-'),
		       route_conflict, COALESCE(device_model, '-'), first_frame, failed, COALESCE(failure_classification, '-'),
		       summaries, unverified_summaries, played_ms, stall_count, stall_total_ms
		FROM playback_plan_outcomes WHERE session_id = $1 ORDER BY plan_id`, session)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []planOutcomeRow
	for rows.Next() {
		var r planOutcomeRow
		if err := rows.Scan(&r.PlanID, &r.UserID, &r.PlayMethod, &r.AdaptationReasons, &r.RouteConflict, &r.DeviceModel, &r.FirstFrame, &r.Failed,
			&r.FailureClassification, &r.Summaries, &r.UnverifiedSummaries, &r.PlayedMs, &r.StallCount, &r.StallTotalMs); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *planOutcomeFold) expectRows(t *testing.T, session string, want ...planOutcomeRow) {
	t.Helper()
	if got := f.rows(t, session); !reflect.DeepEqual(got, want) {
		t.Fatalf("plan rows = %+v, want %+v", got, want)
	}
}

// evidenceLostCount reads silo_playback_evidence_lost_total{reason}; a series
// that does not exist reads 0.
func evidenceLostCount(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "silo_playback_evidence_lost_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// TestPlanOutcomeFoldDB covers the fold of stored route events into plan
// rows (Check 1 of the Problems view): any arrival order and any retry give
// the same rows, a web summary counts only with its marker, only server
// snapshots set a route, a client that reports by attempt id lands on its
// session's row, and a failed fold harms nothing else the event feeds.
func TestPlanOutcomeFoldDB(t *testing.T) {
	t.Run("any order and a retry give the same rows", foldOrderAndRetry)
	t.Run("web summary counts only with its stall basis", foldWebSummaryNeedsStallBasis)
	t.Run("only a server snapshot sets a route", foldOnlyServerSnapshotsSetARoute)
	t.Run("attempt id only lands on the session row", foldByAttemptIDOnly)
	t.Run("failed fold keeps raw row and sample and counts", foldFailureHarmsNothingElse)
}

func foldOrderAndRetry(t *testing.T) {
	f := newPlanOutcomeFold(t)
	// build makes one session's events. The route is given out of
	// vocabulary order, the model differs by event, a failure is reported
	// twice with different classes, and one summary is delivered twice.
	build := func() (string, []playback.RouteEventRecordV3) {
		attempt, session := "attempt-"+uuid.NewString(), uuid.NewString()
		snapshot := f.server(attempt, session, "plan-1", playback.RouteEventPlanSelectedV3, "transcode", playback.AdaptationBandwidthLimit, playback.AdaptationVideoCodecUnsupported)
		snapshot.ClientModel = "Shield"
		firstFrame := f.client(attempt, session, "plan-1", playback.RouteEventFirstFrameV3, "Silo Android", nil)
		failedA := f.client(attempt, session, "plan-1", playback.RouteEventPlanFailedV3, "Silo Android", nil)
		failedA.FailureClassification = "network_error"
		failedB := f.client(attempt, session, "plan-1", playback.RouteEventPlanFailedV3, "Silo Android", nil)
		failedB.FailureClassification = "decode_error"
		unnamedPlan := f.client(attempt, session, "", playback.RouteEventPlanFailedV3, "Silo Android", nil)
		unnamedPlan.FailureClassification = "timeout"
		summaryA := f.client(attempt, session, "plan-1", playback.RouteEventPlanSummaryV3, "Silo Android", map[string]string{"played_ms": "100000", "stall_count": "2", "stall_total_ms": "6000"})
		summaryA.ClientModel = "Pixel 9"
		summaryB := f.client(attempt, session, "plan-1", playback.RouteEventPlanSummaryV3, "Silo Android", map[string]string{"played_ms": "20000.6", "stall_count": "0", "stall_total_ms": "0"})
		return session, []playback.RouteEventRecordV3{snapshot, firstFrame, failedA, failedB, unnamedPlan, summaryA, summaryB, summaryA}
	}
	unnamed := blankPlanRow("", f.user)
	unnamed.Failed, unnamed.FailureClassification = true, "timeout"
	named := blankPlanRow("plan-1", f.user)
	named.PlayMethod, named.AdaptationReasons, named.DeviceModel = "transcode", "video_codec_unsupported,bandwidth_limit", "Pixel 9"
	named.FirstFrame, named.Failed, named.FailureClassification = true, true, "decode_error"
	named.Summaries, named.PlayedMs, named.StallCount, named.StallTotalMs = 2, 120001, 2, 6000

	forward, events := build()
	f.apply(events...)
	f.expectRows(t, forward, unnamed, named)
	reverse, events := build()
	slices.Reverse(events)
	f.apply(events...)
	f.expectRows(t, reverse, unnamed, named)
}

func foldWebSummaryNeedsStallBasis(t *testing.T) {
	f := newPlanOutcomeFold(t)
	attempt, session := "attempt-"+uuid.NewString(), uuid.NewString()
	// The unmarked numbers are issue 5930's: a start the browser refused
	// left paused for two hours, counted as one stall.
	f.apply(f.client(attempt, session, "web-plan", playback.RouteEventPlanSummaryV3, "Silo Web",
		map[string]string{"played_ms": "0", "stall_count": "1", "stall_total_ms": "7202925"}))
	web := blankPlanRow("web-plan", f.user)
	web.UnverifiedSummaries = 1
	f.expectRows(t, session, web)

	f.apply(f.client(attempt, session, "web-plan", playback.RouteEventPlanSummaryV3, "Silo Web",
		map[string]string{"played_ms": "410000", "stall_count": "3", "stall_total_ms": "52000", playback.StallBasisKey: playback.StallBasisPlaying}))
	// A summary with a number outside its bound is still a report, and
	// adds no numbers.
	f.apply(f.client(attempt, session, "bad-number", playback.RouteEventPlanSummaryV3, "Silo Android",
		map[string]string{"played_ms": "90000", "stall_count": "1", "stall_total_ms": "604800001"}))
	web.Summaries, web.PlayedMs, web.StallCount, web.StallTotalMs = 1, 410000, 3, 52000
	bad := blankPlanRow("bad-number", f.user)
	bad.Summaries = 1
	f.expectRows(t, session, bad, web)
}

func foldOnlyServerSnapshotsSetARoute(t *testing.T) {
	f := newPlanOutcomeFold(t)
	attempt, session := "attempt-"+uuid.NewString(), uuid.NewString()
	// Web reports its own plan_selected, with no snapshot: no row, so no
	// route and no conflict.
	f.apply(f.client(attempt, session, "route-plan", playback.RouteEventPlanSelectedV3, "Silo Web", nil))
	f.expectRows(t, session)
	// A seek re-anchor replays the same route; seeing it twice changes nothing.
	direct := blankPlanRow("route-plan", f.user)
	direct.PlayMethod, direct.AdaptationReasons = "direct", ""
	f.apply(f.server(attempt, session, "route-plan", playback.RouteEventRuntimeCorrectionSucceededV3, "direct"))
	f.expectRows(t, session, direct)
	f.apply(f.server(attempt, session, "route-plan", playback.RouteEventRuntimeCorrectionSucceededV3, "direct"))
	f.expectRows(t, session, direct)
	// A different route for the same plan is a conflict the view reads as unknown.
	f.apply(f.server(attempt, session, "route-plan", playback.RouteEventPlanSelectedV3, "transcode", playback.AdaptationBuffering))
	if got := f.rows(t, session); len(got) != 1 || !got[0].RouteConflict {
		t.Fatalf("plan rows after a different route = %+v, want one row with route_conflict", got)
	}
}

func foldByAttemptIDOnly(t *testing.T) {
	f := newPlanOutcomeFold(t)
	attempt, session := "attempt-"+uuid.NewString(), uuid.NewString()
	event := f.client(attempt, "", "attempt-plan", playback.RouteEventFirstFrameV3, "Silo Roku", nil)
	event.OutcomeSessionID = session
	f.apply(event)
	row := blankPlanRow("attempt-plan", f.user)
	row.FirstFrame = true
	f.expectRows(t, session, row)
	// The raw row keeps what the client sent.
	var stored *string
	if err := f.pool.QueryRow(t.Context(), `SELECT session_id::text FROM playback_route_events WHERE playback_attempt_id = $1 AND event_id = $2`, attempt, event.EventID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != nil {
		t.Fatalf("raw route event session_id = %q, want NULL", *stored)
	}
}

func foldFailureHarmsNothingElse(t *testing.T) {
	f := newPlanOutcomeFold(t)
	attempt, session := "attempt-"+uuid.NewString(), uuid.NewString()
	name := "fold_fail_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := t.Context()
	for _, statement := range []string{
		fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.session_id = '%[2]s' THEN RAISE EXCEPTION 'forced fold failure'; END IF; RETURN NEW; END $$`, name, session),
		fmt.Sprintf(`CREATE TRIGGER %[1]s BEFORE INSERT OR UPDATE ON playback_plan_outcomes FOR EACH ROW EXECUTE FUNCTION %[1]s()`, name),
	} {
		if _, err := f.pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.WithoutCancel(ctx), fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s ON playback_plan_outcomes; DROP FUNCTION IF EXISTS %[1]s()`, name))
	})
	before := evidenceLostCount(t, "fold_failed")
	summary := f.client(attempt, session, "fold-plan", playback.RouteEventPlanSummaryV3, "Silo Android",
		map[string]string{"played_ms": "60000", "stall_count": "0", "stall_total_ms": "0", "throughput_kbps": "60000"})
	summary.ConnectionDeviceID, summary.ConnectionKey, summary.ReceivedAt, summary.SampleLifetime = "tv-1", "local", time.Now(), 7*24*time.Hour
	f.apply(summary)

	f.expectRows(t, session)
	if got := evidenceLostCount(t, "fold_failed") - before; got != 1 {
		t.Errorf("fold_failed rose by %v, want 1", got)
	}
	var raw int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM playback_route_events WHERE playback_attempt_id = $1 AND event_id = $2`, attempt, summary.EventID).Scan(&raw); err != nil || raw != 1 {
		t.Errorf("raw route event rows = %d, %v; want 1", raw, err)
	}
	var sample *int
	if err := f.pool.QueryRow(ctx, `SELECT sample_kbps FROM playback_connections WHERE user_id = $1 AND device_id = 'tv-1'`, f.user).Scan(&sample); err != nil || sample == nil || *sample != 60000 {
		t.Errorf("connection sample = %v, %v; want 60000", sample, err)
	}
}

// A client event is keyed to its plan row by the session of the attempt
// identity the server read, which a client that reports by attempt id alone
// never names: ReportRouteEventV2 sets it, and no wire field can.
func TestReportRouteEventV2SetsOutcomeSession(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.InstallationID = serviceInstallation
	store := &recordingRouteEventPlanStoreV3{PlanStoreV3: handler.PlanStoreV3, events: make(chan playback.RouteEventRecordV3, 1)}
	handler.PlanStoreV3 = store
	if err := handler.PlanStoreV3.SaveAttempt(t.Context(), playback.AttemptRecordV3{
		PlaybackAttemptID: "attempt-outcome-0001", SessionID: "session-outcome-1", UserID: 1, ProfileID: "profile-1",
		RequestedMediaFileID: 42, EffectiveMediaFileID: 42, RequestDigest: "digest-outcome", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
	err := handler.ReportRouteEventV2(newAuthorizedPlaybackContext(), caller, PlaybackRouteEventCommand{EventID: uuid.NewString(), Event: playback.RouteEventV3{
		ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: "attempt-outcome-0001", Event: playback.RouteEventFirstFrameV3,
	}})
	if err != nil {
		t.Fatalf("report route event: %v", err)
	}
	select {
	case stored := <-store.events:
		if stored.SessionID != "" || stored.OutcomeSessionID != "session-outcome-1" || stored.RouteSnapshot != nil {
			t.Fatalf("stored event = session %q, outcome session %q, snapshot %v; want no session, outcome session session-outcome-1, no snapshot", stored.SessionID, stored.OutcomeSessionID, stored.RouteSnapshot)
		}
	case <-time.After(time.Second):
		t.Fatal("the route event was not stored")
	}
}

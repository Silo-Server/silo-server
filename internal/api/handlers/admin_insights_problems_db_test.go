package handlers

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

// problemsFixture seeds closed sessions, their plan evidence and refused
// starts into a cloned schema. Every case uses its own history client name, so
// its group row is the oracle for its classification; the client name an event
// carries is the app's own ("Silo Web" decides whether a summary is verified).
type problemsFixture struct {
	pool  *pgxpool.Pool
	store *planstore.Postgres
	user  int
}

func newProblemsFixture(t *testing.T) *problemsFixture {
	t.Helper()
	pool := insightsTestPool(t)
	// The plan evidence tables are not among insightsTestPool's clones.
	for _, table := range []string{"playback_plan_outcomes", "playback_start_refusals"} {
		if _, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s (LIKE public.%s INCLUDING ALL)", table, table)); err != nil {
			t.Fatalf("clone table %s: %v", table, err)
		}
	}
	// Store fixture attempts in a completed millisecond. A report cuts off
	// at the beginning of its current millisecond for round-trip paging.
	if _, err := pool.Exec(t.Context(), `ALTER TABLE playback_start_refusals ALTER COLUMN refused_at SET DEFAULT (now() - interval '1 second')`); err != nil {
		t.Fatal(err)
	}
	f := &problemsFixture{pool: pool, store: planstore.NewPostgres(pool)}
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ('viewer', 'user') RETURNING id`).Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	return f
}

// problemsSession is one closed history row and the events its app reported.
type problemsSession struct {
	client    string // the history row's client name, the case's group key
	endReason PlaybackEndReason
	played    float64 // measured play in seconds; 0 records none
	events    func(attempt, session string) []playback.RouteEventRecordV3
}

func (f *problemsFixture) seed(t *testing.T, s problemsSession) string {
	t.Helper()
	session, attempt := uuid.NewString(), "attempt-"+uuid.NewString()
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	entry := AdminPlaybackHistoryEntry{
		SessionID: session, UserID: f.user, ProfileID: "p-viewer", ProfileName: "Viewer",
		MediaItemID: "movie-1", MediaFileID: 1, PlayMethod: string(playback.PlayDirect),
		StartedAt: start.Format(time.RFC3339Nano), EndedAt: start.Add(10 * time.Minute).Format(time.RFC3339Nano),
		ClientIP: "192.0.2.10", DevicePlatform: "test", ClientName: s.client, ClientVersion: "1.0", ClientBuild: "7",
		VideoDecision: "direct", AudioDecision: "direct", EndReason: s.endReason,
	}
	if s.played > 0 {
		entry.Watch = playback.WatchTime{Measured: true, PlayedSeconds: s.played, Since: start, Until: start.Add(10 * time.Minute)}
	}
	if err := NewPGPlaybackAdminStore(f.pool, nil).RecordHistory(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	if s.events != nil {
		f.fold(t, s.events(attempt, session)...)
	}
	return session
}

// fold stores each event's contribution to its plan row, as the route event
// writer does after the raw insert.
func (f *problemsFixture) fold(t *testing.T, events ...playback.RouteEventRecordV3) {
	t.Helper()
	for _, event := range events {
		outcome, ok := playback.PlanOutcomeFromRouteEvent(event)
		if !ok {
			continue
		}
		if err := f.store.RecordPlanOutcome(t.Context(), outcome); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *problemsFixture) refuse(t *testing.T, client, reason string) {
	t.Helper()
	f.refuseFrom(t, client, "", reason)
}

func (f *problemsFixture) refuseFrom(t *testing.T, client, build, reason string) {
	t.Helper()
	if err := f.store.RecordStartRefusal(t.Context(), playback.StartRefusalV3{
		UserID: f.user, ProfileID: "p-viewer", MediaItemID: "movie-1", MediaFileID: 1, Reason: reason, ClientName: client, ClientVersion: "1.3.0", ClientBuild: build,
	}); err != nil {
		t.Fatal(err)
	}
}

// event is a route event an app reported for a session, with the session the
// server read from the attempt identity.
func (f *problemsFixture) event(attempt, session, plan, name, app string, diagnostics map[string]string) playback.RouteEventRecordV3 {
	return playback.RouteEventRecordV3{
		RouteEventV3: playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: attempt, SessionID: session, PlanID: plan, Event: name, Diagnostics: diagnostics},
		EventID:      uuid.NewString(), UserID: f.user, ProfileID: "p-viewer", ClientName: app, OutcomeSessionID: session,
	}
}

// snapshot is the server's own event after it committed a plan's route.
func (f *problemsFixture) snapshot(attempt, session, plan, method string, reasons ...string) playback.RouteEventRecordV3 {
	return playback.RouteEventRecordV3{
		RouteEventV3: playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: attempt, SessionID: session, PlanID: plan, Event: playback.RouteEventPlanSelectedV3},
		UserID:       f.user, ProfileID: "p-viewer", RouteSnapshot: &playback.PlanRouteSnapshotV3{PlayMethod: method, AdaptationReasons: reasons},
	}
}

func summaryOf(played, stalls, stalled int, marked bool) map[string]string {
	d := map[string]string{"played_ms": strconv.Itoa(played), "stall_count": strconv.Itoa(stalls), "stall_total_ms": strconv.Itoa(stalled)}
	if marked {
		d[playback.StallBasisKey] = playback.StallBasisPlaying
	}
	return d
}

func (f *problemsFixture) read(t *testing.T, q AdminInsightsProblemsQuery) *AdminInsightsProblems {
	t.Helper()
	q.Range = "7d"
	out, err := queryAdminInsightsProblems(t.Context(), f.pool, q)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func problemsGroup(out *AdminInsightsProblems, key string) (AdminInsightsProblemsGroup, bool) {
	for _, g := range out.Groups {
		if g.Key == key {
			return g, true
		}
	}
	return AdminInsightsProblemsGroup{}, false
}

func problemsOfKind(out *AdminInsightsProblems, kind, client string) []AdminInsightsProblemSession {
	var rows []AdminInsightsProblemSession
	for _, p := range out.Problems {
		if p.Kind == kind && p.ClientName == client {
			rows = append(rows, p)
		}
	}
	return rows
}

type problemsCounts struct{ sessions, pictured, failed, endedBeforePicture, heavy, unverified int64 }

// problemsCase is one session and the group row it must produce.
type problemsCase struct {
	name string
	s    problemsSession
	want *problemsCounts // nil: the session is not counted
}

// problemsClassifierCases is Check 2's table: one closed session per case, under
// its own client name.
func problemsClassifierCases(f *problemsFixture) []problemsCase {
	const web, android, roku = "Silo Web", "Silo Android", "Silo Roku"
	return []problemsCase{
		{"zero-played web summary without the marker is unverified, not heavy", problemsSession{client: "web-5930", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			// Issue 5930: a refused autoplay left paused, counted as one long stall.
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, web, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(0, 1, 7_202_925, false)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, unverified: 1}},
		{"legacy-only web plan is unverified", problemsSession{client: "web-legacy", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, web, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(100_000, 4, 60_000, false)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, unverified: 1}},
		{"legacy and marked summaries are judged on the marked one", problemsSession{client: "web-mixed", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, web, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(0, 1, 600_000, false)),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(120_000, 0, 0, true)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, unverified: 1}},
		{"marked web summary with zero played is not heavy", problemsSession{client: "web-marked-zero", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, web, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(0, 1, 20_000, true)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1}},
		{"marked web summary of 410 s played and 52 s stalled is heavy", problemsSession{client: "web-heavy", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, web, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, web, summaryOf(410_000, 3, 52_000, true)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, heavy: 1}},
		{"two adoptions of 20 s/10 s and 20 s/0 s pool to heavy", problemsSession{client: "pool-heavy", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, android, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(20_000, 1, 10_000, false)),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(20_000, 0, 0, false)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, heavy: 1}},
		{"a 30 s/10 s adoption then a clean 120 s one pool to not heavy", problemsSession{client: "pool-clean", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, android, nil),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(30_000, 1, 10_000, false)),
				f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(120_000, 0, 0, false)),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1}},
		{"roku session with no first_frame and 60 s measured has started", problemsSession{client: "roku-measured", endReason: PlaybackEndStopped, played: 60, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, roku, summaryOf(60_000, 0, 0, false))}
		}}, &problemsCounts{sessions: 1}},
		{"jellyfin session with measured play has started", problemsSession{client: "jellyfin-measured", endReason: PlaybackEndStopped, played: 120}, &problemsCounts{sessions: 1}},
		{"jellyfin session without measured play has no data", problemsSession{client: "jellyfin-silent", endReason: PlaybackEndStopped}, &problemsCounts{sessions: 1}},
		{"silent abort has no player evidence", problemsSession{client: "aborted-silent", endReason: PlaybackEndAborted}, &problemsCounts{sessions: 1}},
		{"reported abort with no playback is a failed start", problemsSession{client: "aborted-reported", endReason: PlaybackEndAborted, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(0, 0, 0, false))}
		}}, &problemsCounts{sessions: 1, failed: 1}},
		{"summary shows play despite a missing first frame", problemsSession{client: "summary-only", endReason: PlaybackEndAborted, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(40000, 1, 12000, false))}
		}}, &problemsCounts{sessions: 1, heavy: 1}},
		{"failed plan is a failed start", problemsSession{client: "plan-failed", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			failed := f.event(a, s, "plan", playback.RouteEventPlanFailedV3, android, nil)
			failed.FailureClassification = "decode_error"
			return []playback.RouteEventRecordV3{failed}
		}}, &problemsCounts{sessions: 1, failed: 1}},
		{"report with no picture and no failure ended before picture", problemsSession{client: "quitter", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, android, summaryOf(0, 0, 0, false))}
		}}, &problemsCounts{sessions: 1, endedBeforePicture: 1}},
		{"history row with no end reason is not counted", problemsSession{client: "still-open", endReason: "", events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanFailedV3, android, nil)}
		}}, nil},
		{"direct plan stalls and a transcode replan fails", problemsSession{client: "replan", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.snapshot(a, s, "plan-direct", "direct"),
				f.event(a, s, "plan-direct", playback.RouteEventFirstFrameV3, android, nil),
				f.event(a, s, "plan-direct", playback.RouteEventPlanSummaryV3, android, summaryOf(60_000, 2, 12_000, false)),
				f.snapshot(a, s, "plan-transcode", "transcode", playback.AdaptationBuffering, playback.AdaptationBandwidthLimit),
				f.event(a, s, "plan-transcode", playback.RouteEventPlanFailedV3, android, nil),
			}
		}}, &problemsCounts{sessions: 1, pictured: 1, heavy: 1}},
	}
}

// TestAdminInsightsProblemsClassifierDB covers the Problems classifier over
// the real read (Check 2 of the Problems view): each case seeds one closed
// session under its own client name and names the group row it must produce.
func TestAdminInsightsProblemsClassifierDB(t *testing.T) {
	f := newProblemsFixture(t)
	cases := problemsClassifierCases(f)

	var total problemsCounts
	for _, c := range cases {
		f.seed(t, c.s)
		if c.want != nil {
			total.sessions += c.want.sessions
			total.pictured += c.want.pictured
			total.failed += c.want.failed
			total.endedBeforePicture += c.want.endedBeforePicture
			total.heavy += c.want.heavy
			total.unverified += c.want.unverified
		}
	}
	out := f.read(t, AdminInsightsProblemsQuery{})
	checkProblemsGroups(t, out, cases, total)
	// Grouping changes only the groups. Play-method grouping takes the plan-level
	// SQL, where every plan matches without a method filter, and each other
	// grouping carries its own columns through the session-level SQL.
	for _, groupBy := range []string{InsightsProblemsGroupPlayMethod, InsightsProblemsGroupPlatform, InsightsProblemsGroupDevice} {
		got := f.read(t, AdminInsightsProblemsQuery{GroupBy: groupBy})
		got.Coverage.RefusalsSince = out.Coverage.RefusalsSince // set from each read's clock
		if !reflect.DeepEqual(got.Coverage, out.Coverage) || got.Totals != out.Totals || got.ProblemsTotal != out.ProblemsTotal ||
			!reflect.DeepEqual(got.Problems, out.Problems) || !reflect.DeepEqual(got.Timeline, out.Timeline) {
			t.Errorf("grouped by %s: coverage %+v, totals %+v, %d problems; want the default read's %+v, %+v, %d and the same rows and timeline",
				groupBy, got.Coverage, got.Totals, got.ProblemsTotal, out.Coverage, out.Totals, out.ProblemsTotal)
		}
	}
	var heavy, problems []string
	for _, row := range out.Problems {
		if row.Kind == InsightsProblemKindHeavyBuffering {
			heavy = append(heavy, row.SessionID)
		}
		if row.Kind == InsightsProblemKindHeavyBuffering || row.Kind == InsightsProblemKindFailedStart {
			problems = append(problems, row.SessionID)
		}
	}
	for _, tc := range []struct {
		kind  string
		ids   []string
		total int64
	}{
		{InsightsProblemKindHeavyBuffering, heavy, total.heavy},
		{"problems", problems, total.heavy + total.failed},
	} {
		first := f.read(t, AdminInsightsProblemsQuery{ProblemKind: tc.kind, ProblemsLimit: 1})
		top := first.Problems[0]
		page := f.read(t, AdminInsightsProblemsQuery{ProblemKind: tc.kind, ProblemsAfter: &InsightsProblemPosition{StartedAt: top.StartedAt, SessionID: top.SessionID}, ProblemsLimit: 1})
		if page.ProblemsBefore != 1 || page.ProblemsTotal != tc.total || len(page.Problems) != 1 || len(tc.ids) < 2 ||
			page.Problems[0].SessionID != tc.ids[1] || !page.ProblemsTruncated || page.Totals != out.Totals ||
			!reflect.DeepEqual(page.Timeline, out.Timeline) {
			t.Errorf("%s page = %+v, total %d, want second of %d and unchanged summary and timeline", tc.kind, page.Problems, page.ProblemsTotal, tc.total)
		}
	}
	if out.ProblemsTruncated {
		t.Errorf("problems_truncated is set with %d listed, want it unset under the cap", len(out.Problems))
	}

	t.Run("listed evidence", func(t *testing.T) { problemsListedEvidence(t, out) })
	t.Run("play method matches the plan that carries the evidence", func(t *testing.T) { problemsPlanMatching(t, f) })
	t.Run("group by play method lists a session under each plan's method", func(t *testing.T) { problemsGroupByMethod(t, f) })
	t.Run("device filter matches the displayed group", func(t *testing.T) {
		f.seed(t, problemsSession{client: "device", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			first, second := f.snapshot(a, s, "first", "direct"), f.snapshot(a, s, "second", "transcode")
			first.ClientModel, second.ClientModel = " TV ", "Watch"
			return []playback.RouteEventRecordV3{first, second}
		}})
		for model, want := range map[string]int64{"TV": 1, "Watch": 0} {
			got := f.read(t, AdminInsightsProblemsQuery{DeviceModel: model, GroupBy: InsightsProblemsGroupDevice})
			if got.Coverage.Sessions != want || (want != 0 && (len(got.Groups) != 1 || got.Groups[0].Key != model)) {
				t.Errorf("device %q: got %v, want %d sessions in that group", model, got.Groups, want)
			}
			if byClient := f.read(t, AdminInsightsProblemsQuery{DeviceModel: model}); byClient.Coverage.Sessions != want {
				t.Errorf("device %q grouped by client: %d sessions, want %d", model, byClient.Coverage.Sessions, want)
			}
		}
	})
	t.Run("daily attempts across local midnight", problemsTimeline)
	t.Run("new arrivals between pages", problemsPagingCutoff)
	t.Run("refused starts", problemsRefusals)
	t.Run("problem list cut", problemsListCut)
	t.Run("group cap", problemsGroupCap)
	t.Run("renamed profile", problemsRenamedProfile)
}

// problemsGroupCap covers the group cap: one client more than the cap lists the
// first cap by key and sets the flag, with the refused starts in the read and
// with a play method filter, which leaves them out.
func problemsGroupCap(t *testing.T) {
	f := newProblemsFixture(t)
	for i := range insightsProblemsMaxGroups + 1 {
		f.seed(t, problemsSession{client: fmt.Sprintf("client-%03d", i), endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{
				f.snapshot(a, s, "plan", "direct"),
				f.event(a, s, "plan", playback.RouteEventFirstFrameV3, "Silo Android", nil),
			}
		}})
	}
	last := fmt.Sprintf("client-%03d", insightsProblemsMaxGroups-1)
	// A page of refusal-only keys sorts before every session key. The
	// last visible session group must still get its own refusal count.
	if _, err := f.pool.Exec(t.Context(), `
		INSERT INTO playback_start_refusals (user_id, profile_id, media_file_id, reason, client_name)
		SELECT $1, 'p-viewer', 1, 'source_unreadable', 'aaa-' || i
		FROM generate_series(1, $2::int) i`, f.user, insightsProblemsMaxGroups+1); err != nil {
		t.Fatal(err)
	}
	f.refuse(t, last, "source_unreadable")
	provider, err := NewAdminInsightsProvider(t.Context(), f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	q := AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{Range: "7d"}, GroupsLimit: 10, ProblemsLimit: 10, RefusalsLimit: 10}
	if _, err := provider.Problems(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	q.GroupsLimit = 2
	if first, err := provider.Problems(t.Context(), q); err != nil || len(first.Groups) != 2 {
		t.Fatalf("first page did not resize: %v, error %v", first, err)
	}
	q.GroupsAfter = &InsightsGroupPosition{Sessions: 1, Key: last}
	page, err := provider.Problems(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if page.GroupsBefore != 200 || page.GroupsTotal != 402 || len(page.Groups) != 2 || page.Groups[0].Key != "client-200" || page.Groups[1].Key != "aaa-1" || !page.GroupsTruncated {
		t.Errorf("group boundary = %+v, total %d, want last session group then first refusal-only group", page.Groups, page.GroupsTotal)
	}
	for name, q := range map[string]AdminInsightsProblemsQuery{
		"with refused starts":    {},
		"play method filter set": {PlayMethod: "direct"},
	} {
		out := f.read(t, q)
		if n := len(out.Groups); n != insightsProblemsMaxGroups || !out.GroupsTruncated || out.Groups[n-1].Key != last {
			t.Fatalf("%s: %d groups, truncated %v, want %d, true and %s last", name, n, out.GroupsTruncated, insightsProblemsMaxGroups, last)
		}
		if q.PlayMethod == "" {
			if got := out.Groups[len(out.Groups)-1].RefusedStarts; got != 1 {
				t.Errorf("last visible group has %d refused starts, want 1", got)
			}
			if !out.RefusalsTruncated || len(out.Refusals) != insightsProblemsMaxRefusals || out.Totals.RefusedStarts.Fault != insightsProblemsMaxGroups+2 {
				t.Errorf("refusal cap: listed=%d truncated=%v totals=%+v", len(out.Refusals), out.RefusalsTruncated, out.Totals.RefusedStarts)
			}
		}
	}
	// Three session groups leave the window, including the cursor boundary.
	// The boundary client now sorts after the cursor as a refusal-only group.
	if _, err := f.pool.Exec(t.Context(), `UPDATE admin_playback_history SET started_at = started_at - interval '8 days', ended_at = ended_at - interval '8 days'
        WHERE client_name IN ('client-197', 'client-198', 'client-199')`); err != nil {
		t.Fatal(err)
	}
	shifted := f.read(t, q)
	if shifted.GroupsBefore != 197 || len(shifted.Groups) == 0 || shifted.Groups[0].Key != "client-200" {
		t.Errorf("groups before cursor = %d, rows = %+v, want 197 before client-200", shifted.GroupsBefore, shifted.Groups)
	}
}

// problemsListCut covers the list cap: one failed start more than the cap lists
// the newest cap and sets the flag, while the totals still count every session.
func problemsListCut(t *testing.T) {
	f := newProblemsFixture(t)
	for range insightsProblemsMaxProblems + 1 {
		f.seed(t, problemsSession{client: "many", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanFailedV3, "player", nil)}
		}})
	}
	out := f.read(t, AdminInsightsProblemsQuery{})
	if len(out.Problems) != insightsProblemsMaxProblems || !out.ProblemsTruncated {
		t.Errorf("listed %d problems, truncated %v, want %d and true", len(out.Problems), out.ProblemsTruncated, insightsProblemsMaxProblems)
	}
	if out.Totals.FailedStarts != insightsProblemsMaxProblems+1 {
		t.Errorf("failed starts = %d, want all %d counted", out.Totals.FailedStarts, insightsProblemsMaxProblems+1)
	}
}

// checkProblemsGroups compares each case's group row and the summed totals.
func checkProblemsGroups(t *testing.T, out *AdminInsightsProblems, cases []problemsCase, total problemsCounts) {
	t.Helper()
	for _, c := range cases {
		g, counted := problemsGroup(out, c.s.client)
		if c.want == nil {
			if counted {
				t.Errorf("%s: group %+v exists, want none", c.name, g)
			}
			continue
		}
		got := problemsCounts{g.Sessions, g.PicturedSessions, g.FailedStarts, g.EndedBeforePicture, g.HeavyBuffering, g.UnverifiedWebSessions}
		if !counted || got != *c.want {
			t.Errorf("%s: group = %+v (counted %v), want %+v", c.name, got, counted, *c.want)
		}
	}
	got := problemsCounts{out.Coverage.Sessions, out.Coverage.PicturedSessions, out.Totals.FailedStarts, out.Totals.EndedBeforePicture, out.Totals.HeavyBuffering, out.Coverage.UnverifiedWebSessions}
	if got != total {
		t.Errorf("totals = %+v, want %+v", got, total)
	}
	// Jellyfin (measured and silent) and the silent aborted session sent no report.
	if out.Coverage.UnreportedSessions != 3 {
		t.Errorf("unreported sessions = %d, want 3", out.Coverage.UnreportedSessions)
	}
	if want := total.failed + total.heavy; out.Totals.Problems != want {
		t.Errorf("problems = %d, want failed + heavy = %d", out.Totals.Problems, want)
	}
}

func problemsListedEvidence(t *testing.T, out *AdminInsightsProblems) {
	t.Helper()
	if rows := problemsOfKind(out, InsightsProblemKindFailedStart, "aborted-reported"); len(rows) != 1 || rows[0].EndReason != "aborted" || rows[0].FailureClassification != nil {
		t.Errorf("aborted session rows = %+v, want one failed start ended aborted with no player error", rows)
	}
	if rows := problemsOfKind(out, InsightsProblemKindFailedStart, "plan-failed"); len(rows) != 1 || rows[0].FailureClassification == nil || *rows[0].FailureClassification != "decode_error" {
		t.Errorf("failed plan rows = %+v, want one failed start with decode_error", rows)
	}
	rows := problemsOfKind(out, InsightsProblemKindHeavyBuffering, "web-heavy")
	if len(rows) != 1 || rows[0].PlayedMs != 410_000 || rows[0].StallTotalMs != 52_000 || rows[0].StallCount != 3 {
		t.Errorf("heavy web rows = %+v, want one with 410000 ms played, 52000 ms stalled, 3 stalls", rows)
	}
	if rows := problemsOfKind(out, InsightsProblemKindEndedBeforePicture, "quitter"); len(rows) != 1 {
		t.Errorf("quitter rows = %+v, want one ended before picture", rows)
	}
	for _, client := range []string{"aborted-silent", "web-5930", "jellyfin-silent", "web-marked-zero"} {
		for _, p := range out.Problems {
			if p.ClientName == client {
				t.Errorf("%s is listed as %s, want it left out", client, p.Kind)
			}
		}
	}
}

func problemsPlanMatching(t *testing.T, f *problemsFixture) {
	t.Helper()
	direct := f.read(t, AdminInsightsProblemsQuery{PlayMethod: "direct"})
	if g, ok := problemsGroup(direct, "replan"); !ok || g.HeavyBuffering != 1 || g.Sessions != 1 {
		t.Errorf("replan under direct = %+v (found %v), want 1 session, heavy", g, ok)
	}
	rows := problemsOfKind(direct, InsightsProblemKindHeavyBuffering, "replan")
	if len(rows) != 1 || rows[0].PlayMethod != "direct" || rows[0].StallTotalMs != 12_000 {
		t.Errorf("replan heavy rows under direct = %+v, want the direct plan's evidence", rows)
	}
	transcode := f.read(t, AdminInsightsProblemsQuery{PlayMethod: "transcode"})
	// The first plan's picture rules out a failed start even when the
	// filter matches only the failed plan.
	if g, ok := problemsGroup(transcode, "replan"); !ok || g.HeavyBuffering != 0 || g.FailedStarts != 0 || g.PicturedSessions != 1 {
		t.Errorf("replan under transcode = %+v (found %v), want a pictured session without a problem", g, ok)
	}
	byReason := f.read(t, AdminInsightsProblemsQuery{ClientName: "replan", AdaptationReason: playback.AdaptationBuffering})
	if g, ok := problemsGroup(byReason, "replan"); !ok || g.HeavyBuffering != 0 || g.Sessions != 1 {
		t.Errorf("replan under reason buffering = %+v (found %v), want 1 session, not heavy", g, ok)
	}
}

func problemsGroupByMethod(t *testing.T, f *problemsFixture) {
	t.Helper()
	byMethod := f.read(t, AdminInsightsProblemsQuery{ClientName: "replan", GroupBy: InsightsProblemsGroupPlayMethod})
	var keys []string
	for _, g := range byMethod.Groups {
		keys = append(keys, fmt.Sprintf("%s:%d:%d", g.Key, g.Sessions, g.HeavyBuffering))
	}
	if want := []string{"direct:1:1", "transcode:1:0"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("groups = %v, want %v", keys, want)
	}
	if byMethod.Totals.HeavyBuffering != 1 || byMethod.Coverage.Sessions != 1 {
		t.Errorf("totals = %+v over %d sessions, want the one heavy session counted once", byMethod.Totals, byMethod.Coverage.Sessions)
	}
	byReason := f.read(t, AdminInsightsProblemsQuery{ClientName: "replan", GroupBy: InsightsProblemsGroupAdaptationReason})
	if len(byReason.Groups) != 3 || byReason.Coverage.Sessions != 1 || len(byReason.Problems) != 1 || byReason.Problems[0].PlayMethod != "direct" {
		t.Errorf("two reasons and a direct plan: groups=%+v coverage=%+v rows=%+v", byReason.Groups, byReason.Coverage, byReason.Problems)
	}
}

// problemsRenamedProfile: the session list and the refused starts name a
// renamed profile as it is now, not as its rows recorded it (#3450).
func problemsRenamedProfile(t *testing.T) {
	f := newProblemsFixture(t)
	f.seed(t, problemsSession{client: "renamed", endReason: PlaybackEndAborted, events: func(a, s string) []playback.RouteEventRecordV3 {
		return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanSummaryV3, "Silo Android", summaryOf(0, 0, 0, false))}
	}})
	f.refuse(t, "renamed", "source_unreadable")
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO user_profiles (id, user_id, name) VALUES ('p-viewer', $1, 'Renamed')`, f.user); err != nil {
		t.Fatal(err)
	}
	out := f.read(t, AdminInsightsProblemsQuery{})
	if len(out.Problems) != 1 || out.Problems[0].ProfileName != "Renamed" {
		t.Errorf("problem sessions = %+v, want one under the current name", out.Problems)
	} else if got := out.Problems[0]; got.ClientVersion != "1.0" || got.ClientBuild != "7" {
		t.Errorf("problem session names app %q build %q, want 1.0 build 7", got.ClientVersion, got.ClientBuild)
	}
	if len(out.Refusals) != 1 || out.Refusals[0].ProfileName != "Renamed" {
		t.Errorf("refused starts = %+v, want one under the current name", out.Refusals)
	}
}

// problemsRefusals covers the refused-start side of the read: a policy or
// not-supported refusal stays out of the headline, a fault is in it and in its
// client's group row, and not-supported reasons name the clients they hit.
func problemsRefusals(t *testing.T) {
	f := newProblemsFixture(t)
	f.refuse(t, "old", "source_unreadable")
	if _, err := f.pool.Exec(t.Context(), "UPDATE playback_start_refusals SET refused_at = now() - interval '91 days'"); err != nil {
		t.Fatal(err)
	}
	all, err := queryAdminInsightsProblems(t.Context(), f.pool, AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{Range: "all"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Refusals) != 0 || all.Totals.Problems != 0 || all.From.Before(all.Coverage.RefusalsSince) {
		t.Errorf("all-time read includes an expired refusal before cleanup: from %v, rows %v", all.From, all.Refusals)
	}
	past, err := queryAdminInsightsProblems(t.Context(), f.pool, AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{Range: "all"}, AsOf: all.To.AddDate(0, 0, -10)})
	if err != nil {
		t.Fatal(err)
	}
	if past.RefusalsTotal != 0 || past.Coverage.RefusalsSince.Before(all.Coverage.RefusalsSince) {
		t.Errorf("old cutoff reopened expired records: %v since %v", past.Refusals, past.Coverage.RefusalsSince)
	}
	f.refuse(t, "policy-client", "stream_limit_reached")
	f.refuseFrom(t, "unsupported-client", "30", "client_hls_unsupported")
	f.refuseFrom(t, "unsupported-client", "31", "client_hls_unsupported")
	f.refuse(t, "other-client", "hdr_transcode_unsupported")
	f.refuse(t, "fault-client", "source_unreadable")
	f.refuse(t, "fault-client", "a_reason_nobody_listed")

	out := f.read(t, AdminInsightsProblemsQuery{})
	if want := (AdminInsightsProblemsRefusals{Fault: 2, NotSupported: 3, Policy: 1}); out.Totals.RefusedStarts != want {
		t.Errorf("refused starts = %+v, want %+v", out.Totals.RefusedStarts, want)
	}
	if out.Totals.Problems != 2 {
		t.Errorf("problems = %d, want only the 2 fault refusals", out.Totals.Problems)
	}
	if g, ok := problemsGroup(out, "fault-client"); !ok || g.RefusedStarts != 2 || g.Sessions != 0 {
		t.Errorf("fault-client group = %+v (found %v), want 2 refused starts and no sessions", g, ok)
	}
	for _, key := range []string{"policy-client", "unsupported-client"} {
		if g, ok := problemsGroup(out, key); ok && g.RefusedStarts != 0 {
			t.Errorf("%s group has %d refused starts, want not-supported and policy refusals left out of groups", key, g.RefusedStarts)
		}
	}
	if want := []AdminInsightsNotSupportedReason{
		{Reason: "client_hls_unsupported", Count: 2, Clients: []string{"unsupported-client"}},
		{Reason: "hdr_transcode_unsupported", Count: 1, Clients: []string{"other-client"}},
	}; !reflect.DeepEqual(out.NotSupportedReasons, want) {
		t.Errorf("not-supported reasons = %+v, want %+v", out.NotSupportedReasons, want)
	}
	kinds := map[string]string{}
	var repeated int64
	for _, r := range out.Refusals {
		kinds[r.Reason] = r.Kind
		if r.Reason == "client_hls_unsupported" {
			repeated = r.Count
		}
	}
	if want := map[string]string{
		"stream_limit_reached": InsightsRefusalKindPolicy, "client_hls_unsupported": InsightsRefusalKindNotSupported,
		"hdr_transcode_unsupported": InsightsRefusalKindNotSupported, "source_unreadable": InsightsRefusalKindFault,
		"a_reason_nobody_listed": InsightsRefusalKindFault,
	}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("refusal kinds = %v, want %v", kinds, want)
	}
	first := f.read(t, AdminInsightsProblemsQuery{RefusalKind: InsightsRefusalKindNotSupported, RefusalsLimit: 1})
	top := first.Refusals[0]
	page := f.read(t, AdminInsightsProblemsQuery{RefusalKind: InsightsRefusalKindNotSupported, RefusalsLimit: 1, RefusalsAfter: &InsightsRefusalPosition{LastAt: top.LastAt, ID: top.ID}})
	if page.RefusalsBefore != 1 || page.RefusalsTotal != 2 || len(page.Refusals) != 1 || page.Refusals[0].Count != 2 || page.RefusalsTruncated || page.Totals != out.Totals {
		t.Errorf("unsupported page = %+v, total %d, want the repeated refusal and unchanged summary", page.Refusals, page.RefusalsTotal)
	} else if got := page.Refusals[0]; got.ClientVersion != "1.3.0" || got.ClientBuild != "31" {
		t.Errorf("repeated refusal names app %q build %q, want the latest attempt's 1.3.0 build 31", got.ClientVersion, got.ClientBuild)
	}
	if repeated != 2 {
		t.Errorf("a repeated refusal counts %d, want one row with count 2", repeated)
	}

	// A play method or reason filter leaves refusals out: no plan ran.
	if out := f.read(t, AdminInsightsProblemsQuery{PlayMethod: "direct"}); out.Totals.RefusedStarts != (AdminInsightsProblemsRefusals{}) || len(out.Refusals) != 0 {
		t.Errorf("refusals under a play method filter = %+v, %d listed, want none", out.Totals.RefusedStarts, len(out.Refusals))
	}
	if out := f.read(t, AdminInsightsProblemsQuery{ClientName: "fault-client"}); out.Totals.RefusedStarts.Fault != 2 || out.Totals.RefusedStarts.Policy != 0 {
		t.Errorf("refusals under the client filter = %+v, want only fault-client's 2 faults", out.Totals.RefusedStarts)
	}
	// The same reason can mean a policy blocked a 4K encode or no version fit.
	for _, policy := range []bool{false, true} {
		if err := f.store.RecordStartRefusal(t.Context(), playback.StartRefusalV3{
			UserID: f.user, ProfileID: "p-viewer", MediaItemID: "movie-1", MediaFileID: 1,
			Reason: playback.TerminalNoAlternateVersionV3, ClientName: "versions", SettingsDependent: policy,
		}); err != nil {
			t.Fatal(err)
		}
	}
	versions := f.read(t, AdminInsightsProblemsQuery{ClientName: "versions"})
	if len(versions.Refusals) != 2 || versions.Totals.RefusedStarts != (AdminInsightsProblemsRefusals{Policy: 1, NotSupported: 1}) {
		t.Errorf("alternate version refusals = %+v, want one policy and one unsupported", versions.Refusals)
	}
}

func problemsTimeline(t *testing.T) {
	f := newProblemsFixture(t)
	f.seed(t, problemsSession{client: "tv", endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
		return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanFailedV3, "player", nil)}
	}})
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	if _, err := f.pool.Exec(t.Context(), "UPDATE admin_playback_history SET started_at = $1", day.Add(23*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, h := range []int{14, 23, 23} {
		if _, err := f.pool.Exec(t.Context(), `INSERT INTO playback_start_refusals (user_id, profile_id, media_file_id, reason, client_name, refused_at)
            VALUES ($1,'p-viewer',1,'source_unreadable','tv',$2)`, f.user, day.Add(time.Duration(h)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	out := f.read(t, AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{TZ: "Asia/Tokyo"}, ProblemKind: InsightsProblemKindHeavyBuffering, RefusalKind: InsightsRefusalKindPolicy})
	want := []AdminInsightsProblemsDay{
		{Date: day.Format(time.DateOnly), Fault: 1},
		{Date: day.AddDate(0, 0, 1).Format(time.DateOnly), Fault: 2, FailedStarts: 1},
	}
	if !reflect.DeepEqual(out.Timeline, want) || len(out.Refusals) != 0 || len(out.Problems) != 0 {
		t.Errorf("timeline = %+v, want %+v despite empty filtered lists", out.Timeline, want)
	}
	legacy := f.read(t, AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{TZ: out.TZ}, Legacy: true})
	if len(legacy.Timeline) != 0 || legacy.Totals != out.Totals {
		t.Errorf("legacy report totals = %+v, timeline = %+v, want %+v and no timeline", legacy.Totals, legacy.Timeline, out.Totals)
	}
}

func problemsPagingCutoff(t *testing.T) {
	f := newProblemsFixture(t)
	seed := func(client string, start, end time.Time) {
		t.Helper()
		id := f.seed(t, problemsSession{client: client, endReason: PlaybackEndStopped, events: func(a, s string) []playback.RouteEventRecordV3 {
			return []playback.RouteEventRecordV3{f.event(a, s, "plan", playback.RouteEventPlanFailedV3, "player", nil)}
		}})
		if _, err := f.pool.Exec(t.Context(), "UPDATE admin_playback_history SET started_at = $1, ended_at = $2 WHERE session_id = $3", start, end, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(t.Context(), `INSERT INTO playback_start_refusals (user_id, profile_id, media_file_id, reason, client_name, refused_at)
            VALUES ($1,'p-viewer',1,'source_unreadable',$2,$3)`, f.user, client, end); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	// Tied timestamps exercise both secondary keys. The legacy report
	// orders these refusals by client name, the paged one by attempt ID.
	seed("alpha", now.Add(-2*time.Hour), now.Add(-time.Hour))
	seed("zulu", now.Add(-2*time.Hour), now.Add(-time.Hour))
	legacy := f.read(t, AdminInsightsProblemsQuery{Legacy: true})
	if len(legacy.Refusals) != 2 || legacy.Refusals[0].ClientName != "alpha" {
		t.Fatalf("legacy refusal order = %+v", legacy.Refusals)
	}
	q := AdminInsightsProblemsQuery{ProblemsLimit: 1, RefusalsLimit: 1}
	first := f.read(t, q)
	if !first.ProblemsTruncated || !first.RefusalsTruncated || len(first.Problems) != 1 || len(first.Refusals) != 1 || first.Refusals[0].ClientName != "zulu" {
		t.Fatalf("first page = %+v and %+v", first.Problems, first.Refusals)
	}
	if first.AsOf.IsZero() || !first.AsOf.Equal(first.To) || first.AsOf.Nanosecond()%1_000_000 != 0 {
		t.Fatalf("first page cutoff %v, window end %v", first.AsOf, first.To)
	}
	// A session which began before the cutoff only closed after the first page.
	seed("later", first.AsOf.Add(-time.Minute), time.Now().UTC())
	q.AsOf = first.AsOf
	q.ProblemsAfter = &InsightsProblemPosition{StartedAt: first.Problems[0].StartedAt, SessionID: first.Problems[0].SessionID}
	q.RefusalsAfter = &InsightsRefusalPosition{LastAt: first.Refusals[0].LastAt, ID: first.Refusals[0].ID}
	for _, rng := range []string{"7d", "custom", "all"} {
		q.Range = rng
		if rng == "custom" {
			q.FromDate = now.AddDate(0, 0, -1).Format(time.DateOnly)
			q.ToDate = now.Format(time.DateOnly)
		}
		page, err := queryAdminInsightsProblems(t.Context(), f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		if page.ProblemsTruncated || page.RefusalsTruncated || page.ProblemsTotal != 2 || page.RefusalsTotal != 2 || len(page.Problems) != 1 || page.Problems[0].SessionID == first.Problems[0].SessionID ||
			len(page.Refusals) != 1 || page.Refusals[0].ClientName != "alpha" || !page.AsOf.Equal(first.AsOf) {
			t.Errorf("%s second page shifted, got %v and %v", rng, page.Problems, page.Refusals)
		}
	}
}

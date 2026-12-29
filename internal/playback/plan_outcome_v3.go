package playback

import (
	"math"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/telemetry"
)

// The admin Problems view reads one row per (playback session, plan). Each
// stored route event that carries evidence about a plan folds into that row.
// Every merge in the row is order-free (OR, sum, LEAST, a conflict flag), so
// replicas may fold one session's events in any order, and a retried report
// is dropped by its event_id before it reaches the fold.

const (
	// StallBasisKey is the plan_summary diagnostic a player sets to say how it
	// counted stall time. Only StallBasisPlaying is defined: "stall time counts
	// only while the player is trying to play".
	StallBasisKey     = "stall_basis"
	StallBasisPlaying = "playing"

	// Bounds on the summary numbers a fold accepts, as the metrics' summary
	// parser bounds them (observePlanSummary): seven days of milliseconds, and
	// a stall count no real playback reaches.
	planOutcomeMaxMs         = 7 * 24 * 60 * 60 * 1000
	planOutcomeMaxStallCount = 1_000_000
)

// PlanRouteSnapshotV3 is the route the server chose for a plan: the play
// method and why the route adapts. Only the server's own start and replan
// emitters set it, from the committed plan.
type PlanRouteSnapshotV3 struct {
	PlayMethod        string
	AdaptationReasons []string
}

// PlanOutcomeV3 is one stored route event's contribution to its plan's row.
// Every field adds to the row by an order-free merge: Route sets the row's
// route when it has none, and a second, different route marks a conflict.
type PlanOutcomeV3 struct {
	SessionID string
	PlanID    string
	UserID    int
	// Route is nil unless the event is a server snapshot. Its reasons are
	// normalized and never nil, so a direct plan stores an empty list.
	Route                 *PlanRouteSnapshotV3
	DeviceModel           string
	FirstFrame            bool
	Failed                bool
	FailureClassification string
	// Summaries counts the plan_summary events whose numbers the row trusts;
	// UnverifiedSummaries counts the Silo Web ones that carry no stall basis.
	Summaries           int
	UnverifiedSummaries int
	PlayedMs            int64
	StallCount          int64
	StallTotalMs        int64
}

// StartRefusalV3 is one start the server refused after it saved the attempt.
type StartRefusalV3 struct {
	UserID            int
	ProfileID         string
	MediaItemID       string
	MediaFileID       int
	Reason            string
	SettingsDependent bool
	ClientName        string
	ClientVersion     string
	ClientBuild       string
	DevicePlatform    string
	DeviceModel       string
}

// PlanOutcomeFromRouteEvent maps a stored route event to its plan row's
// contribution. It returns false for an event that is not folded: one that
// is neither a server snapshot nor a first_frame, plan_failed or plan_summary,
// and one with no session to key the row by.
func PlanOutcomeFromRouteEvent(record RouteEventRecordV3) (PlanOutcomeV3, bool) {
	out := PlanOutcomeV3{PlanID: record.PlanID, UserID: record.UserID, DeviceModel: record.ClientModel}
	switch {
	case record.RouteSnapshot != nil:
		// A server snapshot names its own session. Client events never carry
		// one: the field is not on the wire type.
		out.SessionID = record.SessionID
		reasons := NormalizeAdaptationReasons(record.RouteSnapshot.AdaptationReasons)
		if reasons == nil {
			reasons = []string{}
		}
		out.Route = &PlanRouteSnapshotV3{PlayMethod: record.RouteSnapshot.PlayMethod, AdaptationReasons: reasons}
	case record.Event == RouteEventFirstFrameV3:
		out.SessionID = record.OutcomeSessionID
		out.FirstFrame = true
	case record.Event == RouteEventPlanFailedV3:
		out.SessionID = record.OutcomeSessionID
		out.Failed = true
		out.FailureClassification = record.FailureClassification
	case record.Event == RouteEventPlanSummaryV3:
		out.SessionID = record.OutcomeSessionID
		foldPlanSummary(&out, record)
	default:
		return PlanOutcomeV3{}, false
	}
	if out.SessionID == "" {
		return PlanOutcomeV3{}, false
	}
	return out, true
}

// foldPlanSummary adds a plan_summary's report. A Silo Web summary without
// the stall basis may count a paused start as stalling, so it is only noted;
// every other summary is taken as reported. A summary with a bad number still
// counts as a report and adds none.
func foldPlanSummary(out *PlanOutcomeV3, record RouteEventRecordV3) {
	if telemetry.ClientLabel(record.ClientName) == "web" && record.Diagnostics[StallBasisKey] != StallBasisPlaying {
		out.UnverifiedSummaries = 1
		return
	}
	out.Summaries = 1
	played, ok1 := summaryNumber(record.Diagnostics["played_ms"], planOutcomeMaxMs)
	count, ok2 := summaryNumber(record.Diagnostics["stall_count"], planOutcomeMaxStallCount)
	stalled, ok3 := summaryNumber(record.Diagnostics["stall_total_ms"], planOutcomeMaxMs)
	if ok1 && ok2 && ok3 {
		out.PlayedMs, out.StallCount, out.StallTotalMs = played, count, stalled
	}
}

// summaryNumber parses a diagnostic as a number in [0, limit], rounded to the
// nearest integer.
func summaryNumber(value string, limit float64) (int64, bool) {
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(number) || number < 0 || number > limit {
		return 0, false
	}
	return int64(math.Round(number)), true
}

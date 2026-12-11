package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The Insights Problems read: which closed playback sessions failed to start,
// ended before a picture or rebuffered heavily, and which starts the server
// refused. The classification runs at read time over playback history and the
// plan rows the route-event writer folds (playback_plan_outcomes), so a
// threshold change also applies to past sessions. One statement classifies the
// sessions; its totals, groups and list read the same CTEs, so they cannot
// disagree.

const (
	InsightsProblemsGroupClient           = "client"
	InsightsProblemsGroupPlatform         = "platform"
	InsightsProblemsGroupDevice           = "device"
	InsightsProblemsGroupPlayMethod       = "play_method"
	InsightsProblemsGroupAdaptationReason = "adaptation_reason"

	InsightsProblemKindFailedStart        = "failed_start"
	InsightsProblemKindHeavyBuffering     = "heavy_buffering"
	InsightsProblemKindEndedBeforePicture = "ended_before_picture"

	InsightsRefusalKindFault        = "fault"
	InsightsRefusalKindNotSupported = "not_supported"
	InsightsRefusalKindPolicy       = "policy"

	// insightsProblemsMaxGroups, insightsProblemsMaxProblems and
	// insightsProblemsMaxRefusals cap the groups, the session list and the
	// refusal list one read returns.
	insightsProblemsMaxGroups   = 200
	insightsProblemsMaxProblems = 100
	insightsProblemsMaxRefusals = 100
	// insightsProblemsMaxClients caps the client names a not-supported reason
	// lists.
	insightsProblemsMaxClients = 10

	// insightsRefusalRetentionDays is how long the playback store keeps a start
	// refusal (planstore's retention); the read reports the date it reaches.
	insightsRefusalRetentionDays = 90
)

// A plan is heavy buffering when, over its totals in the session, the viewer
// played at least this long, stalled at least this long and at least once, and
// stalled for at least this share of played plus stalled time.
const (
	insightsHeavyMinPlayedMs     = 30_000
	insightsHeavyMinStallMs      = 10_000
	insightsHeavyMinStalls       = 1
	insightsHeavyMinStallPercent = 10
)

// insightsPolicyRefusals and insightsNotSupportedRefusals are the refusal
// reasons that are not server faults: a limit or setting the admin chose, and
// a route the client or the file cannot take. Any other reason, a new one
// included, is a fault, so it shows up instead of hiding.
var (
	insightsPolicyRefusals = []string{
		"stream_limit_reached", "transcode_limit_reached", "transcoding_disabled", "local_transcode_disabled",
		"audio_transcoding_disabled", "bitrate_policy_unavailable", "policy_denied", "routing_policy_unsatisfied",
	}
	insightsNotSupportedRefusals = []string{
		"client_hls_unsupported", "hdr_transcode_unsupported", "audio_conversion_unsupported",
		"video_conversion_unsupported", "dv_conversion_unsupported", "subtitle_conversion_unsupported",
		"subtitle_burn_in_source_unsupported", "subtitle_codec_unsupported", "subtitle_track_invalid",
		"subtitle_track_unavailable", "subtitle_unavailable_in_version", "no_alternate_version",
		"adaptation_unavailable", "adaptation_exhausted",
	}
)

// AdminInsightsProblemsQuery extends the shared window query with the
// Problems filters and grouping. The client, platform and device filters take
// a group key as the read returns it; the play method and adaptation reason
// filters match the plan that carries the evidence.
type AdminInsightsProblemsQuery struct {
	AdminInsightsWindowQuery
	ClientName       string
	DevicePlatform   string
	DeviceModel      string
	PlayMethod       string
	AdaptationReason string
	GroupBy          string // client (default) | platform | device | play_method | adaptation_reason
}

// AdminInsightsProblemsCoverage tells how much of the window's sessions the
// clients reported on, so a silent client is never read as a failing one.
type AdminInsightsProblemsCoverage struct {
	Sessions              int64
	ReportingSessions     int64
	PicturedSessions      int64
	UnreportedSessions    int64
	UnverifiedWebSessions int64
	// ReportsSince is when the oldest stored plan row was created; nil when
	// there is none. RefusalsSince is the oldest start refusal the store keeps.
	ReportsSince  *time.Time
	RefusalsSince time.Time
}

// AdminInsightsProblemsRefusals counts refused starts by kind.
type AdminInsightsProblemsRefusals struct {
	Fault        int64
	NotSupported int64
	Policy       int64
}

// AdminInsightsProblemsTotals counts the window's problems. Problems is
// FailedStarts + HeavyBuffering + RefusedStarts.Fault; not-supported and
// policy refusals and sessions that ended before a picture sit beside it.
type AdminInsightsProblemsTotals struct {
	Problems           int64
	FailedStarts       int64
	HeavyBuffering     int64
	EndedBeforePicture int64
	RefusedStarts      AdminInsightsProblemsRefusals
}

// AdminInsightsProblemsGroup is one group row. RefusedStarts counts server
// faults only.
type AdminInsightsProblemsGroup struct {
	Key                   string
	Sessions              int64
	PicturedSessions      int64
	FailedStarts          int64
	EndedBeforePicture    int64
	HeavyBuffering        int64
	UnverifiedWebSessions int64
	RefusedStarts         int64
}

// AdminInsightsProblemSession is one listed session. The session statement builds
// it as JSON, so each field carries its column name.
type AdminInsightsProblemSession struct {
	Kind                  string    `json:"kind"`
	SessionID             string    `json:"session_id"`
	StartedAt             time.Time `json:"started_at"`
	EndedAt               time.Time `json:"ended_at"`
	MediaItemID           string    `json:"media_item_id"`
	MediaType             string    `json:"media_type"`
	Title                 string    `json:"title"`
	SeriesTitle           string    `json:"series_title"`
	SeasonNumber          *int      `json:"season_number"`
	EpisodeNumber         *int      `json:"episode_number"`
	UserID                int       `json:"user_id"`
	UserName              string    `json:"user_name"`
	ProfileID             string    `json:"profile_id"`
	ProfileName           string    `json:"profile_name"`
	ClientName            string    `json:"client_name"`
	DevicePlatform        string    `json:"device_platform"`
	DeviceModel           string    `json:"device_model"`
	PlayMethod            string    `json:"play_method"` // the evidence plan's route; empty when unknown
	AdaptationReasons     []string  `json:"adaptation_reasons"`
	EndReason             string    `json:"end_reason"`
	PlayedMs              int64     `json:"played_ms"`
	StallTotalMs          int64     `json:"stall_total_ms"`
	StallCount            int64     `json:"stall_count"`
	FailureClassification *string   `json:"failure_classification"`
}

// AdminInsightsProblemRefusal is one refusal group: the same viewer, title,
// reason and client, with how often and when last.
type AdminInsightsProblemRefusal struct {
	Reason         string
	Kind           string
	Count          int64
	LastAt         time.Time
	MediaItemID    string
	MediaType      string
	Title          string
	UserID         int
	UserName       string
	ProfileID      string
	ProfileName    string
	ClientName     string
	DevicePlatform string
	DeviceModel    string
}

// AdminInsightsNotSupportedReason is a not-supported refusal reason with how
// often it happened and which clients it hit.
type AdminInsightsNotSupportedReason struct {
	Reason  string
	Count   int64
	Clients []string
}

// AdminInsightsProblems is the payload for GET /api/v2/admin/insights/problems.
type AdminInsightsProblems struct {
	From                time.Time
	To                  time.Time
	TZ                  string
	Coverage            AdminInsightsProblemsCoverage
	Totals              AdminInsightsProblemsTotals
	NotSupportedReasons []AdminInsightsNotSupportedReason
	GroupBy             string
	Groups              []AdminInsightsProblemsGroup
	GroupsTruncated     bool
	Problems            []AdminInsightsProblemSession
	ProblemsTruncated   bool
	Refusals            []AdminInsightsProblemRefusal
	RefusalsTruncated   bool
}

// insightsProblemsFiltered reports whether a read narrows to a client,
// platform, device, play method or adaptation reason; such reads skip the cache.
func insightsProblemsFiltered(q AdminInsightsProblemsQuery) bool {
	return strings.TrimSpace(q.ClientName) != "" || strings.TrimSpace(q.DevicePlatform) != "" ||
		strings.TrimSpace(q.DeviceModel) != "" || strings.TrimSpace(q.PlayMethod) != "" || strings.TrimSpace(q.AdaptationReason) != ""
}

func normalizeInsightsProblemsGroupBy(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", InsightsProblemsGroupClient:
		return InsightsProblemsGroupClient, nil
	case InsightsProblemsGroupPlatform, InsightsProblemsGroupDevice, InsightsProblemsGroupPlayMethod, InsightsProblemsGroupAdaptationReason:
		return v, nil
	default:
		return "", fmt.Errorf("%w: unsupported group_by %q", ErrInvalidInsightsQuery, raw)
	}
}

func queryAdminInsightsProblems(ctx context.Context, pool *pgxpool.Pool, q AdminInsightsProblemsQuery) (*AdminInsightsProblems, error) {
	if pool == nil {
		return nil, ErrAdminDashboardUnavailable
	}
	if err := validateInsightsScope(q.AdminInsightsWindowQuery); err != nil {
		return nil, err
	}
	groupBy, err := normalizeInsightsProblemsGroupBy(q.GroupBy)
	if err != nil {
		return nil, err
	}
	q.ClientName, q.DevicePlatform, q.DeviceModel = strings.TrimSpace(q.ClientName), strings.TrimSpace(q.DevicePlatform), strings.TrimSpace(q.DeviceModel)
	q.PlayMethod, q.AdaptationReason = strings.ToLower(strings.TrimSpace(q.PlayMethod)), strings.TrimSpace(q.AdaptationReason)

	ctx, tx, done, err := beginAdminHistoryRead(ctx, pool, insightsReadWorkMem)
	if err != nil {
		return nil, fmt.Errorf("beginning insights problems read: %w", err)
	}
	defer done()

	// One read for what the window and the coverage need: the oldest session, plan
	// row and refusal, and the database clock.
	var oldestHist, oldestPlan, oldestRefusal *time.Time
	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT
			(SELECT MIN(started_at) FROM admin_playback_history),
			(SELECT MIN(created_at) FROM playback_plan_outcomes),
			(SELECT MIN(refused_at) FROM playback_start_refusals WHERE refused_at >= now() - make_interval(days => $1)),
			now()`, insightsRefusalRetentionDays).Scan(&oldestHist, &oldestPlan, &oldestRefusal, &dbNow); err != nil {
		return nil, fmt.Errorf("querying insights problems bounds: %w", err)
	}
	dbNow = dbNow.UTC()
	win, err := resolveInsightsWindow(dbNow, q.Range, q.FromDate, q.ToDate, q.TZ)
	if err != nil {
		return nil, err
	}
	// An all-time read starts at the oldest thing it counts: the oldest session,
	// or an older refusal when refusals are in the read.
	earliest := normalizeTimePtrUTC(oldestHist)
	if q.PlayMethod == "" && q.AdaptationReason == "" {
		earliest = earlierTimePtr(earliest, normalizeTimePtrUTC(oldestRefusal))
	}
	resolveAllTimeBounds(&win, earliest)

	out := &AdminInsightsProblems{
		From: win.From, To: win.To, TZ: win.TZ, GroupBy: groupBy,
		Coverage:            AdminInsightsProblemsCoverage{RefusalsSince: dbNow.AddDate(0, 0, -insightsRefusalRetentionDays)},
		NotSupportedReasons: make([]AdminInsightsNotSupportedReason, 0),
		Groups:              make([]AdminInsightsProblemsGroup, 0),
		Problems:            make([]AdminInsightsProblemSession, 0),
		Refusals:            make([]AdminInsightsProblemRefusal, 0),
	}
	out.Coverage.ReportsSince = normalizeTimePtrUTC(oldestPlan)

	if err := queryInsightsProblemSessions(ctx, tx, win, q, groupBy, out); err != nil {
		return nil, err
	}
	if err := queryInsightsProblemRefusals(ctx, tx, win, q, groupBy, out); err != nil {
		return nil, err
	}
	// Both reads fill the groups, whatever the filters; the cap applies once, here.
	out.GroupsTruncated = len(out.Groups) > insightsProblemsMaxGroups
	out.Groups = out.Groups[:min(len(out.Groups), insightsProblemsMaxGroups)]
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing insights problems read: %w", err)
	}
	out.Totals.Problems = out.Totals.FailedStarts + out.Totals.HeavyBuffering + out.Totals.RefusedStarts.Fault
	return out, nil
}

// The rows of the session statement: a totals row, group rows and one row per
// listed session, told apart by the first column.
const (
	insightsProblemsRowTotals  = "totals"
	insightsProblemsRowGroup   = "group"
	insightsProblemsRowProblem = "problem"
)

// insightsProblemsSessionsTemplate is the session classification. {JOINS} and
// {WHERE} select the window's closed sessions, {PLAN_MATCH} is the plan-level
// filter, {HEAVY} the heavy-buffering rule and {GROUP_KEYS} the group keys a
// plan belongs to.
//
//   - sess: closed sessions in the window (a non-empty end reason) that pass
//     the history filters.
//   - pl: one row per plan of each session; a session no client reported on
//     keeps one row with NULL plan columns. A plan with a conflicting route has
//     none: its method and reasons are unknown.
//   - ses: the session's classification. Started: a picture, or measured play.
//     Failed start: reported without play, and a failed plan or an aborted session.
//     Ended before picture: not started, no failure, and a report. Otherwise no data.
//   - pf: each plan's filter match, heavy-buffering flag and group keys.
//   - mem: each session's flags per group key; cnt: those flags as counted
//     facts; fl: the same per session, so a session in two groups counts once
//     in the totals and the list.
const insightsProblemsSessionsTemplate = `
WITH sess AS (
	SELECT h.session_id, h.started_at, h.ended_at, h.end_reason, h.user_id, h.profile_id,
		COALESCE(NULLIF(h.profile_name, ''), h.profile_id) AS profile_name, h.media_item_id,
		NULLIF(BTRIM(h.client_name), '') AS client_name, NULLIF(BTRIM(h.device_platform), '') AS device_platform,
		COALESCE(NULLIF(BTRIM(h.client_name), ''), 'Unknown') AS client_key,
		COALESCE(NULLIF(BTRIM(h.device_platform), ''), 'Unknown') AS platform_key,
		(h.measured AND h.played_seconds > 0) AS measured_play
	FROM admin_playback_history h {JOINS}
	WHERE {WHERE}
),
pl AS (
	SELECT s.session_id, p.plan_id, p.first_frame, p.failed, p.failure_classification,
		p.summaries, p.unverified_summaries, p.played_ms, p.stall_count, p.stall_total_ms, p.created_at,
		NULLIF(BTRIM(p.device_model), '') AS device_model,
		CASE WHEN NOT p.route_conflict THEN p.play_method END AS r_method,
		CASE WHEN NOT p.route_conflict AND p.play_method IS NOT NULL THEN COALESCE(p.adaptation_reasons, '{}') END AS r_reasons
	FROM sess s LEFT JOIN playback_plan_outcomes p ON p.session_id = s.session_id
),
ag AS (
	SELECT session_id,
		COALESCE(bool_or(first_frame), FALSE) AS first_frame,
		COALESCE(bool_or(failed), FALSE) AS failed,
		COALESCE(bool_or(played_ms > 0), FALSE) AS played,
		COALESCE(bool_or(first_frame OR failed OR summaries > 0 OR unverified_summaries > 0), FALSE) AS reported,
		COALESCE(bool_or(unverified_summaries > 0), FALSE) AS unverified,
		min(device_model) AS device_model
	FROM pl GROUP BY session_id
),
ses AS (
	SELECT s.*, ag.first_frame, ag.failed, ag.reported, ag.unverified, ag.device_model,
		CASE WHEN ag.first_frame OR s.measured_play OR ag.played THEN 'started'
			WHEN ag.failed OR (ag.reported AND s.end_reason = 'aborted') THEN 'failed_start'
			WHEN ag.reported THEN 'ended_before_picture'
			ELSE 'no_data' END AS kind
	FROM sess s JOIN ag USING (session_id)
),
pf AS (
	SELECT pl.session_id, pl.failed, pl.failure_classification, pl.played_ms, pl.stall_count, pl.stall_total_ms,
		pl.created_at, pl.r_method, pl.r_reasons,
		COALESCE({PLAN_MATCH}, FALSE) AS pm,
		COALESCE({HEAVY}, FALSE) AS heavy,
		{GROUP_KEYS} AS gkeys
	FROM pl JOIN ses USING (session_id)
),
mem AS (
	SELECT pf.session_id, k.gkey,
		bool_or(pf.pm) AS m_any,
		COALESCE(bool_or(pf.pm AND pf.failed), FALSE) AS m_failed,
		bool_or(pf.pm AND pf.heavy) AS m_heavy
	FROM pf, unnest(pf.gkeys) AS k(gkey)
	GROUP BY pf.session_id, k.gkey
),
cnt AS (
	SELECT m.session_id, m.gkey, m.m_any AS in_scope,
		(ses.kind = 'failed_start' AND CASE WHEN ses.failed THEN m.m_failed ELSE m.m_any END) AS c_failed,
		m.m_heavy AS c_heavy,
		(ses.kind = 'ended_before_picture' AND m.m_any) AS c_ebp,
		(ses.first_frame AND m.m_any) AS c_pictured,
		(ses.reported AND m.m_any) AS c_reported,
		(ses.unverified AND m.m_any) AS c_unverified
	FROM mem m JOIN ses USING (session_id)
),
fl AS (
	SELECT session_id,
		bool_or(c_failed) AS c_failed, bool_or(c_heavy) AS c_heavy, bool_or(c_ebp) AS c_ebp,
		bool_or(c_pictured) AS c_pictured, bool_or(c_reported) AS c_reported, bool_or(c_unverified) AS c_unverified
	FROM cnt WHERE in_scope GROUP BY session_id
),
top AS (
	SELECT ses.*, fl.c_failed, fl.c_heavy, fl.c_ebp
	FROM fl JOIN ses USING (session_id)
	WHERE fl.c_failed OR fl.c_heavy OR fl.c_ebp
	ORDER BY ses.started_at DESC, ses.session_id DESC
	LIMIT {MAX_PROBLEMS}
),
ev AS (
	-- The plan that carries a listed session's evidence: one that matches the
	-- filters, then the heavy one, the failed one, the most stalled, the latest.
	SELECT DISTINCT ON (pf.session_id) pf.session_id, pf.r_method, pf.r_reasons, pf.failed,
		pf.failure_classification, pf.played_ms, pf.stall_count, pf.stall_total_ms
	FROM pf JOIN top USING (session_id)
	ORDER BY pf.session_id, pf.pm DESC, pf.heavy DESC, COALESCE(pf.failed, FALSE) DESC,
		pf.stall_total_ms DESC NULLS LAST, pf.created_at DESC NULLS LAST
),
grp AS (
	SELECT gkey,
		count(*)::bigint AS sessions, count(*) FILTER (WHERE c_pictured)::bigint AS pictured,
		count(*) FILTER (WHERE c_unverified)::bigint AS unverified, count(*) FILTER (WHERE c_failed)::bigint AS failed,
		count(*) FILTER (WHERE c_heavy)::bigint AS heavy, count(*) FILTER (WHERE c_ebp)::bigint AS ebp
	FROM cnt WHERE in_scope GROUP BY gkey
	ORDER BY sessions DESC, gkey
	LIMIT {MAX_GROUPS}
)
SELECT '` + insightsProblemsRowTotals + `' AS rk, ''::text AS gkey,
	count(*)::bigint AS c1, count(*) FILTER (WHERE c_reported)::bigint AS c2, count(*) FILTER (WHERE c_pictured)::bigint AS c3,
	count(*) FILTER (WHERE c_unverified)::bigint AS c4, count(*) FILTER (WHERE c_failed)::bigint AS c5,
	count(*) FILTER (WHERE c_heavy)::bigint AS c6, count(*) FILTER (WHERE c_ebp)::bigint AS c7,
	0::bigint AS ord, NULL::jsonb AS doc
FROM fl
UNION ALL
SELECT '` + insightsProblemsRowGroup + `', gkey, sessions, 0, pictured, unverified, failed, heavy, ebp,
	row_number() OVER (ORDER BY sessions DESC, gkey)::bigint, NULL::jsonb
FROM grp
UNION ALL
SELECT '` + insightsProblemsRowProblem + `', '', 0, 0, 0, 0, 0, 0, 0,
	row_number() OVER (ORDER BY t.started_at DESC, t.session_id DESC)::bigint,
	jsonb_build_object(
		'kind', CASE WHEN t.c_failed THEN '` + InsightsProblemKindFailedStart + `' WHEN t.c_heavy THEN '` + InsightsProblemKindHeavyBuffering + `' ELSE '` + InsightsProblemKindEndedBeforePicture + `' END,
		'session_id', t.session_id, 'started_at', t.started_at, 'ended_at', t.ended_at,
		'media_item_id', t.media_item_id,
		'media_type', COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, ''),
		'title', COALESCE(ep.title, mi.title, ''), 'series_title', COALESCE(sm.title, ''),
		'season_number', ep.season_number, 'episode_number', ep.episode_number,
		'user_id', t.user_id, 'user_name', COALESCE(u.username, ''),
		'profile_id', t.profile_id, 'profile_name', t.profile_name,
		'client_name', COALESCE(t.client_name, ''), 'device_platform', COALESCE(t.device_platform, ''),
		'device_model', COALESCE(t.device_model, ''),
		'play_method', COALESCE(ev.r_method, ''), 'adaptation_reasons', to_jsonb(COALESCE(ev.r_reasons, '{}'::text[])),
		'end_reason', t.end_reason,
		'played_ms', COALESCE(ev.played_ms, 0), 'stall_total_ms', COALESCE(ev.stall_total_ms, 0),
		'stall_count', COALESCE(ev.stall_count, 0),
		'failure_classification', CASE WHEN ev.failed THEN ev.failure_classification END)
FROM top t
LEFT JOIN ev USING (session_id)
LEFT JOIN users u ON u.id = t.user_id
LEFT JOIN media_items mi ON mi.content_id = t.media_item_id
LEFT JOIN episodes ep ON ep.content_id = t.media_item_id
LEFT JOIN media_items sm ON sm.content_id = ep.series_id
`

// insightsProblemsGroupKeysSQL is the group keys a plan belongs to, as a text
// array. A session counts under every key one of its plans has, so method and
// reason groups can add up to more than the total.
func insightsProblemsGroupKeysSQL(groupBy string) string {
	switch groupBy {
	case InsightsProblemsGroupPlatform:
		return `ARRAY[ses.platform_key]`
	case InsightsProblemsGroupDevice:
		return `ARRAY[COALESCE(ses.device_model, 'Unknown')]`
	case InsightsProblemsGroupPlayMethod:
		return `ARRAY[COALESCE(pl.r_method, 'unknown')]`
	case InsightsProblemsGroupAdaptationReason:
		return `CASE WHEN pl.r_reasons IS NULL THEN ARRAY['unknown'] WHEN cardinality(pl.r_reasons) = 0 THEN ARRAY['none'] ELSE pl.r_reasons END`
	default:
		return `ARRAY[ses.client_key]`
	}
}

// insightsProblemsHeavySQL is the heavy-buffering rule for one plan of a
// started session, over the plan's totals in the session.
var insightsProblemsHeavySQL = fmt.Sprintf(
	`ses.kind = 'started' AND pl.played_ms >= %d AND pl.stall_total_ms >= %d AND pl.stall_count >= %d
		AND pl.stall_total_ms * 100 >= %d * (pl.played_ms + pl.stall_total_ms)`,
	insightsHeavyMinPlayedMs, insightsHeavyMinStallMs, insightsHeavyMinStalls, insightsHeavyMinStallPercent)

func insightsProblemsSessionsSQL(win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string) (string, []any) {
	whereSQL, args := buildInsightsHistoryWhere(win, q.LibraryID, q.UserID, q.ProfileID)
	conds := []string{whereSQL, `h.end_reason IS NOT NULL AND h.end_reason <> ''`}
	arg := func(v any) int {
		args = append(args, v)
		return len(args)
	}
	if q.ClientName != "" {
		conds = append(conds, fmt.Sprintf(`COALESCE(NULLIF(BTRIM(h.client_name), ''), 'Unknown') = $%d`, arg(q.ClientName)))
	}
	if q.DevicePlatform != "" {
		conds = append(conds, fmt.Sprintf(`COALESCE(NULLIF(BTRIM(h.device_platform), ''), 'Unknown') = $%d`, arg(q.DevicePlatform)))
	}
	var planMatch []string
	if q.DeviceModel != "" {
		planMatch = append(planMatch, fmt.Sprintf(`COALESCE(ses.device_model, 'Unknown') = $%d`, arg(q.DeviceModel)))
	}
	if q.PlayMethod != "" {
		planMatch = append(planMatch, fmt.Sprintf(`pl.r_method = $%d`, arg(q.PlayMethod)))
	}
	if q.AdaptationReason != "" {
		planMatch = append(planMatch, fmt.Sprintf(`$%d = ANY(pl.r_reasons)`, arg(q.AdaptationReason)))
	}
	if len(planMatch) == 0 {
		planMatch = []string{"TRUE"}
	}
	query := strings.NewReplacer(
		"{JOINS}", insightsLibraryJoinSQL(q.LibraryID),
		"{WHERE}", strings.Join(conds, " AND "),
		"{PLAN_MATCH}", strings.Join(planMatch, " AND "),
		"{HEAVY}", insightsProblemsHeavySQL,
		"{GROUP_KEYS}", insightsProblemsGroupKeysSQL(groupBy),
		// One more than each cap, to tell a full list from a cut one.
		"{MAX_PROBLEMS}", strconv.Itoa(insightsProblemsMaxProblems+1),
		"{MAX_GROUPS}", strconv.Itoa(insightsProblemsMaxGroups+1),
	).Replace(insightsProblemsSessionsTemplate)
	return query, args
}

// insightsProblemsRow is a row of the session statement with its position.
type insightsProblemsRow[T any] struct {
	ord int64
	row T
}

func queryInsightsProblemSessions(ctx context.Context, tx pgx.Tx, win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, out *AdminInsightsProblems) error {
	query, args := insightsProblemsSessionsSQL(win, q, groupBy)
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying insights problems sessions: %w", err)
	}
	defer rows.Close()
	var groups []insightsProblemsRow[AdminInsightsProblemsGroup]
	var problems []insightsProblemsRow[AdminInsightsProblemSession]
	for rows.Next() {
		var rk, gkey string
		var c1, c2, c3, c4, c5, c6, c7, ord int64
		var doc []byte
		if err := rows.Scan(&rk, &gkey, &c1, &c2, &c3, &c4, &c5, &c6, &c7, &ord, &doc); err != nil {
			return fmt.Errorf("scanning insights problems sessions: %w", err)
		}
		switch rk {
		case insightsProblemsRowTotals:
			out.Coverage.Sessions, out.Coverage.ReportingSessions, out.Coverage.PicturedSessions = c1, c2, c3
			out.Coverage.UnreportedSessions = c1 - c2
			out.Coverage.UnverifiedWebSessions = c4
			out.Totals.FailedStarts, out.Totals.HeavyBuffering, out.Totals.EndedBeforePicture = c5, c6, c7
		case insightsProblemsRowGroup:
			groups = append(groups, insightsProblemsRow[AdminInsightsProblemsGroup]{ord, AdminInsightsProblemsGroup{
				Key: gkey, Sessions: c1, PicturedSessions: c3, UnverifiedWebSessions: c4,
				FailedStarts: c5, HeavyBuffering: c6, EndedBeforePicture: c7,
			}})
		case insightsProblemsRowProblem:
			var d AdminInsightsProblemSession
			if err := json.Unmarshal(doc, &d); err != nil {
				return fmt.Errorf("decoding insights problems session: %w", err)
			}
			problems = append(problems, insightsProblemsRow[AdminInsightsProblemSession]{ord, d})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortFunc(groups, func(a, b insightsProblemsRow[AdminInsightsProblemsGroup]) int { return cmp.Compare(a.ord, b.ord) })
	slices.SortFunc(problems, func(a, b insightsProblemsRow[AdminInsightsProblemSession]) int { return cmp.Compare(a.ord, b.ord) })
	for _, g := range groups {
		out.Groups = append(out.Groups, g.row)
	}
	out.ProblemsTruncated = len(problems) > insightsProblemsMaxProblems
	problems = problems[:min(len(problems), insightsProblemsMaxProblems)]
	for _, p := range problems {
		out.Problems = append(out.Problems, p.row)
	}
	return nil
}

// insightsRefusalKeySQL is the group key of a refusal for the groupings that
// refusals have a column for; the method and reason groupings show none.
func insightsRefusalKeySQL(groupBy string) string {
	switch groupBy {
	case InsightsProblemsGroupClient:
		return `COALESCE(NULLIF(BTRIM(r.client_name), ''), 'Unknown')`
	case InsightsProblemsGroupPlatform:
		return `COALESCE(NULLIF(BTRIM(r.device_platform), ''), 'Unknown')`
	case InsightsProblemsGroupDevice:
		return `COALESCE(NULLIF(BTRIM(r.device_model), ''), 'Unknown')`
	default:
		return `''`
	}
}

// A disabled 4K encode and a missing alternate share a terminal reason.
const insightsRefusalKindSQL = `CASE
    WHEN (r.reason = 'no_alternate_version' AND r.settings_dependent) OR r.reason = ANY($1::text[]) THEN 'policy'
    WHEN r.reason = ANY($2::text[]) THEN 'not_supported'
    ELSE 'fault' END`

// insightsRefusalsScope returns the FROM tail and WHERE of the refusal reads.
// Refusals match the account, profile, library, client, platform and device
// filters on their own columns; a method or reason filter leaves them out,
// since no plan ran. $1 and $2 are the policy and not-supported reasons.
func insightsRefusalsScope(win resolvedInsightsWindow, q AdminInsightsProblemsQuery) (from, where string, args []any, none bool) {
	if q.PlayMethod != "" || q.AdaptationReason != "" {
		return "", "", nil, true
	}
	args = []any{insightsPolicyRefusals, insightsNotSupportedRefusals}
	arg := func(v any) int {
		args = append(args, v)
		return len(args)
	}
	conds := []string{fmt.Sprintf(`r.refused_at >= now() - make_interval(days => $%d)`, arg(insightsRefusalRetentionDays))}
	if !win.AllTime {
		conds = append(conds, fmt.Sprintf(`r.refused_at >= $%d`, arg(win.From)))
	}
	conds = append(conds, fmt.Sprintf(`r.refused_at < $%d`, arg(win.To)))
	if q.UserID > 0 {
		conds = append(conds, fmt.Sprintf(`r.user_id = $%d`, arg(q.UserID)))
	}
	if q.ProfileID != "" {
		conds = append(conds, fmt.Sprintf(`r.profile_id = $%d`, arg(q.ProfileID)))
	}
	if q.ClientName != "" {
		conds = append(conds, fmt.Sprintf(`COALESCE(NULLIF(BTRIM(r.client_name), ''), 'Unknown') = $%d`, arg(q.ClientName)))
	}
	if q.DevicePlatform != "" {
		conds = append(conds, fmt.Sprintf(`COALESCE(NULLIF(BTRIM(r.device_platform), ''), 'Unknown') = $%d`, arg(q.DevicePlatform)))
	}
	if q.DeviceModel != "" {
		conds = append(conds, fmt.Sprintf(`COALESCE(NULLIF(BTRIM(r.device_model), ''), 'Unknown') = $%d`, arg(q.DeviceModel)))
	}
	if q.LibraryID > 0 {
		from = ` LEFT JOIN media_files mf ON mf.id = r.media_file_id LEFT JOIN episodes ep ON ep.content_id = r.media_item_id`
		conds = append(conds, fmt.Sprintf(`%s = $%d`,
			insightsLibraryAttributionSQL("mf.media_folder_id", "mf.id", "COALESCE(ep.series_id, r.media_item_id)"), arg(q.LibraryID)))
	}
	return from, strings.Join(conds, " AND "), args, false
}

func queryInsightsProblemRefusals(ctx context.Context, tx pgx.Tx, win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, out *AdminInsightsProblems) error {
	from, where, args, none := insightsRefusalsScope(win, q)
	if none {
		return nil
	}

	// Counts by kind and group key: the totals, and the fault count of each
	// group row.
	rows, err := tx.Query(ctx, `SELECT `+insightsRefusalKindSQL+` AS kind, `+insightsRefusalKeySQL(groupBy)+` AS gkey, count(*)::bigint
		FROM playback_start_refusals r`+from+` WHERE `+where+` GROUP BY 1, 2`, args...)
	if err != nil {
		return fmt.Errorf("querying insights problems refusals: %w", err)
	}
	faults := map[string]int64{}
	for rows.Next() {
		var kind, gkey string
		var n int64
		if err := rows.Scan(&kind, &gkey, &n); err != nil {
			rows.Close()
			return fmt.Errorf("scanning insights problems refusals: %w", err)
		}
		switch kind {
		case InsightsRefusalKindFault:
			out.Totals.RefusedStarts.Fault += n
			faults[gkey] += n
		case InsightsRefusalKindNotSupported:
			out.Totals.RefusedStarts.NotSupported += n
		case InsightsRefusalKindPolicy:
			out.Totals.RefusedStarts.Policy += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if out.Totals.RefusedStarts == (AdminInsightsProblemsRefusals{}) {
		return nil
	}
	mergeInsightsRefusalFaults(out, faults, groupBy)

	if out.Totals.RefusedStarts.NotSupported > 0 {
		if err := queryInsightsNotSupportedReasons(ctx, tx, from, where, args, out); err != nil {
			return err
		}
	}
	return queryInsightsRefusalList(ctx, tx, from, where, args, out)
}

// mergeInsightsRefusalFaults adds each key's refused-start faults to its
// group, adding a group for a key with refusals and no counted session, and
// sorts the groups by sessions. Method and reason groups show none.
func mergeInsightsRefusalFaults(out *AdminInsightsProblems, faults map[string]int64, groupBy string) {
	if groupBy == InsightsProblemsGroupPlayMethod || groupBy == InsightsProblemsGroupAdaptationReason {
		return
	}
	seen := make(map[string]bool, len(out.Groups))
	for i := range out.Groups {
		seen[out.Groups[i].Key] = true
		out.Groups[i].RefusedStarts = faults[out.Groups[i].Key]
	}
	for key, n := range faults {
		if !seen[key] {
			out.Groups = append(out.Groups, AdminInsightsProblemsGroup{Key: key, RefusedStarts: n})
		}
	}
	slices.SortFunc(out.Groups, func(a, b AdminInsightsProblemsGroup) int {
		return cmp.Or(cmp.Compare(b.Sessions, a.Sessions), cmp.Compare(a.Key, b.Key))
	})
}

func queryInsightsNotSupportedReasons(ctx context.Context, tx pgx.Tx, from, where string, args []any, out *AdminInsightsProblems) error {
	rows, err := tx.Query(ctx, `SELECT reason, count(*)::bigint,
			(array_agg(DISTINCT client ORDER BY client))[1:`+strconv.Itoa(insightsProblemsMaxClients)+`]
		FROM (
			SELECT r.reason, COALESCE(NULLIF(BTRIM(r.client_name), ''), 'Unknown') AS client, `+insightsRefusalKindSQL+` AS kind
			FROM playback_start_refusals r`+from+` WHERE `+where+`
		) k
		WHERE kind = 'not_supported'
		GROUP BY reason
		ORDER BY count(*) DESC, reason`, args...)
	if err != nil {
		return fmt.Errorf("querying insights problems not-supported reasons: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r AdminInsightsNotSupportedReason
		if err := rows.Scan(&r.Reason, &r.Count, &r.Clients); err != nil {
			return fmt.Errorf("scanning insights problems not-supported reasons: %w", err)
		}
		out.NotSupportedReasons = append(out.NotSupportedReasons, r)
	}
	return rows.Err()
}

// queryInsightsRefusalList reads the newest refusal groups: the same viewer,
// profile, title, reason and client, so a client retrying a refused start with
// new attempts shows once, with a count.
func queryInsightsRefusalList(ctx context.Context, tx pgx.Tx, from, where string, args []any, out *AdminInsightsProblems) error {
	rows, err := tx.Query(ctx, `
		WITH g AS (
			SELECT r.user_id, r.profile_id, r.media_item_id, r.reason, `+insightsRefusalKindSQL+` AS kind,
				COALESCE(NULLIF(BTRIM(r.client_name), ''), '') AS client_name,
				COALESCE(NULLIF(BTRIM(r.device_platform), ''), '') AS device_platform,
				COALESCE(NULLIF(BTRIM(r.device_model), ''), '') AS device_model,
				count(*)::bigint AS n, max(r.refused_at) AS last_at
			FROM playback_start_refusals r`+from+` WHERE `+where+`
			GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
			ORDER BY last_at DESC, user_id, profile_id, media_item_id, reason, kind, client_name, device_platform, device_model
			LIMIT `+strconv.Itoa(insightsProblemsMaxRefusals+1)+`
		)
		SELECT g.reason, g.kind, g.n, g.last_at, g.media_item_id,
			COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, ''),
			COALESCE(ep.title, mi.title, ''),
			g.user_id, COALESCE(u.username, ''), g.profile_id, COALESCE(pn.profile_name, g.profile_id),
			g.client_name, g.device_platform, g.device_model
		FROM g
		LEFT JOIN users u ON u.id = g.user_id
		LEFT JOIN LATERAL (`+insightsProfileNameSQL("g")+`) pn ON TRUE
		LEFT JOIN media_items mi ON mi.content_id = g.media_item_id
		LEFT JOIN episodes ep ON ep.content_id = g.media_item_id
		ORDER BY g.last_at DESC, g.user_id, g.profile_id, g.media_item_id, g.reason, g.kind, g.client_name, g.device_platform, g.device_model`, args...)
	if err != nil {
		return fmt.Errorf("querying insights problems refusal list: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r AdminInsightsProblemRefusal
		if err := rows.Scan(&r.Reason, &r.Kind, &r.Count, &r.LastAt, &r.MediaItemID, &r.MediaType, &r.Title,
			&r.UserID, &r.UserName, &r.ProfileID, &r.ProfileName, &r.ClientName, &r.DevicePlatform, &r.DeviceModel); err != nil {
			return fmt.Errorf("scanning insights problems refusal list: %w", err)
		}
		r.LastAt = r.LastAt.UTC()
		out.Refusals = append(out.Refusals, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(out.Refusals) > insightsProblemsMaxRefusals {
		out.Refusals, out.RefusalsTruncated = out.Refusals[:insightsProblemsMaxRefusals], true
	}
	return nil
}

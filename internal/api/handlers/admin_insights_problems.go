package handlers

import (
	"context"
	"fmt"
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
	Key                   string `json:"key"`
	Sessions              int64  `json:"sessions"`
	PicturedSessions      int64  `json:"pictured_sessions"`
	FailedStarts          int64  `json:"failed_starts"`
	EndedBeforePicture    int64  `json:"ended_before_picture"`
	HeavyBuffering        int64  `json:"heavy_buffering"`
	UnverifiedWebSessions int64  `json:"unverified_web_sessions"`
	RefusedStarts         int64  `json:"refused_starts"`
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
	Reason         string    `json:"reason"`
	Kind           string    `json:"kind"`
	Count          int64     `json:"count"`
	LastAt         time.Time `json:"last_at"`
	MediaItemID    string    `json:"media_item_id"`
	MediaType      string    `json:"media_type"`
	Title          string    `json:"title"`
	UserID         int       `json:"user_id"`
	UserName       string    `json:"user_name"`
	ProfileID      string    `json:"profile_id"`
	ProfileName    string    `json:"profile_name"`
	ClientName     string    `json:"client_name"`
	DevicePlatform string    `json:"device_platform"`
	DeviceModel    string    `json:"device_model"`
}

// AdminInsightsNotSupportedReason is a not-supported refusal reason with how
// often it happened and which clients it hit.
type AdminInsightsNotSupportedReason struct {
	Reason  string   `json:"reason"`
	Count   int64    `json:"count"`
	Clients []string `json:"clients"`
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

// Classify each session over all its plans before applying the method and
// reason filters. A picture on a later plan rules out a failed start even
// when the filter selects the earlier failed plan. Only matching plans can
// contribute a failure or heavy buffering to their group.
//
// Inline routes so the detail lookup can use the (session_id, plan_id)
// index for just the newest problems. Keep titles and viewer details out
// of the window and group aggregates.
const insightsProblemsSessionsTemplate = `
WITH routes AS NOT MATERIALIZED (
	SELECT p.*,
		CASE WHEN NOT p.route_conflict THEN p.play_method END AS method,
		CASE WHEN NOT p.route_conflict AND p.play_method IS NOT NULL THEN COALESCE(p.adaptation_reasons, '{}') END AS reasons,
		({HEAVY}) AS heavy
	FROM playback_plan_outcomes p
),
plans AS (
	SELECT h.session_id, h.started_at, h.end_reason, h.client_name, h.device_platform,
		r.method, r.reasons, r.failed, r.heavy,
		min(NULLIF(BTRIM(r.device_model), '')) OVER session AS device_model,
		bool_or(r.first_frame) OVER session AS pictured,
		(h.measured AND h.played_seconds > 0) OR
			COALESCE(bool_or(r.first_frame OR r.played_ms > 0) OVER session, FALSE) AS started,
		bool_or(r.failed) OVER session AS any_failed,
		bool_or(r.first_frame OR r.failed OR r.summaries > 0 OR r.unverified_summaries > 0) OVER session AS reported,
		bool_or(r.unverified_summaries > 0) OVER session AS unverified
	FROM admin_playback_history h {JOINS}
	LEFT JOIN routes r ON r.session_id = h.session_id
	WHERE {WHERE}
	WINDOW session AS (PARTITION BY h.session_id)
),
matched AS (
	SELECT *, {GROUP_KEY} AS group_key
	FROM plans
	WHERE {DEVICE_MATCH} AND {PLAN_MATCH}
),
members AS (
	SELECT session_id, group_key, max(started_at) AS started_at, min(device_model) AS device_model,
		bool_or(NOT started AND CASE WHEN any_failed THEN failed ELSE reported AND end_reason = 'aborted' END) AS failed_start,
		bool_or(started AND heavy) AS heavy_buffering,
		bool_or(NOT started AND reported AND NOT any_failed AND end_reason <> 'aborted') AS ended_before_picture,
		bool_or(pictured) AS pictured, bool_or(reported) AS reported, bool_or(unverified) AS unverified
	FROM matched
	GROUP BY session_id, group_key
),
sessions AS (
	{SESSIONS}
),
group_counts AS (
	SELECT group_key AS key, count(*) AS sessions,
		count(*) FILTER (WHERE pictured) AS pictured_sessions,
		count(*) FILTER (WHERE unverified) AS unverified_web_sessions,
		count(*) FILTER (WHERE failed_start) AS failed_starts,
		count(*) FILTER (WHERE heavy_buffering) AS heavy_buffering,
		count(*) FILTER (WHERE ended_before_picture) AS ended_before_picture
	FROM members
	GROUP BY group_key
	ORDER BY sessions DESC, key
	LIMIT {MAX_GROUPS}
),
recent AS (
	SELECT * FROM sessions
	WHERE failed_start OR heavy_buffering OR ended_before_picture
	ORDER BY started_at DESC, session_id DESC
	LIMIT {MAX_PROBLEMS}
),
details AS (
	SELECT CASE WHEN s.failed_start THEN 'failed_start' WHEN s.heavy_buffering THEN 'heavy_buffering'
			ELSE 'ended_before_picture' END AS kind,
		h.session_id, h.started_at, h.ended_at, h.media_item_id,
		COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, '') AS media_type,
		COALESCE(ep.title, mi.title, '') AS title, COALESCE(sm.title, '') AS series_title,
		ep.season_number, ep.episode_number, h.user_id, COALESCE(u.username, '') AS user_name,
		h.profile_id, {HISTORY_PROFILE_NAME} AS profile_name,
		BTRIM(h.client_name) AS client_name, BTRIM(h.device_platform) AS device_platform, s.device_model,
		ev.method AS play_method, COALESCE(ev.reasons, '{}') AS adaptation_reasons, h.end_reason,
		ev.played_ms, ev.stall_total_ms, ev.stall_count,
		CASE WHEN ev.failed THEN ev.failure_classification END AS failure_classification
	FROM recent s
	JOIN admin_playback_history h USING (session_id)
	LEFT JOIN LATERAL (
		SELECT * FROM routes
		WHERE session_id = s.session_id AND {PLAN_MATCH}
		ORDER BY (s.heavy_buffering AND heavy) DESC, failed DESC, stall_total_ms DESC, created_at DESC, plan_id
		LIMIT 1
	) ev ON TRUE
	LEFT JOIN users u ON u.id = h.user_id
	{HISTORY_PROFILE_JOIN}
	LEFT JOIN media_items mi ON mi.content_id = h.media_item_id
	LEFT JOIN episodes ep ON ep.content_id = h.media_item_id
	LEFT JOIN media_items sm ON sm.content_id = ep.series_id
)
SELECT count(*), count(*) FILTER (WHERE reported), count(*) FILTER (WHERE pictured),
	count(*) FILTER (WHERE unverified), count(*) FILTER (WHERE failed_start),
	count(*) FILTER (WHERE heavy_buffering), count(*) FILTER (WHERE ended_before_picture),
	COALESCE((SELECT json_agg(g ORDER BY g.sessions DESC, g.key) FROM group_counts g), '[]'),
	COALESCE((SELECT json_agg(d ORDER BY d.started_at DESC, d.session_id DESC) FROM details d), '[]')
FROM sessions
`

// Only method and reason can put a session in several groups. Count those
// sessions once in the totals and the recent list.
const insightsDistinctSessionsSQL = `SELECT session_id, max(started_at) AS started_at, min(device_model) AS device_model,
		bool_or(failed_start) AS failed_start, bool_or(heavy_buffering) AS heavy_buffering,
		bool_or(ended_before_picture) AS ended_before_picture,
		bool_or(pictured) AS pictured, bool_or(reported) AS reported, bool_or(unverified) AS unverified
	FROM members GROUP BY session_id`

func insightsProblemsGroupKeySQL(groupBy string) string {
	switch groupBy {
	case InsightsProblemsGroupPlatform:
		return `COALESCE(NULLIF(BTRIM(device_platform), ''), 'Unknown')`
	case InsightsProblemsGroupDevice:
		return `COALESCE(device_model, 'Unknown')`
	case InsightsProblemsGroupPlayMethod:
		return `COALESCE(method, 'unknown')`
	case InsightsProblemsGroupAdaptationReason:
		return `unnest(CASE WHEN reasons IS NULL THEN ARRAY['unknown'] WHEN cardinality(reasons) = 0 THEN ARRAY['none'] ELSE reasons END)`
	default:
		return `COALESCE(NULLIF(BTRIM(client_name), ''), 'Unknown')`
	}
}

var insightsProblemsHeavySQL = fmt.Sprintf(
	`p.played_ms >= %d AND p.stall_total_ms >= %d AND p.stall_count >= %d
		AND p.stall_total_ms * 100 >= %d * (p.played_ms + p.stall_total_ms)`,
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
	const matchAll = "TRUE"
	deviceMatch := matchAll
	if q.DeviceModel != "" {
		deviceMatch = fmt.Sprintf(`COALESCE(device_model, 'Unknown') = $%d`, arg(q.DeviceModel))
	}
	planMatch := []string{matchAll}
	if q.PlayMethod != "" {
		planMatch = append(planMatch, fmt.Sprintf(`method = $%d`, arg(q.PlayMethod)))
	}
	if q.AdaptationReason != "" {
		planMatch = append(planMatch, fmt.Sprintf(`$%d = ANY(reasons)`, arg(q.AdaptationReason)))
	}
	sessions := "SELECT * FROM members"
	if groupBy == InsightsProblemsGroupPlayMethod || groupBy == InsightsProblemsGroupAdaptationReason {
		sessions = insightsDistinctSessionsSQL
	}
	query := strings.NewReplacer(
		"{JOINS}", insightsLibraryJoinSQL(q.LibraryID),
		"{WHERE}", strings.Join(conds, " AND "),
		"{DEVICE_MATCH}", deviceMatch,
		"{PLAN_MATCH}", strings.Join(planMatch, " AND "),
		"{HEAVY}", insightsProblemsHeavySQL,
		"{HISTORY_PROFILE_JOIN}", adminProfileJoinSQL("h", q.profilesOutsidePostgres),
		"{HISTORY_PROFILE_NAME}", adminHistoryProfileNameSQL,
		"{GROUP_KEY}", insightsProblemsGroupKeySQL(groupBy),
		"{SESSIONS}", sessions,
		"{MAX_PROBLEMS}", strconv.Itoa(insightsProblemsMaxProblems+1),
		"{MAX_GROUPS}", strconv.Itoa(insightsProblemsMaxGroups+1),
	).Replace(insightsProblemsSessionsTemplate)
	return query, args
}

func queryInsightsProblemSessions(ctx context.Context, tx pgx.Tx, win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, out *AdminInsightsProblems) error {
	query, args := insightsProblemsSessionsSQL(win, q, groupBy)
	c, totals := &out.Coverage, &out.Totals
	if err := tx.QueryRow(ctx, query, args...).Scan(
		&c.Sessions, &c.ReportingSessions, &c.PicturedSessions, &c.UnverifiedWebSessions,
		&totals.FailedStarts, &totals.HeavyBuffering, &totals.EndedBeforePicture,
		&out.Groups, &out.Problems,
	); err != nil {
		return fmt.Errorf("querying insights problems sessions: %w", err)
	}
	c.UnreportedSessions = c.Sessions - c.ReportingSessions
	out.ProblemsTruncated = len(out.Problems) > insightsProblemsMaxProblems
	out.Problems = out.Problems[:min(len(out.Problems), insightsProblemsMaxProblems)]
	return nil
}

// Group retries once, before deriving counts, unsupported reasons and the
// recent list. Only the recent groups need title and profile lookups.
const insightsRefusalsTemplate = `
WITH grouped AS (
	SELECT r.user_id, r.profile_id, r.media_item_id, r.reason,
		-- A disabled 4K encode and a missing alternate share a terminal reason.
		CASE WHEN (r.reason = 'no_alternate_version' AND r.settings_dependent) OR r.reason = ANY($1::text[]) THEN 'policy'
			WHEN r.reason = ANY($2::text[]) THEN 'not_supported' ELSE 'fault' END AS kind,
		COALESCE(BTRIM(r.client_name), '') AS client_name,
		COALESCE(BTRIM(r.device_platform), '') AS device_platform,
		COALESCE(BTRIM(r.device_model), '') AS device_model,
		count(*) AS count, max(r.refused_at) AS last_at
	FROM playback_start_refusals r {JOINS}
	WHERE {WHERE}
	GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
),
faults AS (
	SELECT {GROUP_KEY} AS key, sum(count) AS refused_starts
	FROM grouped WHERE kind = 'fault'
	GROUP BY 1
),
group_faults AS (
	-- Keep faults for all visible session groups first, then fill any
	-- remaining slots with keys that have only refused starts.
	SELECT * FROM faults WHERE key IS NOT NULL
	ORDER BY (key = ANY($3::text[])) DESC, key
	LIMIT {MAX_GROUPS}
),
unsupported AS (
	SELECT reason, sum(count) AS count,
		(array_agg(DISTINCT COALESCE(NULLIF(client_name, ''), 'Unknown') ORDER BY COALESCE(NULLIF(client_name, ''), 'Unknown')))[1:{MAX_CLIENTS}] AS clients
	FROM grouped WHERE kind = 'not_supported'
	GROUP BY reason
),
recent AS (
	SELECT * FROM grouped
	ORDER BY last_at DESC, user_id, profile_id, media_item_id, reason, kind, client_name, device_platform, device_model
	LIMIT {MAX_REFUSALS}
),
details AS (
	SELECT g.*, COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, '') AS media_type,
		COALESCE(ep.title, mi.title, '') AS title, COALESCE(u.username, '') AS user_name,
		{PROFILE_NAME} AS profile_name
	FROM recent g
	LEFT JOIN users u ON u.id = g.user_id
	{PROFILE_JOIN}
	LEFT JOIN media_items mi ON mi.content_id = g.media_item_id
	LEFT JOIN episodes ep ON ep.content_id = g.media_item_id
)
SELECT COALESCE(sum(count) FILTER (WHERE kind = 'fault'), 0)::bigint,
	COALESCE(sum(count) FILTER (WHERE kind = 'not_supported'), 0)::bigint,
	COALESCE(sum(count) FILTER (WHERE kind = 'policy'), 0)::bigint,
	COALESCE((SELECT json_agg(f ORDER BY f.key) FROM group_faults f), '[]'),
	COALESCE((SELECT json_agg(u ORDER BY u.count DESC, u.reason) FROM unsupported u), '[]'),
	COALESCE((SELECT json_agg(d ORDER BY d.last_at DESC, d.user_id, d.profile_id, d.media_item_id,
		d.reason, d.kind, d.client_name, d.device_platform, d.device_model) FROM details d), '[]')
FROM grouped
`

func queryInsightsProblemRefusals(ctx context.Context, tx pgx.Tx, win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, out *AdminInsightsProblems) error {
	// A refused start never ran a plan.
	if q.PlayMethod != "" || q.AdaptationReason != "" {
		return nil
	}
	keys := make([]string, len(out.Groups))
	index := make(map[string]int, len(out.Groups))
	for i, g := range out.Groups {
		keys[i] = g.Key
		index[g.Key] = i
	}
	args := []any{insightsPolicyRefusals, insightsNotSupportedRefusals, keys}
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
	var joins string
	if q.LibraryID > 0 {
		joins = ` LEFT JOIN media_files mf ON mf.id = r.media_file_id LEFT JOIN episodes ep ON ep.content_id = r.media_item_id`
		conds = append(conds, fmt.Sprintf(`%s = $%d`,
			insightsLibraryAttributionSQL("mf.media_folder_id", "mf.id", "COALESCE(ep.series_id, r.media_item_id)"), arg(q.LibraryID)))
	}
	groupKey := "NULL::text"
	switch groupBy {
	case InsightsProblemsGroupClient:
		groupKey = `COALESCE(NULLIF(client_name, ''), 'Unknown')`
	case InsightsProblemsGroupPlatform:
		groupKey = `COALESCE(NULLIF(device_platform, ''), 'Unknown')`
	case InsightsProblemsGroupDevice:
		groupKey = `COALESCE(NULLIF(device_model, ''), 'Unknown')`
	}
	query := strings.NewReplacer(
		"{JOINS}", joins,
		"{WHERE}", strings.Join(conds, " AND "),
		"{GROUP_KEY}", groupKey,
		"{PROFILE_NAME}", insightsProfileNameSQL("g"),
		"{PROFILE_JOIN}", insightsProfileJoinSQL("g", q.profilesOutsidePostgres),
		"{MAX_GROUPS}", strconv.Itoa(insightsProblemsMaxGroups+1),
		"{MAX_CLIENTS}", strconv.Itoa(insightsProblemsMaxClients),
		"{MAX_REFUSALS}", strconv.Itoa(insightsProblemsMaxRefusals+1),
	).Replace(insightsRefusalsTemplate)

	var faults []AdminInsightsProblemsGroup
	totals := &out.Totals.RefusedStarts
	if err := tx.QueryRow(ctx, query, args...).Scan(
		&totals.Fault, &totals.NotSupported, &totals.Policy,
		&faults, &out.NotSupportedReasons, &out.Refusals,
	); err != nil {
		return fmt.Errorf("querying insights problems refusals: %w", err)
	}
	// Groups are ordered by session count, then key. Refusal-only groups
	// have zero sessions and arrive in key order, so they always go last.
	for _, g := range faults {
		if i, ok := index[g.Key]; ok {
			out.Groups[i].RefusedStarts = g.RefusedStarts
		} else {
			out.Groups = append(out.Groups, g)
		}
	}
	out.RefusalsTruncated = len(out.Refusals) > insightsProblemsMaxRefusals
	out.Refusals = out.Refusals[:min(len(out.Refusals), insightsProblemsMaxRefusals)]
	for i := range out.Refusals {
		out.Refusals[i].LastAt = out.Refusals[i].LastAt.UTC()
	}
	return nil
}

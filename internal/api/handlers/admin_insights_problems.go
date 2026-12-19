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
	Legacy                                    bool      // The original endpoint has no paging cutoff.
	AsOf                                      time.Time // Optional upper bound carried from the first page.
	ClientName                                string
	DevicePlatform                            string
	DeviceModel                               string
	PlayMethod                                string
	AdaptationReason                          string
	GroupsLimit, ProblemsLimit, RefusalsLimit int
	GroupsAfter                               *InsightsGroupPosition
	ProblemsAfter                             *InsightsProblemPosition
	RefusalsAfter                             *InsightsRefusalPosition
	ProblemKind, RefusalKind                  string
	GroupBy                                   string // client (default) | platform | device | play_method | adaptation_reason
}

// Positions contain the full sort key of the last returned row in each list.
type InsightsGroupPosition struct {
	Sessions int64
	Key      string
}

type InsightsProblemPosition struct {
	StartedAt time.Time
	SessionID string
}

type InsightsRefusalPosition struct {
	LastAt time.Time
	ID     int64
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
	ID             int64     `json:"id"` // Highest attempt ID in this group, used only for paging.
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

// AdminInsightsProblemsDay counts sessions and individual refusal attempts on a local date.
type AdminInsightsProblemsDay struct {
	Date               string `json:"date"`
	FailedStarts       int64  `json:"failed_starts"`
	HeavyBuffering     int64  `json:"heavy_buffering"`
	EndedBeforePicture int64  `json:"ended_before_picture"`
	Fault              int64  `json:"fault"`
	NotSupported       int64  `json:"not_supported"`
	Policy             int64  `json:"policy"`
}

// AdminInsightsProblems supplies the original Problems read and its paginated counterpart.
type AdminInsightsProblems struct {
	AsOf                time.Time
	From                time.Time
	To                  time.Time
	TZ                  string
	Coverage            AdminInsightsProblemsCoverage
	Totals              AdminInsightsProblemsTotals
	NotSupportedReasons []AdminInsightsNotSupportedReason
	GroupBy             string
	Timeline            []AdminInsightsProblemsDay
	GroupsBefore        int64
	ProblemsBefore      int64
	RefusalsBefore      int64
	GroupsTotal         int64
	ProblemsTotal       int64
	RefusalsTotal       int64
	Groups              []AdminInsightsProblemsGroup
	GroupsTruncated     bool
	Problems            []AdminInsightsProblemSession
	ProblemsTruncated   bool
	Refusals            []AdminInsightsProblemRefusal
	RefusalsTruncated   bool
}

// Only unfiltered first pages share the preset-range cache.
func insightsProblemsFiltered(q AdminInsightsProblemsQuery) bool {
	return !q.AsOf.IsZero() || q.GroupsAfter != nil || q.ProblemsAfter != nil || q.RefusalsAfter != nil ||
		q.ProblemKind != "" || q.RefusalKind != "" ||
		strings.TrimSpace(q.ClientName) != "" || strings.TrimSpace(q.DevicePlatform) != "" ||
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

func (q *AdminInsightsProblemsQuery) normalizeLimits() {
	if q.GroupsLimit <= 0 || q.GroupsLimit > insightsProblemsMaxGroups {
		q.GroupsLimit = insightsProblemsMaxGroups
	}
	if q.RefusalsLimit <= 0 || q.RefusalsLimit > insightsProblemsMaxRefusals {
		q.RefusalsLimit = insightsProblemsMaxRefusals
	}
	if q.ProblemsLimit <= 0 || q.ProblemsLimit > insightsProblemsMaxProblems {
		q.ProblemsLimit = insightsProblemsMaxProblems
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

	q.normalizeLimits()
	ctx, tx, done, err := beginAdminHistoryRead(ctx, pool, insightsReadWorkMem)
	if err != nil {
		return nil, fmt.Errorf("beginning insights problems read: %w", err)
	}
	defer done()

	// One read for what the window and the coverage need: the oldest session, plan
	// row and refusal, and the database clock.
	var oldestHist, oldestPlan, oldestRefusal *time.Time
	// A page token uses the same precision as the public API. LEAST ignores
	// NULL (no requested cutoff) and prevents a future cutoff.
	var cutoff *time.Time
	if !q.AsOf.IsZero() {
		cutoff = &q.AsOf
	}
	var asOf, refusalsSince time.Time
	if err := tx.QueryRow(ctx, `SELECT
			(SELECT MIN(started_at) FROM admin_playback_history WHERE $3 OR ended_at < anchor),
			(SELECT MIN(created_at) FROM playback_plan_outcomes),
			(SELECT MIN(refused_at) FROM playback_start_refusals
				WHERE refused_at >= retained_since AND ($3 OR refused_at < anchor)),
			anchor, retained_since
		FROM (SELECT CASE WHEN $3 THEN now() ELSE date_trunc('milliseconds', least(now(), $2::timestamptz)) END AS anchor,
			now() - make_interval(hours => $1) AS retained_since) bounds`,
		insightsRefusalRetentionDays*24, cutoff, q.Legacy).Scan(&oldestHist, &oldestPlan, &oldestRefusal, &asOf, &refusalsSince); err != nil {
		return nil, fmt.Errorf("querying insights problems bounds: %w", err)
	}
	q.AsOf = asOf.UTC()
	win, err := resolveInsightsWindow(q.AsOf, q.Range, q.FromDate, q.ToDate, q.TZ)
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
		AsOf: q.AsOf, From: win.From, To: win.To, TZ: win.TZ, GroupBy: groupBy,
		Coverage:            AdminInsightsProblemsCoverage{RefusalsSince: refusalsSince.UTC()},
		NotSupportedReasons: make([]AdminInsightsNotSupportedReason, 0),
		Groups:              make([]AdminInsightsProblemsGroup, 0),
		Problems:            make([]AdminInsightsProblemSession, 0),
		Refusals:            make([]AdminInsightsProblemRefusal, 0),
	}
	out.Coverage.ReportsSince = normalizeTimePtrUTC(oldestPlan)

	if err := queryInsightsProblems(ctx, tx, win, q, groupBy, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing insights problems read: %w", err)
	}
	out.Totals.Problems = out.Totals.FailedStarts + out.Totals.HeavyBuffering + out.Totals.RefusedStarts.Fault
	return out, nil
}

// insightsProblemsTemplate takes the session CTEs of insightsSessionLevelCTEs
// or insightsPlanLevelCTEs. Inline routes so the detail lookup can use the
// (session_id, plan_id) index for just the requested page. Keep titles and
// viewer details out of the session and group aggregates.
const insightsProblemsTemplate = `
WITH {REFUSALS},
routes AS NOT MATERIALIZED (
	SELECT p.*,
		CASE WHEN NOT p.route_conflict THEN p.play_method END AS method,
		CASE WHEN NOT p.route_conflict AND p.play_method IS NOT NULL THEN COALESCE(p.adaptation_reasons, '{}') END AS reasons,
		({HEAVY}) AS heavy
	FROM playback_plan_outcomes p
),
{SESSION_CTES},
group_counts AS (
	-- Include clients seen only in refusals after all groups with sessions.
	SELECT key, COALESCE(s.sessions, 0) AS sessions, s.pictured_sessions,
		s.unverified_web_sessions, s.failed_starts, s.heavy_buffering, s.ended_before_picture,
		f.refused_starts
	FROM session_groups s FULL JOIN faults f USING (key)
	WHERE key IS NOT NULL
),
group_page AS (
	SELECT * FROM group_counts WHERE {GROUPS_AFTER} ORDER BY sessions DESC, key
	LIMIT {MAX_GROUPS}
),
details AS (
	SELECT CASE WHEN s.failed_start THEN 'failed_start' WHEN s.heavy_buffering THEN 'heavy_buffering'
			ELSE 'ended_before_picture' END AS kind,
		h.session_id, h.started_at, h.ended_at, h.media_item_id,
		COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, '') AS media_type,
		COALESCE(ep.title, mi.title, '') AS title, COALESCE(sm.title, '') AS series_title,
		ep.season_number, ep.episode_number, h.user_id, COALESCE(u.username, '') AS user_name,
		h.profile_id, COALESCE(NULLIF(h.profile_name, ''), h.profile_id) AS profile_name,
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
	LEFT JOIN media_items mi ON mi.content_id = h.media_item_id
	LEFT JOIN episodes ep ON ep.content_id = h.media_item_id
	LEFT JOIN media_items sm ON sm.content_id = ep.series_id
),
refusal_days AS (
	SELECT (refused_at AT TIME ZONE {TZ})::date AS date,
		count(*) FILTER (WHERE kind = 'fault') AS fault,
		count(*) FILTER (WHERE kind = 'not_supported') AS not_supported,
		count(*) FILTER (WHERE kind = 'policy') AS policy
	FROM attempts
	GROUP BY 1
),
timeline AS (
	SELECT * FROM session_days FULL JOIN refusal_days USING (date)
),
{SESSION_SUMMARY}
SELECT *, CASE WHEN {LEGACY} THEN '[]'::json
	ELSE COALESCE((SELECT json_agg(t ORDER BY t.date) FROM timeline t), '[]') END
FROM session_summary CROSS JOIN refusal_summary
`

// Session-level grouping with no plan filter aggregates groups and daily
// timeline counts in one pass via GROUPING SETS without materializing the full
// session set, and fetches the requested page of recent problems in started_at
// DESC index order. recent classifies sessions like agg_rows, so keep the two in
// step. Its limit stops at the problems the counts say remain, so a short last
// page ends without walking the rest of the window.
const insightsSessionLevelCTEs = `agg_rows AS (
	SELECT
		group_key,
		{AGG_DATE_COL},
		{AGG_IS_DAY_COL},
		count(*) AS sessions,
		count(*) FILTER (WHERE reported) AS reporting_sessions,
		count(*) FILTER (WHERE pictured) AS pictured_sessions,
		count(*) FILTER (WHERE unverified) AS unverified_web_sessions,
		count(*) FILTER (WHERE failed_start) AS failed_starts,
		count(*) FILTER (WHERE heavy_buffering) AS heavy_buffering,
		count(*) FILTER (WHERE ended_before_picture) AS ended_before_picture,
		count(*) FILTER (WHERE {PROBLEM_MATCH}) AS problems_total,
		count(*) FILTER (WHERE {PROBLEM_MATCH} AND NOT ({PROBLEMS_AFTER})) AS problems_before
	FROM (
		SELECT session_id, {GROUP_KEY} AS group_key, started_at,
			(NOT started AND (any_failed OR (reported AND aborted))) AS failed_start,
			(started AND any_heavy) AS heavy_buffering,
			(NOT started AND reported AND NOT any_failed AND NOT aborted) AS ended_before_picture,
			pictured, reported, unverified
		FROM (
			SELECT h.session_id, h.started_at, (h.end_reason = 'aborted') AS aborted,
				{AGG_GROUP_COLS}
				COALESCE(bool_or(p.first_frame), FALSE) AS pictured,
				((h.measured AND h.played_seconds > 0) OR COALESCE(bool_or(p.first_frame OR p.played_ms > 0), FALSE)) AS started,
				COALESCE(bool_or(p.failed), FALSE) AS any_failed,
				COALESCE(bool_or(p.first_frame OR p.failed OR p.summaries > 0 OR p.unverified_summaries > 0), FALSE) AS reported,
				COALESCE(bool_or(p.unverified_summaries > 0), FALSE) AS unverified,
				COALESCE(bool_or({HEAVY}), FALSE) AS any_heavy
			FROM admin_playback_history h {JOINS}
			LEFT JOIN playback_plan_outcomes p ON p.session_id = h.session_id
			WHERE {WHERE}
			GROUP BY h.session_id
		) s_agg
		WHERE {DEVICE_MATCH}
	) s
	{AGG_GROUP_BY}
),
session_groups AS (
	SELECT group_key AS key, sessions, reporting_sessions, pictured_sessions, unverified_web_sessions,
		failed_starts, heavy_buffering, ended_before_picture, problems_total, problems_before
	FROM agg_rows
	WHERE is_day_row = 0
),
session_days AS (
	SELECT date, failed_starts, heavy_buffering, ended_before_picture
	FROM agg_rows
	WHERE is_day_row = 1 AND date IS NOT NULL
),
recent AS (
	SELECT session_id, started_at, device_model, failed_start, heavy_buffering, ended_before_picture
	FROM (
		SELECT h.session_id, h.started_at, p.device_model,
			(NOT ((h.measured AND h.played_seconds > 0) OR COALESCE(p.plan_started, FALSE))
				AND (COALESCE(p.any_failed, FALSE) OR (COALESCE(p.reported, FALSE) AND h.end_reason = 'aborted'))) AS failed_start,
			(((h.measured AND h.played_seconds > 0) OR COALESCE(p.plan_started, FALSE)) AND COALESCE(p.any_heavy, FALSE)) AS heavy_buffering,
			(NOT ((h.measured AND h.played_seconds > 0) OR COALESCE(p.plan_started, FALSE))
				AND COALESCE(p.reported, FALSE) AND NOT COALESCE(p.any_failed, FALSE) AND h.end_reason <> 'aborted') AS ended_before_picture
		FROM admin_playback_history h {JOINS}
		LEFT JOIN LATERAL (
			SELECT
				min(NULLIF(BTRIM(p.device_model), '')) AS device_model,
				bool_or(p.first_frame OR p.played_ms > 0) AS plan_started,
				bool_or(p.failed) AS any_failed,
				bool_or(p.first_frame OR p.failed OR p.summaries > 0 OR p.unverified_summaries > 0) AS reported,
				bool_or({HEAVY}) AS any_heavy
			FROM playback_plan_outcomes p
			WHERE p.session_id = h.session_id
		) p ON TRUE
		WHERE {WHERE} {RECENT_CURSOR}
		ORDER BY h.started_at DESC, h.session_id DESC
	) cand
	WHERE {DEVICE_MATCH} AND {PROBLEM_MATCH} AND {PROBLEMS_AFTER}
	LIMIT LEAST({MAX_PROBLEMS}, (SELECT COALESCE(sum(problems_total - problems_before), 0) FROM session_groups))
)`

const insightsSessionLevelSummaryCTE = `session_summary AS (
	SELECT COALESCE(sum(sessions), 0)::bigint,
		COALESCE(sum(reporting_sessions), 0)::bigint,
		COALESCE(sum(pictured_sessions), 0)::bigint,
		COALESCE(sum(unverified_web_sessions), 0)::bigint,
		COALESCE(sum(failed_starts), 0)::bigint,
		COALESCE(sum(heavy_buffering), 0)::bigint,
		COALESCE(sum(ended_before_picture), 0)::bigint,
		COALESCE(sum(problems_total), 0)::bigint,
		(SELECT count(*) FROM group_counts),
		COALESCE(sum(problems_before), 0)::bigint,
		(SELECT count(*) FROM group_counts WHERE NOT ({GROUPS_AFTER})),
		COALESCE((SELECT json_agg(g ORDER BY g.sessions DESC, g.key) FROM group_page g), '[]'),
		COALESCE((SELECT json_agg(d ORDER BY d.started_at DESC, d.session_id DESC) FROM details d), '[]')
	FROM session_groups
)`

// Plan-level grouping or filtering classifies each session over all its plans
// before applying the method and reason filters. A picture on a later plan
// rules out a failed start even when the filter selects the earlier failed
// plan. Only matching plans can contribute a failure or heavy buffering to
// their group.
const insightsPlanLevelCTEs = `plans AS (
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
session_groups AS (
	SELECT group_key AS key, count(*) AS sessions,
		count(*) FILTER (WHERE pictured) AS pictured_sessions,
		count(*) FILTER (WHERE unverified) AS unverified_web_sessions,
		count(*) FILTER (WHERE failed_start) AS failed_starts,
		count(*) FILTER (WHERE heavy_buffering) AS heavy_buffering,
		count(*) FILTER (WHERE ended_before_picture) AS ended_before_picture
	FROM members
	GROUP BY group_key
),
recent AS (
	SELECT * FROM sessions
	WHERE {PROBLEM_MATCH} AND {PROBLEMS_AFTER}
	ORDER BY started_at DESC, session_id DESC
	LIMIT {MAX_PROBLEMS}
),
session_days AS (
	SELECT (started_at AT TIME ZONE {TZ})::date AS date,
		count(*) FILTER (WHERE failed_start) AS failed_starts,
		count(*) FILTER (WHERE heavy_buffering) AS heavy_buffering,
		count(*) FILTER (WHERE ended_before_picture) AS ended_before_picture
	FROM sessions
	WHERE failed_start OR heavy_buffering OR ended_before_picture
	GROUP BY 1
)`

const insightsPlanLevelSummaryCTE = `session_summary AS (
	SELECT count(*), count(*) FILTER (WHERE reported), count(*) FILTER (WHERE pictured),
		count(*) FILTER (WHERE unverified), count(*) FILTER (WHERE failed_start),
		count(*) FILTER (WHERE heavy_buffering), count(*) FILTER (WHERE ended_before_picture),
		count(*) FILTER (WHERE {PROBLEM_MATCH}), (SELECT count(*) FROM group_counts),
		count(*) FILTER (WHERE {PROBLEM_MATCH} AND NOT ({PROBLEMS_AFTER})),
		(SELECT count(*) FROM group_counts WHERE NOT ({GROUPS_AFTER})),
		COALESCE((SELECT json_agg(g ORDER BY g.sessions DESC, g.key) FROM group_page g), '[]'),
		COALESCE((SELECT json_agg(d ORDER BY d.started_at DESC, d.session_id DESC) FROM details d), '[]')
	FROM sessions
)`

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

func insightsProblemsSQL(win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string) (string, []any) {
	whereSQL, args := buildInsightsHistoryWhere(win, q.LibraryID, q.UserID, q.ProfileID)
	conds := []string{whereSQL, `h.end_reason IS NOT NULL AND h.end_reason <> ''`}
	arg := func(v any) int {
		args = append(args, v)
		return len(args)
	}
	if !q.Legacy {
		conds = append(conds, fmt.Sprintf("h.ended_at < $%d", arg(q.AsOf)))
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
	planGroup := groupBy == InsightsProblemsGroupPlayMethod || groupBy == InsightsProblemsGroupAdaptationReason
	sessionCTEs, sessionSummary := insightsSessionLevelCTEs, insightsSessionLevelSummaryCTE
	if planGroup || q.PlayMethod != "" || q.AdaptationReason != "" {
		sessionCTEs, sessionSummary = insightsPlanLevelCTEs, insightsPlanLevelSummaryCTE
	}
	sessions := "SELECT * FROM members"
	if planGroup {
		sessions = insightsDistinctSessionsSQL
	}
	problemMatch := "(failed_start OR heavy_buffering OR ended_before_picture)"
	switch q.ProblemKind {
	case "problems":
		problemMatch = "(failed_start OR heavy_buffering)"
	case InsightsProblemKindFailedStart, InsightsProblemKindHeavyBuffering, InsightsProblemKindEndedBeforePicture:
		problemMatch = q.ProblemKind
	}
	groupsAfter, problemsAfter, recentCursor := matchAll, matchAll, ""
	if pos := q.GroupsAfter; pos != nil {
		groupsAfter = fmt.Sprintf("(sessions < $%[1]d OR (sessions = $%[1]d AND key > $%[2]d))", arg(pos.Sessions), arg(pos.Key))
	}
	if pos := q.ProblemsAfter; pos != nil {
		startedArg, sessionArg := arg(pos.StartedAt), arg(pos.SessionID)
		problemsAfter = fmt.Sprintf("(started_at, session_id) < ($%d, $%d)", startedArg, sessionArg)
		recentCursor = fmt.Sprintf("AND h.started_at <= $%d AND (h.started_at, h.session_id) < ($%d, $%d)", startedArg, startedArg, sessionArg)
	}
	tzPlaceholder := fmt.Sprintf("$%d", arg(win.TZ))
	aggDateCol, aggIsDayCol, aggGroupBy := "NULL::date AS date", "0 AS is_day_row", "GROUP BY group_key"
	if !q.Legacy {
		dayExpr := fmt.Sprintf("CASE WHEN failed_start OR heavy_buffering OR ended_before_picture THEN (started_at AT TIME ZONE %s)::date END", tzPlaceholder)
		aggDateCol = dayExpr + " AS date"
		aggIsDayCol = "grouping(group_key) AS is_day_row"
		aggGroupBy = "GROUP BY GROUPING SETS ((group_key), (" + dayExpr + "))"
	}
	// Carry only the columns the group key and device filter read.
	aggGroupCols := ""
	switch groupBy {
	case InsightsProblemsGroupPlatform:
		aggGroupCols = "h.device_platform,"
	case InsightsProblemsGroupClient:
		aggGroupCols = "h.client_name,"
	}
	if groupBy == InsightsProblemsGroupDevice || q.DeviceModel != "" {
		aggGroupCols += " min(NULLIF(BTRIM(p.device_model), '')) AS device_model,"
	}
	refusals := insightsRefusalCTEs(win, q, groupBy, arg)
	// Insert the session CTEs first so the second pass fills their placeholders.
	tmpl := strings.NewReplacer(
		"{SESSION_CTES}", sessionCTEs,
		"{SESSION_SUMMARY}", sessionSummary,
	).Replace(insightsProblemsTemplate)
	query := strings.NewReplacer(
		"{REFUSALS}", refusals,
		"{LEGACY}", strconv.FormatBool(q.Legacy),
		"{TZ}", tzPlaceholder,
		"{AGG_DATE_COL}", aggDateCol,
		"{AGG_IS_DAY_COL}", aggIsDayCol,
		"{AGG_GROUP_COLS}", aggGroupCols,
		"{AGG_GROUP_BY}", aggGroupBy,
		"{RECENT_CURSOR}", recentCursor,
		"{GROUPS_AFTER}", groupsAfter,
		"{JOINS}", insightsLibraryJoinSQL(q.LibraryID),
		"{WHERE}", strings.Join(conds, " AND "),
		"{DEVICE_MATCH}", deviceMatch,
		"{PLAN_MATCH}", strings.Join(planMatch, " AND "),
		"{HEAVY}", insightsProblemsHeavySQL,
		"{GROUP_KEY}", insightsProblemsGroupKeySQL(groupBy),
		"{SESSIONS}", sessions,
		"{PROBLEM_MATCH}", problemMatch,
		"{MAX_PROBLEMS}", fmt.Sprintf("$%d", arg(int64(q.ProblemsLimit+1))),
		"{PROBLEMS_AFTER}", problemsAfter,
		"{MAX_GROUPS}", fmt.Sprintf("$%d", arg(q.GroupsLimit+1)),
	).Replace(tmpl)
	return query, args
}

func queryInsightsProblems(ctx context.Context, tx pgx.Tx, win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, out *AdminInsightsProblems) error {
	query, args := insightsProblemsSQL(win, q, groupBy)
	c, totals := &out.Coverage, &out.Totals
	if err := tx.QueryRow(ctx, query, args...).Scan(
		&c.Sessions, &c.ReportingSessions, &c.PicturedSessions, &c.UnverifiedWebSessions,
		&totals.FailedStarts, &totals.HeavyBuffering, &totals.EndedBeforePicture,
		&out.ProblemsTotal, &out.GroupsTotal, &out.ProblemsBefore, &out.GroupsBefore, &out.Groups, &out.Problems,
		&totals.RefusedStarts.Fault, &totals.RefusedStarts.NotSupported, &totals.RefusedStarts.Policy,
		&out.RefusalsTotal, &out.RefusalsBefore, &out.NotSupportedReasons, &out.Refusals, &out.Timeline,
	); err != nil {
		return fmt.Errorf("querying insights problems: %w", err)
	}
	c.UnreportedSessions = c.Sessions - c.ReportingSessions
	out.Refusals, out.RefusalsTruncated = trimProblemsPage(out.Refusals, q.RefusalsLimit)
	for i := range out.Refusals {
		out.Refusals[i].LastAt = out.Refusals[i].LastAt.UTC()
	}
	out.Groups, out.GroupsTruncated = trimProblemsPage(out.Groups, q.GroupsLimit)
	out.Problems, out.ProblemsTruncated = trimProblemsPage(out.Problems, q.ProblemsLimit)
	return nil
}

// Fetch one extra row to detect a continuation even when earlier rows expired.
func trimProblemsPage[T any](rows []T, limit int) ([]T, bool) {
	if len(rows) > limit {
		return rows[:limit], true
	}
	return rows, false
}

// Group retries once, before deriving counts, unsupported reasons and the
// recent list. Only the requested page needs title and profile lookups.
const insightsRefusalsTemplate = `
attempts AS (
	SELECT r.id, r.user_id, r.profile_id, r.media_item_id, r.reason,
		-- A disabled 4K encode and a missing alternate share a terminal reason.
		CASE WHEN (r.reason = 'no_alternate_version' AND r.settings_dependent) OR r.reason = ANY({POLICY}::text[]) THEN 'policy'
			WHEN r.reason = ANY({UNSUPPORTED}::text[]) THEN 'not_supported' ELSE 'fault' END AS kind,
		COALESCE(BTRIM(r.client_name), '') AS client_name,
		COALESCE(BTRIM(r.device_platform), '') AS device_platform,
		COALESCE(BTRIM(r.device_model), '') AS device_model,
		r.refused_at
	FROM playback_start_refusals r {JOINS}
	WHERE {WHERE}
),
grouped AS (
	SELECT user_id, profile_id, media_item_id, reason, kind, client_name, device_platform, device_model,
		count(*) AS count, max(refused_at) AS last_at, max(id) AS id
	FROM attempts
	GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
),
faults AS (
	SELECT {GROUP_KEY} AS key, sum(count) AS refused_starts
	FROM grouped WHERE kind = 'fault'
	GROUP BY 1
),
unsupported AS (
	SELECT reason, sum(count) AS count,
		(array_agg(DISTINCT COALESCE(NULLIF(client_name, ''), 'Unknown') ORDER BY COALESCE(NULLIF(client_name, ''), 'Unknown')))[1:{MAX_CLIENTS}] AS clients
	FROM grouped WHERE kind = 'not_supported'
	GROUP BY reason
),
recent_refusals AS (
	SELECT * FROM grouped WHERE {REFUSAL_MATCH} AND {REFUSALS_AFTER}
	ORDER BY {REFUSAL_ORDER}
	LIMIT {MAX_REFUSALS}
),
refusal_details AS (
	SELECT g.*, COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, '') AS media_type,
		COALESCE(ep.title, mi.title, '') AS title, COALESCE(u.username, '') AS user_name,
		COALESCE(pn.profile_name, g.profile_id) AS profile_name
	FROM recent_refusals g
	LEFT JOIN users u ON u.id = g.user_id
	LEFT JOIN LATERAL ({PROFILE_NAME}) pn ON TRUE
	LEFT JOIN media_items mi ON mi.content_id = g.media_item_id
	LEFT JOIN episodes ep ON ep.content_id = g.media_item_id
),
refusal_summary AS (
	SELECT COALESCE(sum(count) FILTER (WHERE kind = 'fault'), 0)::bigint,
		COALESCE(sum(count) FILTER (WHERE kind = 'not_supported'), 0)::bigint,
		COALESCE(sum(count) FILTER (WHERE kind = 'policy'), 0)::bigint,
		count(*) FILTER (WHERE {REFUSAL_MATCH}),
		count(*) FILTER (WHERE {REFUSAL_MATCH} AND NOT ({REFUSALS_AFTER})),
		COALESCE((SELECT json_agg(u ORDER BY u.count DESC, u.reason) FROM unsupported u), '[]'),
		COALESCE((SELECT json_agg(d ORDER BY {REFUSAL_ORDER}) FROM refusal_details d), '[]')
	FROM grouped
)
`

func insightsRefusalCTEs(win resolvedInsightsWindow, q AdminInsightsProblemsQuery, groupBy string, arg func(any) int) string {
	conds := []string{fmt.Sprintf(`r.refused_at >= now() - make_interval(hours => $%d)`, arg(insightsRefusalRetentionDays*24))}
	// A refused start never ran a plan.
	if q.PlayMethod != "" || q.AdaptationReason != "" {
		conds = append(conds, "FALSE")
	}
	if !win.AllTime {
		conds = append(conds, fmt.Sprintf(`r.refused_at >= $%d`, arg(win.From)))
	}
	until := win.To
	if !q.Legacy && q.AsOf.Before(until) {
		until = q.AsOf
	}
	conds = append(conds, fmt.Sprintf(`r.refused_at < $%d`, arg(until)))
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
	refusalsAfter := "TRUE"
	if pos := q.RefusalsAfter; pos != nil {
		refusalsAfter = fmt.Sprintf("(last_at, id) < ($%d, $%d)", arg(pos.LastAt), arg(pos.ID))
	}
	order := "last_at DESC, id DESC"
	if q.Legacy {
		order = "last_at DESC, user_id, profile_id, media_item_id, reason, kind, client_name, device_platform, device_model"
	}
	return strings.NewReplacer(
		"{REFUSAL_ORDER}", order,
		"{POLICY}", fmt.Sprintf("$%d", arg(insightsPolicyRefusals)),
		"{UNSUPPORTED}", fmt.Sprintf("$%d", arg(insightsNotSupportedRefusals)),
		"{JOINS}", joins,
		"{WHERE}", strings.Join(conds, " AND "),
		"{GROUP_KEY}", groupKey,
		"{PROFILE_NAME}", insightsProfileNameSQL("g"),
		"{MAX_CLIENTS}", strconv.Itoa(insightsProblemsMaxClients),
		"{REFUSAL_MATCH}", fmt.Sprintf("($%[1]d::text = '' OR kind = $%[1]d)", arg(q.RefusalKind)),
		"{MAX_REFUSALS}", fmt.Sprintf("$%d", arg(q.RefusalsLimit+1)),
		"{REFUSALS_AFTER}", refusalsAfter,
	).Replace(insightsRefusalsTemplate)
}

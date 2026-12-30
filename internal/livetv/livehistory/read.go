package livehistory

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// topChannels is how many channels the summary names.
const topChannels = 10

// LiveInsights is livetv.LiveHistoryReader.LiveInsights: the sessions that
// started in the period, summed. Every session counts in the totals; one
// that played counts by its channel, method and reasons whatever its end, so
// the channels' time adds up to the total; one that failed counts by why,
// as well. The reads are one snapshot.
func (r *Recorder) LiveInsights(ctx context.Context, q livetv.LiveInsightsQuery) (out livetv.LiveInsights, err error) {
	out = livetv.LiveInsights{Methods: map[string]int{}, Reasons: map[string]int{}, Failures: map[string]int{}}
	if r.db == nil {
		return out, livetv.ErrNotAvailable
	}
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, fmt.Errorf("live history snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	where, args := period(q.From, q.To, q.UserID)
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE outcome = 'failed'), coalesce(sum(watched_seconds), 0),
		count(DISTINCT user_id) FROM tv_live_history WHERE `+where, args...).Scan(&out.Sessions, &out.Failed, &out.WatchedSeconds, &out.Viewers); err != nil {
		return out, fmt.Errorf("live history totals: %w", err)
	}
	// The channels watched most, then each one's newest name: the names are
	// read for the ten, not gathered for every session.
	rows, err := tx.Query(ctx, `
		WITH top AS (
			SELECT channel_id, count(*) AS sessions, sum(watched_seconds) AS watched
			FROM tv_live_history WHERE watched_seconds > 0 AND `+where+`
			GROUP BY channel_id ORDER BY watched DESC, channel_id LIMIT `+strconv.Itoa(topChannels)+`)
		SELECT top.channel_id, newest.channel_name, newest.channel_number, top.sessions, top.watched
		FROM top CROSS JOIN LATERAL (
			SELECT channel_name, channel_number FROM tv_live_history h
			WHERE h.channel_id = top.channel_id AND h.watched_seconds > 0 AND `+strings.ReplaceAll(where, "started_at", "h.started_at")+`
			ORDER BY h.started_at DESC, h.session_id DESC LIMIT 1) newest
		ORDER BY top.watched DESC, top.channel_id`, args...)
	if err != nil {
		return out, fmt.Errorf("live history channels: %w", err)
	}
	for rows.Next() {
		var c livetv.LiveChannelTotal
		if err := rows.Scan(&c.ChannelID, &c.ChannelName, &c.ChannelNumber, &c.Sessions, &c.WatchedSeconds); err != nil {
			rows.Close()
			return out, err
		}
		out.TopChannels = append(out.TopChannels, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	count := func(query string, into map[string]int) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			var n int
			if err := rows.Scan(&key, &n); err != nil {
				return err
			}
			into[key] = n
		}
		return rows.Err()
	}
	if err := count(`SELECT play_method, count(*) FROM tv_live_history WHERE play_method <> '' AND `+where+
		` GROUP BY play_method`, out.Methods); err != nil {
		return out, fmt.Errorf("live history methods: %w", err)
	}
	if err := count(`SELECT code, count(*) FROM tv_live_history, unnest(reason_codes) AS code
		WHERE play_method <> '' AND `+where+` GROUP BY code`, out.Reasons); err != nil {
		return out, fmt.Errorf("live history reasons: %w", err)
	}
	if err := count(`SELECT CASE WHEN refusal <> '' THEN refusal ELSE end_reason END, count(*) FROM tv_live_history
		WHERE outcome = 'failed' AND `+where+` GROUP BY 1`, out.Failures); err != nil {
		return out, fmt.Errorf("live history failures: %w", err)
	}
	return out, nil
}

// pageQuery is a history page's rows in the period's bounds ($1, $2); the
// account and the cursor follow as further conditions.
const pageQuery = `
		SELECT session_id, user_id, profile_id, profile_name, channel_id, channel_name, channel_number, source_kind, programs,
			started_at, ended_at, watched_seconds, outcome, end_reason, refusal, play_method, reasons, replanned, source_facts,
			client_name, client_version, device_id, device_platform, epochs, redials, outage_seconds, bitrate_kbps
		FROM tv_live_history WHERE ` + periodBounds

// periodBounds is the period's condition.
const periodBounds = "started_at >= $1 AND started_at < $2"

// period is the WHERE clause of a period and an optional account.
func period(from, to time.Time, userID int) (string, []any) {
	clauses := []string{periodBounds}
	args := []any{from, to}
	if userID != 0 {
		clauses = append(clauses, "user_id = $3")
		args = append(args, userID)
	}
	return strings.Join(clauses, " AND "), args
}

// LiveHistoryPage is livetv.LiveHistoryReader.LiveHistoryPage: rows newest
// first, and the key of the page's last row when more follow.
func (r *Recorder) LiveHistoryPage(ctx context.Context, q livetv.LiveHistoryQuery) ([]livetv.LiveHistoryRow, *livetv.LiveHistoryKey, error) {
	if r.db == nil {
		return nil, nil, livetv.ErrNotAvailable
	}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where, args := period(q.From, q.To, q.UserID)
	if q.After != nil {
		n := len(args)
		where += fmt.Sprintf(" AND (started_at, session_id) < ($%d, $%d)", n+1, n+2)
		args = append(args, q.After.StartedAt, q.After.SessionID)
	}
	rows, err := r.db.Query(ctx, pageQuery+strings.TrimPrefix(where, periodBounds)+
		` ORDER BY started_at DESC, session_id DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("live history page: %w", err)
	}
	defer rows.Close()
	var out []livetv.LiveHistoryRow
	for rows.Next() {
		var row livetv.LiveHistoryRow
		var programs, reasons, replanned, source []byte
		if err := rows.Scan(&row.SessionID, &row.UserID, &row.ProfileID, &row.ProfileName, &row.ChannelID, &row.ChannelName,
			&row.ChannelNumber, &row.SourceKind, &programs, &row.StartedAt, &row.EndedAt, &row.WatchedSeconds, &row.Outcome,
			&row.EndReason, &row.Refusal, &row.PlayMethod, &reasons, &replanned, &source, &row.Client.Name, &row.Client.Version,
			&row.Client.DeviceID, &row.Client.DevicePlatform, &row.Epochs, &row.Redials, &row.OutageSecs, &row.BitrateKbps); err != nil {
			return nil, nil, err
		}
		row.Programs, row.Reasons, row.Replanned, row.Source = decodePrograms(programs), decodeReasons(reasons), decodeReplan(replanned), decodeSource(source)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	last := out[limit-1]
	return out[:limit], &livetv.LiveHistoryKey{StartedAt: last.StartedAt, SessionID: last.SessionID}, nil
}

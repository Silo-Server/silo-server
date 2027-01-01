package sourcestore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Performance keeps how live channels arrive and the distance from live
// administrators set for them (hub.GapStore), and reads both with how the
// channels played.
type Performance struct{ DB *pgxpool.Pool }

// ChannelGaps is hub.GapStore.ChannelGaps.
func (p Performance) ChannelGaps(ctx context.Context, channelID string) ([]livetv.ChannelGap, error) {
	rows, err := p.DB.Query(ctx, `SELECT output, gap_ms, measured_at, times, counted_at, remember_until FROM tv_channel_gaps
		WHERE channel_id = $1 AND remember_until > now()`, channelID)
	if err != nil {
		return nil, dbError(err)
	}
	gaps, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.ChannelGap, error) {
		var gap livetv.ChannelGap
		var ms int64
		err := row.Scan(&gap.Output, &ms, &gap.At, &gap.Times, &gap.CountedAt, &gap.Until)
		gap.Gap = time.Duration(ms) * time.Millisecond
		return gap, err
	})
	return gaps, dbError(err)
}

// KeepChannelGap is hub.GapStore.KeepChannelGap.
func (p Performance) KeepChannelGap(ctx context.Context, channelID string, gap livetv.ChannelGap) error {
	if gap.Gap <= 0 {
		_, err := p.DB.Exec(ctx, `DELETE FROM tv_channel_gaps WHERE channel_id = $1 AND output = $2 AND measured_at <= $3`, channelID, gap.Output, gap.At)
		return dbError(err)
	}
	_, err := p.DB.Exec(ctx, `
		INSERT INTO tv_channel_gaps (channel_id, output, gap_ms, measured_at, times, counted_at, remember_until)
		SELECT id, $2, $3, $4, $5, $6, $7 FROM tv_channels WHERE id = $1
		ON CONFLICT (channel_id, output) DO UPDATE SET gap_ms = EXCLUDED.gap_ms, measured_at = EXCLUDED.measured_at,
			times = EXCLUDED.times, counted_at = EXCLUDED.counted_at, remember_until = EXCLUDED.remember_until
			WHERE tv_channel_gaps.measured_at <= EXCLUDED.measured_at`,
		channelID, gap.Output, gap.Gap.Milliseconds(), gap.At, gap.Times, gap.CountedAt, gap.Until)
	return dbError(err)
}

// FixedDelay is hub.GapStore.FixedDelay.
func (p Performance) FixedDelay(ctx context.Context, channelID string) (time.Duration, error) {
	var seconds int
	err := p.DB.QueryRow(ctx, `SELECT delay_seconds FROM tv_channel_delays WHERE channel_id = $1`, channelID).Scan(&seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return time.Duration(seconds) * time.Second, dbError(err)
}

// SetFixedDelay sets a live channel's distance from live, or with 0 leaves it
// to the server again. A channel that is not a live one is livetv.ErrNotFound.
func (p Performance) SetFixedDelay(ctx context.Context, channelID string, delay time.Duration) error {
	var found bool
	err := p.DB.QueryRow(ctx, `
		WITH channel AS (SELECT c.id FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id WHERE c.id = $1 AND s.kind <> 'scheduled'),
		cleared AS (DELETE FROM tv_channel_delays WHERE channel_id IN (SELECT id FROM channel) AND $2 = 0),
		written AS (INSERT INTO tv_channel_delays (channel_id, delay_seconds) SELECT id, $2 FROM channel WHERE $2 > 0
			ON CONFLICT (channel_id) DO UPDATE SET delay_seconds = EXCLUDED.delay_seconds, updated_at = now())
		SELECT EXISTS (SELECT 1 FROM channel)`, channelID, int(delay/time.Second)).Scan(&found)
	if err == nil && !found {
		return livetv.ErrNotFound
	}
	return dbError(err)
}

// ChannelPerformance lists the live channels watched since a time, known to
// arrive unevenly or given a fixed delay, those that stalled most for the time
// they were watched first.
// Each session covers a range of the ingest's redial counter. Union those
// ranges per ingest before counting them. Older rows have only a total.
func (p Performance) ChannelPerformance(ctx context.Context, since time.Time, limit int) ([]livetv.ChannelPerformance, error) {
	rows, err := p.DB.Query(ctx, `
		WITH plays AS (
			SELECT channel_id, watched_seconds, stall_count, stalled_ms, redials, ingest_id, join_redials
			FROM tv_live_history WHERE started_at >= $1 AND watched_seconds > 0
		), ingest_redials AS (
			SELECT channel_id, range_agg(int4range(join_redials, join_redials + redials)) AS spans
			FROM plays WHERE ingest_id IS NOT NULL AND redials > 0 GROUP BY channel_id, ingest_id
		), channel_redials AS (
			SELECT channel_id, sum(upper(span) - lower(span)) AS redials
			FROM ingest_redials CROSS JOIN unnest(spans) AS span GROUP BY channel_id
		), watched AS (
			SELECT channel_id, count(*) AS sessions, sum(watched_seconds) AS seconds, count(stall_count) AS counted,
				coalesce(sum(watched_seconds) FILTER (WHERE stall_count IS NOT NULL), 0) AS counted_seconds,
				coalesce(sum(stall_count), 0) AS stalls, coalesce(sum(stalled_ms), 0)::bigint AS stalled_ms,
				sum(redials) FILTER (WHERE ingest_id IS NULL) AS legacy_redials
			FROM plays GROUP BY channel_id
		), gaps AS (
			SELECT DISTINCT ON (channel_id) channel_id, gap_ms, times, measured_at, remember_until
			FROM tv_channel_gaps WHERE remember_until > now() ORDER BY channel_id, gap_ms DESC
		), ids AS (
			SELECT channel_id FROM watched UNION SELECT channel_id FROM gaps UNION SELECT channel_id FROM tv_channel_delays
		)
		SELECT c.id, c.name, c.number, s.name, coalesce(w.sessions, 0), coalesce(w.seconds, 0), coalesce(w.counted, 0),
			coalesce(w.counted_seconds, 0), coalesce(w.stalls, 0), coalesce(w.stalled_ms, 0),
			coalesce(r.redials, 0) + coalesce(w.legacy_redials, 0),
			coalesce(g.gap_ms, 0), coalesce(g.times, 0), g.measured_at, g.remember_until, coalesce(d.delay_seconds, 0)
		FROM ids JOIN tv_channels c ON c.id = ids.channel_id JOIN tv_sources s ON s.id = c.source_id AND s.kind <> 'scheduled'
			LEFT JOIN watched w ON w.channel_id = c.id LEFT JOIN gaps g ON g.channel_id = c.id
			LEFT JOIN channel_redials r ON r.channel_id = c.id
			LEFT JOIN tv_channel_delays d ON d.channel_id = c.id
		ORDER BY coalesce(w.stalled_ms, 0) / greatest(coalesce(w.counted_seconds, 0), 60) DESC, coalesce(g.gap_ms, 0) DESC, c.name, c.id
		LIMIT $2`, since, limit)
	if err != nil {
		return nil, dbError(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.ChannelPerformance, error) {
		var c livetv.ChannelPerformance
		var stalledMS, gapMS, delay int64
		var measured, until *time.Time
		err := row.Scan(&c.ChannelID, &c.Name, &c.Number, &c.SourceName, &c.Sessions, &c.WatchedSeconds, &c.CountedSessions,
			&c.CountedSeconds, &c.Stalls.Count, &stalledMS, &c.Redials, &gapMS, &c.Gap.Times, &measured, &until, &delay)
		c.Stalls.Time, c.Gap.Gap = time.Duration(stalledMS)*time.Millisecond, time.Duration(gapMS)*time.Millisecond
		c.Fixed = time.Duration(delay) * time.Second
		if measured != nil && until != nil {
			c.Gap.At, c.Gap.Until = *measured, *until
		}
		return c, err
	})
	return out, dbError(err)
}

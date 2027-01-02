package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database/episodequery"
	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// seriesWatchCountsSQL is SeriesEpisodeWatchCounts for a page of series ($3)
// of one profile ($1 user, $2 profile), with the semantics episodeWatchCountsSQL
// documents. The per-episode rollup walked every episode of every series and
// looked up the profile's progress and history for each; a Home page of 160
// series took 130-200 ms for a typical profile and seconds for a profile with
// a long history. This reads the profile's rows instead.
//
// An episode ID embeds its series' anchor (episode-<provider>-<id>-…,
// contentid.ForEpisode), so each series' anchored episodes are one key range
// of episode_libraries, of the progress primary key, and of the completed
// history index. Every other episode of a series (a generated ID, one kept
// from before the series matched, every episode of a local series) comes from
// idx_episodes_series_unanchored_id. Sparse local series look up the few links
// in their ID range before checking episode ownership. The two sets
// cover every episode of any series, anchored or not; catalog's dropped-series
// read splits them the same way.
//
//   - available merges the ordered ranges in idx_episodes_content_series and
//     episode_libraries_pkey, starting at the first available ID so a sparse
//     series skips missing episodes earlier in the index. EXISTS
//     counts an episode once across libraries. OFFSET 0 keeps the owner check
//     outside the merge. An episode can keep an ID from a different series.
//   - watch reads the profile's progress and completed history in each range,
//     and for each unanchored episode, and keeps the visible rows. The fenced
//     LATERAL keeps each read one range seek per series; joined freely, the
//     planner may read the profile's whole history and filter it. The
//     progress read leaves completion to the aggregate, so that the completed
//     progress cursor index, whose leading updated_at cannot bound the range,
//     never serves it: each series would rescan every completed row.
//   - Only an episode's newest completed history row is kept: a profile
//     that rewatched an episode has one row per play, and the episode has a
//     visible completion exactly when its newest one is visible, since one
//     hide cutoff applies to all of them.
//   - An episode has one owner and one watch state for the profile. Grouping
//     watch by episode ID alone lets the planner hash the profile's rows and
//     stream available episodes into the counts without sorting them all.
//   - The hide check is a key lookup per row read rather than an anti-join,
//     which would hash every hidden item of the profile; some profiles have
//     over 100k.
//
// Series without available episodes produce no row.
var seriesWatchCountsSQL = `
	WITH series AS MATERIALIZED (
		SELECT s.series_id COLLATE "C" AS series_key,
			('episode-' || substr(s.series_id, 8) || '-') COLLATE "C" AS id_from,
			('episode-' || substr(s.series_id, 8) || '.') COLLATE "C" AS id_to
		FROM (SELECT DISTINCT unnest($3::text[]) AS series_id) s
	), ` + episodequery.SparseSeries("series", `
			SELECT el.episode_id FROM episode_libraries el
			WHERE el.episode_id BETWEEN bounds.lo AND bounds.hi
			ORDER BY el.episode_id`) + `, unanchored AS MATERIALIZED (
		SELECT sparse.series_key, owner.content_id AS episode_id
		FROM sparse
		CROSS JOIN LATERAL (
			SELECT e.content_id, e.series_id FROM episodes e
			WHERE e.content_id = ANY(sparse.ids)
			OFFSET 0
		) owner
		WHERE owner.series_id = sparse.series_key
		  AND NOT starts_with(owner.content_id, 'episode-' || substr(owner.series_id, 8) || '-')
		UNION ALL
		SELECT series.series_key, e.content_id AS episode_id
		FROM series
		CROSS JOIN LATERAL (
			SELECT e.content_id FROM episodes e
			WHERE e.series_id = series.series_key
			  AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
			  -- Keep a key probe instead of hashing all memberships for every series.
			  AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id OFFSET 0)
			OFFSET 0
		) e
		WHERE NOT EXISTS (SELECT 1 FROM sparse WHERE sparse.series_key = series.series_key)
	), available AS (
		SELECT series.series_key, linked.episode_id
		FROM series
		CROSS JOIN LATERAL (
			SELECT e.content_id AS episode_id, e.series_id
			FROM episodes e
			WHERE e.content_id >= (
				SELECT min(first_el.episode_id)
				FROM episode_libraries first_el
				WHERE first_el.episode_id >= series.id_from AND first_el.episode_id < series.id_to
			  )
			  AND e.content_id < series.id_to
			  AND EXISTS (
				SELECT 1 FROM episode_libraries el
				WHERE el.episode_id = e.content_id
				  AND el.episode_id >= series.id_from AND el.episode_id < series.id_to
			  )
			ORDER BY e.content_id
			OFFSET 0
		) linked
		WHERE linked.series_id = series.series_key
		UNION ALL
		SELECT unanchored.series_key, unanchored.episode_id FROM unanchored
	), watch AS MATERIALIZED (
		SELECT w.media_item_id, bool_or(w.watched) AS watched, bool_or(w.resumable) AS resumable
		FROM (
			SELECT r.media_item_id, r.watched, r.resumable, r.stamped_at
			FROM series
			CROSS JOIN LATERAL (
				SELECT p.media_item_id, p.completed AS watched, p.position_seconds > 0 AS resumable, p.updated_at AS stamped_at
				FROM user_watch_progress p
				WHERE p.user_id = $1 AND p.profile_id = $2
				  AND p.media_item_id >= series.id_from AND p.media_item_id < series.id_to
				UNION ALL
				(SELECT DISTINCT ON (h.media_item_id) h.media_item_id, TRUE, FALSE, h.watched_at
				FROM user_watch_history h
				WHERE h.user_id = $1 AND h.profile_id = $2
				  AND h.media_item_id >= series.id_from AND h.media_item_id < series.id_to
				  AND h.completed
				ORDER BY h.media_item_id, h.watched_at DESC)
				OFFSET 0
			) r
			UNION ALL
			SELECT r.media_item_id, r.watched, r.resumable, r.stamped_at
			FROM unanchored
			CROSS JOIN LATERAL (
				SELECT p.media_item_id, p.completed AS watched, p.position_seconds > 0 AS resumable, p.updated_at AS stamped_at
				FROM user_watch_progress p
				WHERE p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = unanchored.episode_id
				UNION ALL
				(SELECT h.media_item_id, TRUE, FALSE, h.watched_at
				FROM user_watch_history h
				WHERE h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = unanchored.episode_id
				  AND h.completed
				ORDER BY h.watched_at DESC
				LIMIT 1)
				OFFSET 0
			) r
		) w
		WHERE NOT COALESCE(w.stamped_at <= (
			SELECT hh.hidden_before FROM user_history_hidden_items hh
			WHERE hh.user_id = $1 AND hh.profile_id = $2 AND hh.media_item_id = w.media_item_id
		), FALSE)
		GROUP BY w.media_item_id
	)
	SELECT available.series_key,
		count(*)::int,
		count(*) FILTER (WHERE watch.watched)::int,
		count(*) FILTER (WHERE NOT watch.watched AND watch.resumable)::int
	FROM available
	LEFT JOIN watch ON watch.media_item_id = available.episode_id
	GROUP BY available.series_key`

// querySeriesWatchCounts runs seriesWatchCountsSQL on the connection's generic
// plan. Planning it takes 5-10 ms, and every read in it is a per-series or
// per-row seek whatever the page size or profile, so one plan suits every
// call.
func (s *PostgresUserStore) querySeriesWatchCounts(ctx context.Context, profileID string, seriesIDs []string) (map[string]userstore.SeriesWatchCounts, error) {
	result := make(map[string]userstore.SeriesWatchCounts, len(seriesIDs))
	err := readtx.Query(ctx, s.pool, seriesWatchCountsSQL, []any{s.userID, profileID, seriesIDs}, func(rows pgx.Rows) error {
		return scanEpisodeWatchCounts(rows, result)
	}, readtx.GenericPlan)
	if err != nil {
		return nil, fmt.Errorf("aggregating series watch counts: %w", err)
	}
	return result, nil
}

// SeriesPlayCounts is SeriesEpisodeRollupStore's plays rollup. It counts the
// plays catalog's seriesPlaysJoin sorts by, for the series on one page, and in
// the same shape: grouped per episode, rather than looking up history for each
// progress row.
func (s *PostgresUserStore) SeriesPlayCounts(ctx context.Context, profileID string, seriesIDs []string) (map[string]int, error) {
	result := make(map[string]int, len(seriesIDs))
	if len(seriesIDs) == 0 {
		return result, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT per_episode.series_id, SUM(per_episode.plays)::int
		FROM (
			SELECT e.series_id, GREATEST(COUNT(*) FILTER (WHERE played.in_history), 1) AS plays
			FROM episodes e
			JOIN (
				SELECT h.media_item_id, TRUE AS in_history
				FROM user_watch_history h
				WHERE h.user_id = $1
				  AND h.profile_id = $2
				  AND h.completed = TRUE`+completedHistoryVisibleSQL+`
				UNION ALL
				SELECT p.media_item_id, FALSE
				FROM user_watch_progress p
				WHERE p.user_id = $1
				  AND p.profile_id = $2
				  AND p.completed = TRUE
				  AND `+visibleProgressSQL("p")+`
			) played ON played.media_item_id = e.content_id
			WHERE e.series_id = ANY($3::text[])
			GROUP BY e.series_id, e.content_id
		) per_episode
		GROUP BY per_episode.series_id`, s.userID, profileID, seriesIDs)
	if err != nil {
		return nil, fmt.Errorf("counting series plays: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var seriesID string
		var plays int
		if err := rows.Scan(&seriesID, &plays); err != nil {
			return nil, fmt.Errorf("scanning series play count: %w", err)
		}
		result[seriesID] = plays
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating series play counts: %w", err)
	}
	return result, nil
}

package catalog

import "fmt"

// nextUpAnchorsSQL returns the anchors CTE. When enableRewatching is false it
// returns nextUpAnchorsCTE unchanged; when true it also projects the anchor
// episode's content ID and resume position (taking the relocated regular
// episode when a special moved the anchor, or NULL when only specials have
// been watched so specials never initiate a regular-season rewatch).
func nextUpAnchorsSQL(enableRewatching bool) string {
	if !enableRewatching {
		return nextUpAnchorsCTE
	}
	return `,
		anchors AS (
			SELECT
				ce.series_id,
				ce.updated_at,
				COALESCE(regular.season_number, ce.season_number) AS season_number,
				COALESCE(regular.episode_number, ce.episode_number) AS episode_number,
				regular.season_number IS NOT NULL AS moved,
				CASE
					WHEN regular.season_number IS NULL THEN ce.updated_at
					ELSE COALESCE(regular.completed_at, '-infinity'::timestamptz)
				END AS anchored_at,
				CASE
					WHEN regular.season_number IS NULL THEN ce.media_item_id
					ELSE regular.media_item_id
				END AS anchor_media_item_id,
				CASE
					WHEN regular.season_number IS NULL THEN ce.position_seconds
					ELSE COALESCE(regular.position_seconds, 0)
				END AS anchor_position_seconds
			FROM completed_episodes ce
			LEFT JOIN LATERAL (
				SELECT
					COALESCE(done.season_number, 0) AS season_number,
					COALESCE(done.episode_number, 2147483647) AS episode_number,
					done.updated_at AS completed_at,
					done.media_item_id,
					done.position_seconds
				FROM episodes e_reg
				LEFT JOIN LATERAL (
					SELECT e_d.season_number, e_d.episode_number, uwp_d.updated_at,
					       uwp_d.media_item_id, uwp_d.position_seconds
					FROM episodes e_d
					JOIN user_watch_progress uwp_d
					  ON uwp_d.media_item_id = e_d.content_id
					 AND uwp_d.user_id = $1
					 AND uwp_d.profile_id = $2
					 AND uwp_d.completed = TRUE
					WHERE e_d.series_id = ce.series_id
					  AND e_d.season_number > 0
					  AND NOT EXISTS (
						  SELECT 1
						  FROM user_history_hidden_items hhi
						  WHERE hhi.user_id = uwp_d.user_id
						    AND hhi.profile_id = uwp_d.profile_id
						    AND hhi.media_item_id = uwp_d.media_item_id
						    AND uwp_d.updated_at <= hhi.hidden_before
					  )
					ORDER BY uwp_d.updated_at DESC, e_d.season_number DESC, e_d.episode_number DESC
					LIMIT 1
				) done ON true
				WHERE ce.season_number = 0
				  AND e_reg.series_id = ce.series_id
				  AND e_reg.season_number > 0
				LIMIT 1
			) regular ON true
		)`
}

// rewatchAnchorHistorySQL returns a subquery selecting the newest visible
// genuine rewatch completion time (watched_at) for anchorMediaIDExpr.
//
// A completion qualifies when it came from playback, manual mark, or Jellyfin
// compat AND the same episode already had an earlier visible completed play in
// watch history (not hidden behind user_history_hidden_items). That prevents
// bulk-marking an unwatched episode, importing out-of-order history, watching a
// skipped earlier episode for the first time, or clearing an abandoned resume
// position from initiating a rewatch.
func rewatchAnchorHistorySQL(userArg, profileArg, anchorMediaIDExpr string) string {
	return fmt.Sprintf(`SELECT h.watched_at
			FROM user_watch_history h
			WHERE h.user_id = %[1]s
			  AND h.profile_id = %[2]s
			  AND h.media_item_id = %[3]s
			  AND h.completed = TRUE
			  AND h.source IN ('playback', 'manual', 'jellycompat')
			  AND NOT EXISTS (
				  SELECT 1
				  FROM user_history_hidden_items hhi
				  WHERE hhi.user_id = h.user_id
				    AND hhi.profile_id = h.profile_id
				    AND hhi.media_item_id = h.media_item_id
				    AND h.watched_at <= hhi.hidden_before
			  )
			  AND EXISTS (
				  SELECT 1
				  FROM user_watch_history h_prev
				  WHERE h_prev.user_id = h.user_id
				    AND h_prev.profile_id = h.profile_id
				    AND h_prev.media_item_id = h.media_item_id
				    AND h_prev.completed = TRUE
				    AND h_prev.id <> h.id
				    AND h_prev.watched_at <= h.watched_at
				    AND NOT EXISTS (
					    SELECT 1
					    FROM user_history_hidden_items hhi_prev
					    WHERE hhi_prev.user_id = h_prev.user_id
					      AND hhi_prev.profile_id = h_prev.profile_id
					      AND hhi_prev.media_item_id = h_prev.media_item_id
					      AND h_prev.watched_at <= hhi_prev.hidden_before
				    )
			  )
			ORDER BY h.watched_at DESC
			LIMIT 1`, userArg, profileArg, anchorMediaIDExpr)
}

// rewatchSuccessorEligibilitySQL returns the WHERE predicates that validate an
// already-selected immediate successor (immIDExpr) against anchor_play.watched_at
// and confirm no other episode in the scope has a newer visible completion.
func rewatchSuccessorEligibilitySQL(userArg, profileArg, immIDExpr, anchorIDExpr, seriesExpr, scopeFilterSQL, seasonGateSQL string) string {
	return fmt.Sprintf(`NOT EXISTS (
						  SELECT 1 FROM user_watch_progress uwp2
						  WHERE uwp2.user_id = %[1]s
						    AND uwp2.profile_id = %[2]s
						    AND uwp2.media_item_id = %[3]s
						    AND uwp2.position_seconds > 0
					  )
					  AND NOT EXISTS (
						  SELECT 1 FROM user_watch_progress uwp2
						  WHERE uwp2.user_id = %[1]s
						    AND uwp2.profile_id = %[2]s
						    AND uwp2.media_item_id = %[3]s
						    AND uwp2.completed = TRUE
						    AND NOT EXISTS (
							    SELECT 1 FROM user_history_hidden_items hhi2
							    WHERE hhi2.user_id = uwp2.user_id
							      AND hhi2.profile_id = uwp2.profile_id
							      AND hhi2.media_item_id = uwp2.media_item_id
							      AND uwp2.updated_at <= hhi2.hidden_before
						    )
						    AND date_trunc('second', uwp2.updated_at) >= date_trunc('second', anchor_play.watched_at)
					  )
					  AND NOT EXISTS (
						  SELECT 1 FROM user_watch_history h2
						  WHERE h2.user_id = %[1]s
						    AND h2.profile_id = %[2]s
						    AND h2.media_item_id = %[3]s
						    AND h2.completed = TRUE
						    AND NOT EXISTS (
							    SELECT 1 FROM user_history_hidden_items hhi2
							    WHERE hhi2.user_id = h2.user_id
							      AND hhi2.profile_id = h2.profile_id
							      AND hhi2.media_item_id = h2.media_item_id
							      AND h2.watched_at <= hhi2.hidden_before
						    )
						    AND date_trunc('second', h2.watched_at) >= date_trunc('second', anchor_play.watched_at)
					  )
					  AND NOT EXISTS (
						  SELECT 1 FROM episodes e_other
						  JOIN user_watch_progress uwp_other
						    ON uwp_other.media_item_id = e_other.content_id
						   AND uwp_other.user_id = %[1]s
						   AND uwp_other.profile_id = %[2]s
						   AND uwp_other.completed = TRUE
						  WHERE e_other.series_id = %[5]s
						    %[6]s
						    AND e_other.content_id <> %[4]s
						    AND %[7]s
						    AND NOT EXISTS (
							    SELECT 1 FROM user_history_hidden_items hhi_o
							    WHERE hhi_o.user_id = uwp_other.user_id
							      AND hhi_o.profile_id = uwp_other.profile_id
							      AND hhi_o.media_item_id = uwp_other.media_item_id
							      AND uwp_other.updated_at <= hhi_o.hidden_before
						    )
						    AND date_trunc('second', uwp_other.updated_at) > date_trunc('second', anchor_play.watched_at)
					  )`, userArg, profileArg, immIDExpr, anchorIDExpr, seriesExpr, scopeFilterSQL, seasonGateSQL)
}

// nextUpSuccessorLateralSQL returns the JOIN LATERAL clause that picks one
// series' next-up episode after anchor es. With enableRewatching off it keeps
// the unwatched-only query verbatim. With enableRewatching on it tries the
// unwatched episode first (so an unfinished series never regresses when an
// earlier episode is revisited) and falls back to the immediate next accessible
// episode only when every accessible episode in the series is visibly completed
// and the anchor's latest completion is a genuine rewatch newer than that
// immediate successor and the rest of the series.
func nextUpSuccessorLateralSQL(enableRewatching bool, tier0PlayableSQL, unwatchedPlayableSQL string) string {
	const unwatchedBody = `SELECT e2.content_id, e2.series_id, e2.season_number, e2.episode_number
			FROM episodes e2
			WHERE e2.series_id = es.series_id
			  AND (e2.season_number, e2.episode_number) > (es.season_number, es.episode_number)
			  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = e2.content_id AND mf.missing_since IS NULL)
			  AND NOT EXISTS (
				  SELECT 1 FROM user_watch_progress uwp2
				  WHERE uwp2.user_id = $1
				    AND uwp2.profile_id = $2
				    AND uwp2.media_item_id = e2.content_id
				    AND (uwp2.completed = TRUE OR uwp2.position_seconds > 0)
			  )
			ORDER BY e2.season_number, e2.episode_number
			LIMIT 1`
	if !enableRewatching {
		return "JOIN LATERAL (\n\t\t\t" + unwatchedBody + "\n\t\t) next_ep ON true"
	}
	eligibility := rewatchSuccessorEligibilitySQL(
		"$1", "$2", "imm.content_id", "es.anchor_media_item_id", "es.series_id", "",
		"(e_other.season_number > 0 OR es.season_number = 0)",
	)
	return fmt.Sprintf(`JOIN LATERAL (
			SELECT candidate.content_id, candidate.series_id, candidate.season_number, candidate.episode_number
			FROM (
				(
					SELECT e2.content_id, e2.series_id, e2.season_number, e2.episode_number,
					       CASE WHEN %s THEN 0 ELSE 2 END AS tier
					FROM episodes e2
					WHERE e2.series_id = es.series_id
					  AND (e2.season_number, e2.episode_number) > (es.season_number, es.episode_number)
					  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = e2.content_id AND mf.missing_since IS NULL)
					  AND NOT EXISTS (
						  SELECT 1 FROM user_watch_progress uwp2
						  WHERE uwp2.user_id = $1
						    AND uwp2.profile_id = $2
						    AND uwp2.media_item_id = e2.content_id
						    AND (uwp2.completed = TRUE OR uwp2.position_seconds > 0)
					  )
					ORDER BY e2.season_number, e2.episode_number
					LIMIT 1
				)
				UNION ALL
				(
					SELECT imm.content_id, imm.series_id, imm.season_number, imm.episode_number, 1 AS tier
					FROM (SELECT 1) seed
					CROSS JOIN LATERAL (
						%s
					) anchor_play
					CROSS JOIN LATERAL (
						SELECT e2.content_id, e2.series_id, e2.season_number, e2.episode_number
						FROM episodes e2
						WHERE e2.series_id = es.series_id
						  AND (e2.season_number, e2.episode_number) > (es.season_number, es.episode_number)
						  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = e2.content_id AND mf.missing_since IS NULL)
						ORDER BY e2.season_number, e2.episode_number
						LIMIT 1
					) imm
					WHERE es.anchor_media_item_id IS NOT NULL
					  AND es.anchor_position_seconds = 0
					  AND NOT EXISTS (
						  SELECT 1 FROM episodes e_unw
						  WHERE e_unw.series_id = es.series_id
						    AND (e_unw.season_number > 0 OR es.season_number = 0)
						    AND %s
						    AND NOT EXISTS (
							    SELECT 1 FROM user_watch_progress uwp_u
							    WHERE uwp_u.user_id = $1
							      AND uwp_u.profile_id = $2
							      AND uwp_u.media_item_id = e_unw.content_id
							      AND uwp_u.completed = TRUE
							      AND NOT EXISTS (
								      SELECT 1 FROM user_history_hidden_items hhi_u
								      WHERE hhi_u.user_id = uwp_u.user_id
								        AND hhi_u.profile_id = uwp_u.profile_id
								        AND hhi_u.media_item_id = uwp_u.media_item_id
								        AND uwp_u.updated_at <= hhi_u.hidden_before
							      )
						    )
					  )
					  AND %s
				)
			) candidate
			ORDER BY candidate.tier, candidate.season_number, candidate.episode_number
			LIMIT 1
		) next_ep ON true`, tier0PlayableSQL, rewatchAnchorHistorySQL("$1", "$2", "es.anchor_media_item_id"), unwatchedPlayableSQL, eligibility)
}

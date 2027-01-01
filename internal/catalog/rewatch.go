package catalog

import (
	"fmt"
	"strings"
)

// rewatchSQL renders the rules a profile with ui.next_up_rewatch on adds to
// Next Up and to series and season play targets, so both pick the same
// episode. They cover regular episodes only, and like a first watch they step
// to the next episode with a file of its own: one that only a multi-episode
// file spans was seen with that file's first episode.
//
// user, profile and series are SQL for the acting profile and the series. file
// is the condition on media_files mf for a file the viewer can play, and inScope
// one on an episodes alias.
type rewatchSQL struct {
	user, profile, series, file string
	inScope                     func(alias string) string
}

func (r rewatchSQL) hasFile(episodeID string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = %s AND %s)`, episodeID, r.file)
}

// finished reads alias "done", the profile's visible completion of episodeID.
// OFFSET 0 keeps the lookup on the progress primary key; the completed-history
// index would read the whole history for each episode.
func (r rewatchSQL) finished(episodeID string) string {
	return fmt.Sprintf(`(
			SELECT p.updated_at
			FROM user_watch_progress p
			WHERE p.user_id = %[1]s AND p.profile_id = %[2]s AND p.media_item_id = %[3]s
			  AND p.completed IS TRUE
			  AND NOT EXISTS (
				  SELECT 1 FROM user_history_hidden_items hhi
				  WHERE hhi.user_id = p.user_id AND hhi.profile_id = p.profile_id
				    AND hhi.media_item_id = p.media_item_id AND p.updated_at <= hhi.hidden_before
			  )
			OFFSET 0
		) done`, r.user, r.profile, episodeID)
}

// unfinished holds while the scope has an episode to watch for the first time.
func (r rewatchSQL) unfinished() string {
	return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM episodes ep
			WHERE ep.series_id = %s AND %s
			  AND NOT EXISTS (SELECT 1 FROM %s)
			  AND %s
		)`, r.series, r.inScope("ep"), r.finished("ep.content_id"), r.hasFile("ep.content_id"))
}

// superseded holds when the regular episode given was paused at updatedAt and a
// later one was finished since: Continue Watching's rule for a resume point the
// viewer moved past.
func (r rewatchSQL) superseded(episode, updatedAt string) string {
	return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM episodes ep CROSS JOIN LATERAL %[1]s
			WHERE ep.series_id = %[2]s AND %[3]s AND %[4]s.season_number > 0
			  AND (ep.season_number, ep.episode_number) > (%[4]s.season_number, %[4]s.episode_number)
			  AND done.updated_at > %[5]s
		)`, r.finished("ep.content_id"), r.series, r.inScope("ep"), episode, updatedAt)
}

// next selects the episode after anchor, a subquery for the episode the profile
// finished last, when that was a replay in a scope with nothing left to watch
// for the first time. Watch history tells a replay from a first play: marking a
// show watched, importing history, clearing a resume point or going back to a
// skipped episode also makes an episode the newest without replaying it. An
// episode finished since the replay means the newest change was no play. The
// last check reads the whole show, so it waits for the replay it compares to:
// few finished shows have one.
func (r rewatchSQL) next(anchor string) string {
	played := func(alias string) string {
		return fmt.Sprintf(`%[3]s.user_id = %[1]s AND %[3]s.profile_id = %[2]s
				  AND %[3]s.media_item_id = anchor.content_id AND %[3]s.completed = TRUE
				  AND NOT EXISTS (
					  SELECT 1 FROM user_history_hidden_items hhi
					  WHERE hhi.user_id = %[1]s AND hhi.profile_id = %[2]s
					    AND hhi.media_item_id = anchor.content_id AND %[3]s.watched_at <= hhi.hidden_before
				  )`, r.user, r.profile, alias)
	}
	return fmt.Sprintf(`SELECT following.content_id, following.series_id, following.season_number, following.episode_number
			FROM %[1]s anchor
			CROSS JOIN LATERAL (
				SELECT play.watched_at
				FROM user_watch_history play
				WHERE %[2]s
				  AND play.source IN ('playback', 'manual', 'jellycompat')
				  AND EXISTS (
					  SELECT 1 FROM user_watch_history earlier
					  WHERE %[3]s
					    AND earlier.id <> play.id AND earlier.watched_at <= play.watched_at
				  )
				ORDER BY play.watched_at DESC
				LIMIT 1
			) replay
			CROSS JOIN LATERAL (
				SELECT ep.content_id, ep.series_id, ep.season_number, ep.episode_number
				FROM episodes ep
				WHERE ep.series_id = %[4]s AND %[5]s
				  AND (ep.season_number, ep.episode_number) > (anchor.season_number, anchor.episode_number)
				  AND %[6]s
				ORDER BY ep.season_number, ep.episode_number
				LIMIT 1
			) following
			WHERE NOT EXISTS (
				  SELECT 1 FROM episodes ep LEFT JOIN LATERAL %[7]s ON TRUE
				  WHERE ep.series_id = %[4]s AND %[5]s
				    AND CASE WHEN done.updated_at IS NULL THEN %[6]s
				        ELSE ep.content_id <> anchor.content_id
				         AND date_trunc('second', done.updated_at) > date_trunc('second', replay.watched_at) END
			  )`,
		anchor, played("play"), played("earlier"), r.series, r.inScope("ep"), r.hasFile("ep.content_id"),
		r.finished("ep.content_id"))
}

// nextUpRewatchSQL is the rewatch rules for a series' regular episodes, as the
// viewer can play them.
func nextUpRewatchSQL(series string, access AccessFilter, bind func(any) int) rewatchSQL {
	file := append([]string{playableFileExists}, mediaFileAccessConditions("mf", access, bind)...)
	return rewatchSQL{
		user: "$1", profile: "$2", series: series, file: strings.Join(file, " AND "),
		inScope: func(alias string) string { return alias + ".season_number > 0" },
	}
}

// nextUpWithRewatchSQL is nextUpUnwatchedSQL, or for a series the viewer has
// nothing new to watch in, the episode after the one the profile replayed
// last. At most one of the two has a row. An episode with a resume point is a
// Continue Watching card already, so neither side returns one.
func nextUpWithRewatchSQL(access AccessFilter, bind func(any) int) string {
	// OFFSET 0 keeps the lookup by episode. Before a new server's statistics
	// exist, a plain join reads the profile's whole progress for each series.
	paused := func(episodeID string) string {
		return fmt.Sprintf(`EXISTS (
				SELECT 1 FROM user_watch_progress uwp
				WHERE uwp.user_id = $1 AND uwp.profile_id = $2
				  AND uwp.media_item_id = %s AND uwp.position_seconds > 0
				OFFSET 0
			)`, episodeID)
	}
	return fmt.Sprintf(`SELECT unwatched.* FROM (%s) unwatched WHERE %s
			UNION ALL
			SELECT rewatched.* FROM (%s) rewatched WHERE NOT %s`,
		nextUpUnwatchedSQL, episodePlayableSQL("unwatched.content_id", access, bind),
		nextUpRewatchSQL("es.series_id", access, bind).next(`(
				SELECT e.content_id, e.season_number, e.episode_number
				FROM episodes e
				WHERE e.series_id = es.series_id AND e.season_number > 0
				  AND e.season_number = es.season_number AND e.episode_number = es.episode_number
				  AND NOT `+paused("e.content_id")+`
			)`), paused("rewatched.content_id"))
}

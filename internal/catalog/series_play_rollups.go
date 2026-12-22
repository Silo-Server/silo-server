package catalog

import "fmt"

// Plays and resume points are stored under the episode's content ID, so a
// series row never matches them directly. The fragments below credit them to
// the series. None of them depends on the catalog row being tested, so the
// profile's plays are not read again for every title. Each applies the
// profile's hide cutoff to the episode, the item a history removal or a mark
// unwatched names.

// seriesInProgressClause is the in_progress rule for a scope that can hold a
// series. A title matches through its own resume point, as
// buildInProgressClause has it, and a series through an available episode's:
// the episodes SeriesWatchCounts counts as in progress, plus a watched episode
// the profile is part way through again.
//
// A show between episodes does not count: with one episode finished and the
// next not started, there is no resume point, so the series is not in progress
// however many episodes are left.
//
// A stored collection that can hold season rows credits an episode to its
// season as well.
//
// The IDs come from an uncorrelated IN rather than an OR of correlated EXISTS,
// which PostgreSQL would evaluate for every catalog row. No branch yields a
// NULL ID, so NOT IN is safe for the negated rule.
func (qb *QueryBuilder) seriesInProgressClause(value bool) string {
	qb.args = append(qb.args, qb.userID, qb.profileID)
	resumable := fmt.Sprintf(`uwp.user_id = $%[1]d
		  AND uwp.profile_id = $%[2]d
		  AND uwp.position_seconds > 0
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = $%[1]d
			  AND hhi.profile_id = $%[2]d
			  AND hhi.media_item_id = uwp.media_item_id
			  AND uwp.updated_at <= hhi.hidden_before
		  )`, qb.argIdx, qb.argIdx+1)
	qb.argIdx += 2
	seasons := ""
	if qb.readsSeasonMembers() {
		// season_id is NULL for an episode without a season row.
		seasons = fmt.Sprintf(`
		UNION ALL
		SELECT episodes.season_id
		FROM user_watch_progress uwp
		JOIN episodes ON episodes.content_id = uwp.media_item_id
		WHERE %[1]s
		  AND %[2]s
		  AND episodes.season_id IS NOT NULL`, resumable, episodeAvailabilityPredicate)
	}
	operator := "IN"
	if !value {
		operator = "NOT IN"
	}
	return fmt.Sprintf(`%[1]s.content_id %[2]s (
		SELECT uwp.media_item_id
		FROM user_watch_progress uwp
		WHERE %[3]s
		UNION ALL
		SELECT episodes.series_id
		FROM user_watch_progress uwp
		JOIN episodes ON episodes.content_id = uwp.media_item_id
		WHERE %[3]s
		  AND %[4]s%[5]s
	)`, qb.alias, operator, resumable, episodeAvailabilityPredicate, seasons)
}

// episodeParent is the kind of row an episode's plays are added up under.
type episodeParent string

const (
	seriesParent episodeParent = "series"
	seasonParent episodeParent = CollectionMemberSeason
)

// column is the episodes column naming the parent.
func (p episodeParent) column() string { return string(p) + "_id" }

// playsJoin and progressJoin name the joins a sort reads the parent's sums from.
func (p episodeParent) playsJoin() string    { return "sort_" + string(p) + "_plays" }
func (p episodeParent) progressJoin() string { return "sort_" + string(p) + "_progress" }

// episodeParents are the parents the plays and progress sorts credit: a series
// where the scope can hold one, and a season only for a stored collection's
// mixed members, so every other query leaves the second join out.
func (qb *QueryBuilder) episodeParents() []episodeParent {
	var parents []episodeParent
	if MediaScopeMatchesItemType(qb.mediaScope, "series") {
		parents = append(parents, seriesParent)
	}
	if qb.readsSeasonMembers() {
		parents = append(parents, seasonParent)
	}
	return parents
}

// episodePlaysJoin counts the plays of each series (or season) for
// playsSortPlan: the sum of its episodes' plays, so three episodes watched
// once are three plays. An episode's plays are counted as playsSortPlan counts a title's: its visible
// finished history rows, or one for a finished progress row without any.
// userstore.SeriesEpisodeRollupStore's SeriesPlayCounts and SeasonPlayCounts
// must count the same plays, since a card shows its number.
//
// History and progress are read once each and combined by grouping on the
// episode, where every group has a play, so one without history counts as one.
// Asking of each progress row whether the episode has history (NOT EXISTS)
// gives the same count, but a planner that expects little history may then
// rescan all of the profile's for every progress row. Both groupings follow
// the join to episodes, whose statistics help the planner judge their size.
func (qb *QueryBuilder) episodePlaysJoin(parent episodeParent) string {
	return fmt.Sprintf(
		`LEFT JOIN (
			SELECT per_episode.%[5]s AS content_id, SUM(per_episode.plays)::bigint AS play_count
			FROM (
				SELECT ep.%[5]s, GREATEST(COUNT(*) FILTER (WHERE played.in_history), 1) AS plays
				FROM (
					SELECT uwh.media_item_id, TRUE AS in_history
					FROM user_watch_history uwh
					WHERE uwh.user_id = $%[1]d
					  AND uwh.profile_id = $%[2]d
					  AND uwh.completed = TRUE
					  AND %[4]s
					UNION ALL
					SELECT uwp.media_item_id, FALSE
					FROM user_watch_progress uwp
					LEFT JOIN user_history_hidden_items hhi
						ON hhi.user_id = $%[1]d
					   AND hhi.profile_id = $%[2]d
					   AND hhi.media_item_id = uwp.media_item_id
					WHERE uwp.user_id = $%[1]d
					  AND uwp.profile_id = $%[2]d
					  AND uwp.completed = TRUE
					  AND (hhi.media_item_id IS NULL OR uwp.updated_at > hhi.hidden_before)
				) played
				JOIN episodes ep ON ep.content_id = played.media_item_id
				GROUP BY ep.%[5]s, ep.content_id
			) per_episode
			GROUP BY per_episode.%[5]s
		) %[6]s ON %[6]s.content_id = %[3]s.content_id`,
		qb.argIdx, qb.argIdx+1, qb.alias, HistoryCountsAsWatchedSQL("uwh"), parent.column(), parent.playsJoin(),
	)
}

// episodeProgressJoin gives each series (or season) the profile is part way
// through its watched share for progressSortPlan: watched episodes over
// available ones, by the counts of userstore.SeriesWatchCounts, whose
// ProgressRatio a card shows. An episode part way through starts its series
// but adds nothing to the share, so a series with no episode finished is at 0.
// A finished series has no ratio, like a finished movie, which keeps no resume
// point.
//
// The profile's rows are read once and grouped by title, before the join to
// episodes, so an episode with both history and progress is looked up once.
// The planner has no statistics for that grouping and expects few titles,
// which favors looking each up by key in episodes and episode_libraries. That
// stays linear in the profile's rows however many there turn out to be.
//
// Available episodes are then counted for the started series alone. The count
// is a LATERAL aggregate, which PostgreSQL can only run once per series,
// through an index on episodes(series_id) or episodes(season_id); joined
// freely it could become an aggregate over every episode in the catalog.
func (qb *QueryBuilder) episodeProgressJoin(parent episodeParent) string {
	return fmt.Sprintf(
		`LEFT JOIN (
			SELECT started.%[6]s AS content_id,
				CASE
					WHEN started.watched < available.total
					THEN started.watched::double precision / available.total
				END AS progress_ratio
			FROM (
				SELECT episodes.%[6]s, COUNT(*) FILTER (WHERE seen.watched) AS watched
				FROM (
					SELECT played.media_item_id, BOOL_OR(played.watched) AS watched
					FROM (
						SELECT uwh.media_item_id, TRUE AS watched
						FROM user_watch_history uwh
						WHERE uwh.user_id = $%[1]d
						  AND uwh.profile_id = $%[2]d
						  AND uwh.completed = TRUE
						  AND %[4]s
						UNION ALL
						SELECT uwp.media_item_id, uwp.completed
						FROM user_watch_progress uwp
						LEFT JOIN user_history_hidden_items hhi
							ON hhi.user_id = $%[1]d
						   AND hhi.profile_id = $%[2]d
						   AND hhi.media_item_id = uwp.media_item_id
						WHERE uwp.user_id = $%[1]d
						  AND uwp.profile_id = $%[2]d
						  AND (uwp.completed = TRUE OR uwp.position_seconds > 0)
						  AND (hhi.media_item_id IS NULL OR uwp.updated_at > hhi.hidden_before)
					) played
					GROUP BY played.media_item_id
				) seen
				JOIN episodes ON episodes.content_id = seen.media_item_id
				WHERE %[5]s
				GROUP BY episodes.%[6]s
			) started
			CROSS JOIN LATERAL (
				SELECT COUNT(*) AS total
				FROM episodes
				WHERE episodes.%[6]s = started.%[6]s
				  AND %[5]s
			) available
		) %[7]s ON %[7]s.content_id = %[3]s.content_id`,
		qb.argIdx, qb.argIdx+1, qb.alias, HistoryCountsAsWatchedSQL("uwh"), episodeAvailabilityPredicate, parent.column(), parent.progressJoin(),
	)
}

// seriesNotPlayedSQL keeps, for alias mi, every title that is not a series and
// each series the viewer has not played. userArg and profileArg are the
// viewer's placeholders. conditions ("AND ..." over the episode plays, alias
// uwh) limits which plays count, and having ("HAVING ...") how many it takes;
// either may be empty.
//
// NOT IN rather than NOT EXISTS, so that PostgreSQL reads the history once
// into a hash and still walks the weighted-rating index in order up to the
// row limit: an anti-join would lose that order, or repeat the read per title.
// series_id is NOT NULL, so NOT IN is safe. The type test skips the read when
// no series is a candidate, as in a movie library.
func seriesNotPlayedSQL(userArg, profileArg int, conditions, having string) string {
	return fmt.Sprintf(`(mi.type <> 'series' OR mi.content_id NOT IN (
		SELECT ep.series_id
		FROM user_watch_history uwh
		JOIN episodes ep ON ep.content_id = uwh.media_item_id
		WHERE uwh.user_id = $%d
		  AND uwh.profile_id = $%d
		  AND %s
		  %s
		GROUP BY ep.series_id
		%s
	))`, userArg, profileArg, HistoryCountsAsWatchedSQL("uwh"), conditions, having)
}

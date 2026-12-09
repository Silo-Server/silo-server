package catalog

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// dateViewedStreamAlias names the relation a streamed date-viewed page
	// reads its titles from; see dateViewedStreamSource.
	dateViewedStreamAlias = "sort_viewed"
	queryMatchAll         = "all"
	queryOpIs             = "is"
	mediaScopeManga       = "manga"
)

// leafCompletionScopes are the scopes whose watched rule userStateCompletionClause
// answers with videoLeafCompletionSQL.
var leafCompletionScopes = []string{playableTypeMovie, detailTypeEpisode, detailTypeAudiobook, mediaScopeManga}

// WithDateViewedStream renders a date_viewed sort as the play stream of
// dateViewedStreamSource instead of joins onto the catalog, and the watched
// rule as a per-row recheck. Only buildPreviewPagePlan sets it, after
// streamsDateViewed accepted the definition.
func (qb *QueryBuilder) WithDateViewedStream() *QueryBuilder {
	qb.dateViewedStream = true
	return qb
}

// WithPerRowCompletion keeps the watched rule in its correlated per-row form
// in every scope. buildPreviewPagePlan sets it for an executor whose source
// already limits the rows to a candidate set, such as a search's candidates or
// a collection's members. There the array of userStateCompletedClause would
// still read the whole history, and PostgreSQL compares a row against a
// computed array one element at a time, so a few candidates are cheaper to
// probe one by one, as they were before the array form.
func (qb *QueryBuilder) WithPerRowCompletion() *QueryBuilder {
	qb.perRowCompletion = true
	return qb
}

// userStateCompletedClause is the watched-is-true predicate. In a leaf scope
// it lists the profile's finished plays once, as an array the row's content ID
// must be in, so PostgreSQL probes the catalog by primary key for those IDs.
// userStateCompletionClause's OR of two correlated EXISTS cannot become a
// join, so PostgreSQL ran it for every catalog row: 24 s for a profile with
// 3,600 finished episodes. The negated rule keeps userStateCompletionClause:
// NOT ANY over the array would compare every row against the whole array. A
// streamed date-viewed page lists only finished plays already, so there the
// predicate is the per-row form, a recheck of the page's few rows. Both forms
// bind the same two placeholders.
func (qb *QueryBuilder) userStateCompletedClause() string {
	if qb.dateViewedStream || qb.perRowCompletion || !slices.Contains(leafCompletionScopes, qb.mediaScope) {
		return qb.userStateCompletionClause()
	}
	qb.args = append(qb.args, qb.userID, qb.profileID)
	base := qb.argIdx
	qb.argIdx += 2
	return fmt.Sprintf(`%[3]s.content_id = ANY(ARRAY(
		SELECT uwp.media_item_id
		FROM user_watch_progress uwp
		WHERE uwp.user_id = $%[1]d
		  AND uwp.profile_id = $%[2]d
		  AND uwp.completed = TRUE
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = $%[1]d
			  AND hhi.profile_id = $%[2]d
			  AND hhi.media_item_id = uwp.media_item_id
			  AND uwp.updated_at <= hhi.hidden_before
		  )
		UNION ALL
		SELECT uwh.media_item_id
		FROM user_watch_history uwh
		WHERE uwh.user_id = $%[1]d
		  AND uwh.profile_id = $%[2]d
		  AND uwh.completed = TRUE
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = $%[1]d
			  AND hhi.profile_id = $%[2]d
			  AND hhi.media_item_id = uwh.media_item_id
			  AND uwh.watched_at <= hhi.hidden_before
		  )
	))`, base, base+1, qb.alias)
}

// dateViewedStreamSortPlan orders a streamed date-viewed page: the stream's
// play time, then title and content ID as dateViewedSortPlan breaks ties, so
// both list the same titles in the same order. The play time is never NULL,
// and leaving out NULLS LAST keeps the order the stream's indexes produce;
// NULLS LAST on a descending key would make PostgreSQL sort every play first.
func (qb *QueryBuilder) dateViewedStreamSortPlan(dir, titleExpr string) QuerySortPlan {
	expr := dateViewedStreamAlias + ".viewed_at"
	qb.cursorTerms = []queryCursorTerm{
		{expression: expr, descending: dir == cursorSQLDescending, notNull: true},
		{expression: titleExpr, nullsLast: true},
		{expression: qb.alias + ".content_id", nullsLast: true},
	}
	return QuerySortPlan{
		Source:  qb.dateViewedStreamSource(dir),
		Args:    []any{qb.userID, qb.profileID},
		OrderBy: fmt.Sprintf("ORDER BY %s %s, %s ASC, %s.content_id ASC", expr, dir, titleExpr, qb.alias),
	}
}

// dateViewedStreamSource lists each title the profile finished once, at its
// latest visible finished play, in play order: the date dateViewedSortPlan
// gives it. It merges the profile's history and its finished progress rows,
// each read in time order from its own index, and keeps a play only when it
// is finished, not hidden, and the title's latest; a progress row wins a tie
// with history at the same instant, and the higher history ID a tie between
// history rows. A page then reads a page's worth of plays instead of dating
// every finished title first.
//
// The SQL shape is load-bearing; the plan-shape test pins it:
//   - The history arm reads every play, finished or not. Requiring completed
//     there lets PostgreSQL pick the finished-plays index, which is not in
//     time order, and sort the whole history.
//   - The finish, hidden and latest-play checks sit in one NOT (... OR ...)
//     above the merge. Inside OR they stay per-row probes; as plain NOT
//     EXISTS PostgreSQL turns them into anti-joins over the whole history or
//     pushes them into the arms, both slower.
//   - The caller joins each play to the catalog through a LATERAL subquery
//     fenced with OFFSET 0 (see dateViewedStreamFrom).
func (qb *QueryBuilder) dateViewedStreamSource(dir string) string {
	return fmt.Sprintf(`(
		SELECT plays.content_id, plays.viewed_at
		FROM (
			(SELECT uwh.media_item_id AS content_id, uwh.watched_at AS viewed_at, uwh.completed, uwh.id AS history_id
			FROM user_watch_history uwh
			WHERE uwh.user_id = $%[1]d
			  AND uwh.profile_id = $%[2]d
			ORDER BY uwh.watched_at %[3]s)
			UNION ALL
			(SELECT uwp.media_item_id, uwp.updated_at, uwp.completed, NULL::text
			FROM user_watch_progress uwp
			WHERE uwp.user_id = $%[1]d
			  AND uwp.profile_id = $%[2]d
			  AND uwp.completed = TRUE
			ORDER BY uwp.updated_at %[3]s)
			ORDER BY viewed_at %[3]s
		) plays
		WHERE NOT (
			plays.completed IS NOT TRUE
			OR EXISTS (
				SELECT 1
				FROM user_history_hidden_items hhi
				WHERE hhi.user_id = $%[1]d
				  AND hhi.profile_id = $%[2]d
				  AND hhi.media_item_id = plays.content_id
				  AND plays.viewed_at <= hhi.hidden_before
			)
			OR EXISTS (
				SELECT 1
				FROM user_watch_progress newer_uwp
				WHERE newer_uwp.user_id = $%[1]d
				  AND newer_uwp.profile_id = $%[2]d
				  AND newer_uwp.media_item_id = plays.content_id
				  AND newer_uwp.completed = TRUE
				  AND (newer_uwp.updated_at > plays.viewed_at
					OR (newer_uwp.updated_at = plays.viewed_at AND plays.history_id IS NOT NULL))
			)
			OR EXISTS (
				SELECT 1
				FROM user_watch_history newer_uwh
				WHERE newer_uwh.user_id = $%[1]d
				  AND newer_uwh.profile_id = $%[2]d
				  AND newer_uwh.media_item_id = plays.content_id
				  AND newer_uwh.completed = TRUE
				  AND (newer_uwh.watched_at > plays.viewed_at
					OR (newer_uwh.watched_at = plays.viewed_at AND newer_uwh.id > plays.history_id))
			)
		)
	) %[4]s`, qb.argIdx, qb.argIdx+1, dir, dateViewedStreamAlias)
}

// dateViewedStreamFrom joins each streamed play to its row of baseRelation,
// which must be aliased mi. OFFSET 0 keeps the join a per-play primary-key
// lookup: without the fence PostgreSQL plans the catalog relation's joins
// together with the stream and reads the catalog first, tens of seconds.
func dateViewedStreamFrom(source, baseRelation string) string {
	return fmt.Sprintf(
		"FROM %s CROSS JOIN LATERAL (SELECT * FROM %s WHERE mi.content_id = %s.content_id OFFSET 0) mi",
		source, baseRelation, dateViewedStreamAlias,
	)
}

// streamQueryArgs has PostgreSQL plan a streamed date-viewed statement for
// each call's profile instead of reusing a connection's cached statement.
// After five calls a cached statement switches to a generic plan, which looks
// up each play's newer finished progress through the profile's completed
// progress index, not the primary key, and so reads the profile's whole
// finished progress once per play: on a 6,600-play profile, a page that
// reaches the end of the history took 4 s instead of 150 ms. Other plans pass
// args through.
func (p previewPagePlan) streamQueryArgs(pool *pgxpool.Pool, args []any) []any {
	if !p.streamsDateViewed {
		return args
	}
	return facetPlanArgs(pool, args)
}

// streamsDateViewed reports whether a page of def can read the play stream of
// dateViewedStreamSource: an episode page sorted by date viewed whose every
// row must be watched. Only those rows have a viewed date, so the stream holds
// every row the page can show. Other shapes keep the general plan.
//
// Movies stay on the general plan. The stream walks plays until a page of the
// scope's titles turns up, and most plays are episodes: on production a
// profile with 330,000 plays took 12.8 s to stream a page of movies, against
// 2.5 s on the general plan. An episode page runs the same risk for a profile
// that mostly watches movies.
func (e *QueryExecutor) streamsDateViewed(def QueryDefinition, scope string, access AccessFilter) bool {
	if e.GroupByWork || len(e.SourceOrder) > 0 || e.limitsCandidates(access) {
		return false
	}
	if !isEpisodeCatalogScope(scope) || access.UserID == 0 || strings.TrimSpace(access.ProfileID) == "" {
		return false
	}
	return NormalizeQuerySort(def.Sort).Field == querySortDateViewed && requiresWatched(def)
}

// limitsCandidates reports whether the rows are already limited to a candidate
// set: search candidates, collection members, a smart collection's own rules,
// or an access list of content IDs (nil means unrestricted). Such a query
// keeps the general plan, because the stream would read plays until it found
// a page of candidates, the whole history for a sparse set, and keeps the
// per-row watched rule. A source that only orders the scope, a section's See
// All order (SourceOrderOnly), limits nothing: its watched rule keeps the
// array, or every catalog row in scope would be probed one by one.
func (e *QueryExecutor) limitsCandidates(access AccessFilter) bool {
	if access.AllowedContentIDs != nil || e.SourceJoin != "" || e.SourceCTE != "" {
		return true
	}
	if e.SourceOrderOnly {
		return false
	}
	return e.SourceWhere != "" || len(e.SourceOrder) > 0
}

// requiresWatched reports whether every row def matches must satisfy watched
// is true: the rule sits in a group every row must match. It also refuses a
// last_watched rule, whose history CTE the streamed plan does not carry.
func requiresWatched(def QueryDefinition) bool {
	groups := make([]QueryGroup, 0, len(def.Groups))
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			if rule.Field == ruleFieldLastWatched {
				return false
			}
		}
		if len(group.Rules) > 0 {
			groups = append(groups, group)
		}
	}
	if def.Match != queryMatchAll && len(groups) > 1 {
		return false
	}
	for _, group := range groups {
		if group.Match != queryMatchAll && len(group.Rules) > 1 {
			continue
		}
		for _, rule := range group.Rules {
			if value, ok := rule.Value.(bool); ok && value && rule.Field == displayFilterFieldWatched && rule.Op == queryOpIs {
				return true
			}
		}
	}
	return false
}

package catalog

import (
	"fmt"
	"slices"
	"strings"
)

// A cursor page of episodes sorted by date added in one library joins that
// library's episode_libraries row, aliased sort_added. PostgreSQL prices the
// library and show tests beside that join as independent filters, expects
// almost no rows, and reads and sorts the whole library instead of walking the
// date-added index. Such a page takes one of two forms:
//
//   - shows-first, when every test of which episodes list reads the parent
//     series: list the shows that pass, count them, then read each show's
//     episodes when few pass, or walk the library by date when many do. The
//     walk stops after a stretch of the library, and each show is read after
//     all when it has not filled the page: the shows that pass may all sit at
//     the far end. Real counts pick the read, so an estimate cannot.
//   - single, otherwise: the general statement without the episode's
//     allowed-library test, which the sort join already is.
//
// Both are planned like any cached statement. A single page is not planned per
// run: where its condition passes most episodes, only a reused shared plan
// walks the date-added index, and a plan for the values sorts the library.

// pagesByDateAdded reports whether def is a cursor page sorted by date added
// in one library with no source of its own.
func (e *QueryExecutor) pagesByDateAdded(def QueryDefinition, libraryIDs []int) bool {
	return e.cursorPage && len(libraryIDs) == 1 && NormalizeQuerySort(def.Sort).Field == defaultSortField &&
		!e.GroupByWork && len(e.SourceOrder) == 0 && e.SourceCTE == "" && e.SourceJoin == "" && e.SourceWhere == ""
}

// episodeFewShows is the most shows a shows-first page reads show by show. Of
// 10, 100 and 1000, timed on a 70,000-episode library, 100 was fastest: each of
// the others made some filtered page several times slower.
const episodeFewShows = 100

// episodeShowRuleFields are the rule fields whose SQL reads only columns that
// episodeCatalogShowRelation projects. A field not listed here is taken to test
// the episode.
var episodeShowRuleFields = map[string]bool{
	facetGenre:            true,
	facetContentRating:    true,
	facetStudio:           true,
	facetNetwork:          true,
	facetCountry:          true,
	ruleFieldKeyword:      true,
	facetOriginalLanguage: true,
	ruleFieldStatus:       true,
	ruleFieldShowTitle:    true,
}

// episodeCatalogShowRelation is one row per series with the columns the tests of
// a show read, under the names and expressions episodeCatalogSelectBody gives
// them, so a test written for that relation answers the same here, NULLs
// included.
const episodeCatalogShowRelation = `(
	SELECT
		si.content_id AS episode_series_id,
		si.title AS episode_series_title,
		'episode'::text AS type,
		` + episodeCatalogShowRatingColumns + `,
		` + episodeCatalogShowFacetColumns + `,
		` + episodeCatalogShowStatusColumn + `
	FROM media_items si
	WHERE si.type = 'series' AND %s
) mi`

// episodeCatalogKeyRelation is episodeCatalogSelectBody narrowed to what picks
// and orders a page's episodes.
const episodeCatalogKeyRelation = `(
	SELECT e.content_id, e.series_id, e.created_at, ` + episodeSortKeySQL + ` AS sort_key
	FROM episodes e
	WHERE %s
) mi`

// episodeShowsPage is what the shows-first form needs beyond its page plan.
type episodeShowsPage struct {
	shows string // selects the series that pass
	join  string // the sort's join of the library's episode_libraries row
	// ownLibrary are the episode's library tests, on e, and episode the plan's
	// other tests of the episode, on mi.
	ownLibrary []string
	episode    []string
}

// episodeShowsPageFor returns the shows-first form of a date-added page whose
// WHERE is conditions, or nil when the page keeps the single form: a rule tests
// the episode, or conditions holds anything besides the rules, the access
// filter's tests of the show and episodeTests, so a new kind of test cannot
// reach the shows-first form.
func episodeShowsPageFor(
	def QueryDefinition,
	libraryIDs []int,
	access AccessFilter,
	sortPlan QuerySortPlan,
	conditions []string,
	filterWhere string,
	accessTests []string,
	episodeTests []string,
) *episodeShowsPage {
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			if !episodeShowRuleFields[rule.Field] {
				return nil
			}
		}
	}
	// Of the access filter, the maturity limits and the excluded types read
	// only the show. Rendering those alone must give every test it added.
	var showAccess []string
	var args []any
	argIdx := 1
	applyEpisodeRelationAccessFilter("mi", AccessFilter{
		MaturityLimits:     access.MaturityLimits,
		ExcludedMediaTypes: access.ExcludedMediaTypes,
	}, &showAccess, &args, &argIdx)

	showTests := slices.Clone(accessTests)
	if filterWhere != "" {
		showTests = append(showTests, filterWhere)
	}
	if len(showAccess) != len(accessTests) || len(conditions) != len(showTests)+len(episodeTests) {
		return nil
	}

	// The same calls built the base relation, so the placeholders match.
	ownLibrary, seriesLibrary, _ := episodeCatalogLibraryChecks(libraryIDs, access.DisabledLibraryIDs, 1, "si.content_id", true)
	shows := "SELECT mi.episode_series_id FROM " +
		fmt.Sprintf(episodeCatalogShowRelation, strings.Join(seriesLibrary, " AND "))
	if len(showTests) > 0 {
		shows += " WHERE " + strings.Join(showTests, " AND ")
	}
	return &episodeShowsPage{shows: shows, join: sortPlan.Joins[0], ownLibrary: ownLibrary, episode: episodeTests}
}

// episodeWalkRows is how many of the library's episodes a shows-first page walks
// by date before it reads each show instead.
const episodeWalkRows = 10000

// sql renders the shows-first statement of p. columns, seek and the limit at
// limitArg are the page's, and their arguments are already bound. dateSeek is
// the seek on the date alone, with the same argument.
func (s *episodeShowsPage) sql(p previewPagePlan, columns, seek, dateSeek string, limitArg int) string {
	limit := fmt.Sprintf("LIMIT $%d", limitArg)
	// The sort has one argument, the library.
	inLibrary := fmt.Sprintf("sort_added.media_folder_id = $%d", p.limitArgIdx-len(p.sortArgs))
	// The page's rows carry the sort's columns without their aliases.
	order := strings.NewReplacer("sort_added.", "", "mi.", "").Replace(p.orderBy)
	where := func(tests ...string) string {
		clause := ""
		for _, test := range tests {
			clause = andWhere(clause, test)
		}
		return clause
	}
	keys := func(link string) string {
		return fmt.Sprintf(episodeCatalogKeyRelation, strings.Join(append([]string{link}, s.ownLibrary...), " AND "))
	}

	// The walk ends at the date episodeWalkRows past the cursor and takes every
	// episode of that date, so it holds the first rows of the page's order.
	// Without such a date it runs to the end of the library.
	dateOrder, withinEdge := "sort_added.first_seen_at", "sort_added.first_seen_at <= COALESCE((SELECT first_seen_at FROM edge), 'infinity')"
	if p.cursorTerms[0].descending {
		dateOrder, withinEdge = "sort_added.first_seen_at DESC", "sort_added.first_seen_at >= COALESCE((SELECT first_seen_at FROM edge), '-infinity')"
	}
	edge := fmt.Sprintf(`SELECT sort_added.first_seen_at FROM episode_libraries sort_added
	%s ORDER BY %s OFFSET %d LIMIT 1`,
		where(inLibrary, "NOT (SELECT yes FROM few)", dateSeek), dateOrder, episodeWalkRows)

	// NULLIF makes PostgreSQL expect nearly every episode to pass, so it walks
	// the date index instead of gathering and sorting the matches. OFFSET 0
	// keeps the episode's tests a per-row probe of the walk.
	walkTests := append(slices.Clone(s.episode), "NULLIF(mi.series_id IN (SELECT episode_series_id FROM shows), false) IS NOT NULL")
	walk := fmt.Sprintf(`SELECT mi.content_id, mi.sort_key, sort_added.first_seen_at FROM episode_libraries sort_added
	CROSS JOIN LATERAL (SELECT mi.content_id, mi.sort_key FROM %s %s OFFSET 0) mi
	%s %s %s`,
		keys("e.content_id = sort_added.episode_id"), where(walkTests...),
		where(inLibrary, "NOT (SELECT yes FROM few)", withinEdge, seek), p.orderBy, limit)

	byShow := fmt.Sprintf(`SELECT found.* FROM shows listed
	CROSS JOIN LATERAL (
		SELECT mi.content_id, mi.sort_key, sort_added.first_seen_at FROM %s %s %s %s %s
	) found
	WHERE (SELECT yes FROM by_show)`,
		keys("e.series_id = listed.episode_series_id"), s.join,
		where(append(slices.Clone(s.episode), seek)...), p.orderBy, limit)

	return fmt.Sprintf(`WITH shows AS MATERIALIZED (%s),
few AS MATERIALIZED (SELECT count(*) <= %d AS yes FROM shows),
edge AS MATERIALIZED (%s),
walk AS MATERIALIZED (%s),
by_show AS MATERIALIZED (
	SELECT (SELECT yes FROM few) OR (EXISTS (SELECT 1 FROM edge) AND (SELECT count(*) FROM walk) < $%d) AS yes
),
page AS MATERIALIZED (
	%s
	UNION ALL
	SELECT * FROM walk WHERE NOT (SELECT yes FROM by_show)
	%s %s
)
SELECT %s FROM page sort_added
JOIN LATERAL (SELECT * FROM %s OFFSET 0) mi ON true
%s`,
		s.shows, episodeFewShows, edge, walk, limitArg, byShow, order, limit,
		columns, fmt.Sprintf(episodeCatalogSelectBody, "e.content_id = sort_added.content_id"), p.orderBy)
}

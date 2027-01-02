package catalog

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
)

// episodeSortTitleSQL is an episode's sort title, read from episodes e: its own
// sort title, else its title, else "Episode N".
const episodeSortTitleSQL = `COALESCE(NULLIF(BTRIM(e.sort_title), ''), NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text)`

// episodeSortKeySQL is the key title sorting orders episodes by. The stored
// episode_catalog_entries.sort_key and an index on episodes use the same
// expression, so a change here needs a migration.
const episodeSortKeySQL = `LOWER(` + episodeSortTitleSQL + `)`

// The columns episodeCatalogSelectBody shares with the shows-first page's
// relations (episode_date_added_page.go).
const (
	episodeCatalogShowRatingColumns = `COALESCE(si.genres, '{}'::text[]) AS genres,
		COALESCE(si.content_rating, '') AS content_rating,
		si.content_rating_age,
		si.advisory_age`
	episodeCatalogShowFacetColumns = `COALESCE(si.studios, '{}'::text[]) AS studios,
		COALESCE(si.networks, '{}'::text[]) AS networks,
		COALESCE(si.countries, '{}'::text[]) AS countries,
		COALESCE(si.keywords, '{}'::text[]) AS keywords,
		COALESCE(si.original_language, '') AS original_language`
	episodeCatalogShowStatusColumn = `COALESCE(NULLIF(BTRIM(si.status), ''), 'matched') AS status`
)

// episodeCatalogSelectBody is the hand-written subquery that hydrates episode
// rows for the "episode" media scope, aliased "mi" so the shared catalog
// projection can read it. The `si.type = 'series'` predicate is load-bearing,
// not cosmetic: episode_libraries (and thus episode_catalog_entries) is
// populated from every media_files row with a non-null episode_id, including
// podcast episodes (media_items.type = 'podcast'). Without this guard those
// non-TV episodes would hydrate into episode-scoped results, e.g. when a
// library-scoped episode query happens to resolve a podcast/audiobook folder.
// Restricting hydration to series-parented episodes keeps the episode catalog
// to genuine TV episodes on every surface (native and Jellyfin-compat). Real
// TV episodes always hang off a type='series' parent, so this never
// over-filters legitimate episode sections.
const episodeCatalogSelectBody = `(
	SELECT
		e.content_id,
		e.air_date AS episode_air_date,
		e.series_id AS episode_series_id,
		si.title AS episode_series_title,
		LOWER(COALESCE(NULLIF(BTRIM(si.sort_title), ''), si.title)) AS episode_series_sort_key,
		e.season_number AS episode_season_number,
		e.episode_number,
		'episode'::text AS type,
		COALESCE(NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text) AS title,
		` + episodeSortTitleSQL + ` AS sort_title,
		` + episodeSortKeySQL + ` AS sort_key,
		COALESCE(NULLIF(BTRIM(e.default_metadata_language), ''), COALESCE(si.default_metadata_language, '')) AS default_metadata_language,
		''::text AS original_title,
		COALESCE(si.year, EXTRACT(YEAR FROM e.air_date)::integer, 0) AS year,
		` + episodeCatalogShowRatingColumns + `,
		COALESCE(si.advisory_source, '') AS advisory_source,
		COALESCE(NULLIF(e.runtime, 0), COALESCE(si.runtime, 0)) AS runtime,
		COALESCE(e.overview, '') AS overview,
		''::text AS tagline,
		e.overview_language,
		''::text AS tagline_language,
		e.rating_imdb,
		e.rating_tmdb,
		NULL::integer AS rating_rt_critic,
		NULL::integer AS rating_rt_audience,
		COALESCE(e.imdb_id, '') AS imdb_id,
		COALESCE(e.tmdb_id, '') AS tmdb_id,
		COALESCE(e.tvdb_id, '') AS tvdb_id,
		COALESCE(NULLIF(s.poster_path, ''), NULLIF(si.poster_path, ''), NULLIF(e.still_path, ''), '') AS poster_path,
		''::text AS poster_source_path,
		COALESCE(NULLIF(s.poster_thumbhash, ''), NULLIF(si.poster_thumbhash, ''), NULLIF(e.still_thumbhash, ''), '') AS poster_thumbhash,
		COALESCE(si.backdrop_path, '') AS backdrop_path,
		COALESCE(si.backdrop_source_path, '') AS backdrop_source_path,
		COALESCE(si.backdrop_thumbhash, '') AS backdrop_thumbhash,
		COALESCE(si.logo_path, '') AS logo_path,
		COALESCE(si.logo_source_path, '') AS logo_source_path,
		''::text AS banner_path,
		''::text AS banner_source_path,
		''::text AS banner_thumbhash,
		''::text AS thumb_path,
		''::text AS thumb_source_path,
		''::text AS thumb_thumbhash,
		''::text AS clearart_path,
		''::text AS clearart_source_path,
		''::text AS disc_path,
		''::text AS disc_source_path,
		COALESCE(e.metadata_s3_path, '') AS metadata_s3_path,
		COALESCE(e.metadata_etag, '') AS metadata_etag,
		NULL::integer AS season_count,
		` + episodeCatalogShowFacetColumns + `,
		CASE WHEN e.air_date IS NULL THEN NULL ELSE e.air_date::text END AS release_date,
		NULL::date AS digital_release_date,
		NULL::date AS physical_release_date,
		NULL::text AS first_air_date,
		NULL::text AS last_air_date,
		e.air_date AS last_air_date_at,
		e.air_date AS latest_available_episode_air_date_at,
		NULL::timestamptz AS latest_episode_added_at,
		si.air_time,
		si.air_timezone,
		COALESCE(si.show_status, '') AS show_status,
		COALESCE(si.episode_labels, '') AS episode_labels,
		si.matched_at,
		si.last_refreshed,
		si.refresh_failures,
		si.episode_metadata_incomplete,
		si.episode_metadata_last_checked_at,
		COALESCE(si.locked_fields, '{}'::integer[]) AS locked_fields,
		` + episodeCatalogShowStatusColumn + `,
		e.created_at,
		e.updated_at
	FROM episodes e
	JOIN media_items si ON si.content_id = e.series_id
	LEFT JOIN seasons s ON s.content_id = e.season_id
	WHERE (%s)
	  AND si.type = 'series'
) mi`

// episodeCatalogSeriesParentGuard keeps entry pages and totals restricted to
// TV episodes, matching the hydration query. Membership and episode triggers
// maintain ece.series_id in the same transaction, including reparenting, so
// checking the parent directly avoids another episode lookup for every entry.
const episodeCatalogSeriesParentGuard = `EXISTS (
		SELECT 1
		FROM media_items si
		WHERE si.content_id = ece.series_id
		  AND si.type = 'series'
	)`

const episodeCatalogActiveLibraryExists = `EXISTS (
		SELECT 1
		FROM episode_libraries el
		WHERE el.episode_id = e.content_id
	)`

var episodeCatalogBaseRelation = fmt.Sprintf(episodeCatalogSelectBody, episodeCatalogActiveLibraryExists)

// Only an unrestricted History query joined to the viewer's own watches
// can name an episode after its last library membership was removed.
var episodeHistoryBaseRelation = fmt.Sprintf(episodeCatalogSelectBody, "TRUE")

func isEpisodeCatalogScope(scope string) bool {
	return scope == "episode"
}

// mediaItemsBaseRelation is the catalog's default base relation.
const mediaItemsBaseRelation = "media_items mi"

func catalogBaseRelationForScope(scope string) string {
	if isEpisodeCatalogScope(scope) {
		return episodeCatalogBaseRelation
	}
	return mediaItemsBaseRelation
}

// episodeCatalogLibraryChecks returns the episode relation's library tests:
// the episode's own, on e, and its parent series', keyed on seriesKey.
// sortJoined says the caller inner-joins the episode_libraries row of the one
// allowed library, which is the episode's allowed-library test, so that test is
// left out.
func episodeCatalogLibraryChecks(
	allowedLibraryIDs []int,
	disabledLibraryIDs []int,
	argIdx int,
	seriesKey string,
	sortJoined bool,
) (episode, series []string, args []any) {
	args = make([]any, 0, len(allowedLibraryIDs)+len(disabledLibraryIDs))

	switch {
	case len(allowedLibraryIDs) > 0 && !sortJoined:
		episode = append(episode, fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM episode_libraries el_scope_in
		WHERE el_scope_in.episode_id = e.content_id
		  AND el_scope_in.media_folder_id = ANY($%d)
	)`, argIdx))
		args = append(args, allowedLibraryIDs)
		argIdx++
	case len(allowedLibraryIDs) == 0 && len(disabledLibraryIDs) > 0:
		episode = append(episode, episodeCatalogActiveLibraryExists)
	}

	if len(disabledLibraryIDs) > 0 {
		episode = append(episode, fmt.Sprintf(`NOT EXISTS (
		SELECT 1
		FROM episode_libraries el_scope_out
		WHERE el_scope_out.episode_id = e.content_id
		  AND el_scope_out.media_folder_id = ANY($%d)
	)`, argIdx))
		args = append(args, disabledLibraryIDs)
		argIdx++
	}

	parentAccess := AccessFilter{DisabledLibraryIDs: disabledLibraryIDs}
	if len(allowedLibraryIDs) > 0 {
		parentAccess.AllowedLibraryIDs = allowedLibraryIDs
	}
	appendLibraryAccessConditions(seriesKey, parentAccess, &series, &args, &argIdx)
	return episode, series, args
}

// episodeCatalogBaseRelationForLibraries is the episode relation narrowed to
// the viewer's libraries. See episodeCatalogLibraryChecks for sortJoined.
func episodeCatalogBaseRelationForLibraries(
	allowedLibraryIDs []int,
	disabledLibraryIDs []int,
	argIdx int,
	sortJoined bool,
) (string, []any, bool) {
	if len(allowedLibraryIDs) == 0 && len(disabledLibraryIDs) == 0 {
		return episodeCatalogBaseRelation, nil, false
	}

	episode, series, args := episodeCatalogLibraryChecks(allowedLibraryIDs, disabledLibraryIDs, argIdx, "e.series_id", sortJoined)
	relation := fmt.Sprintf(
		episodeCatalogSelectBody,
		strings.Join(append(episode, series...), "\n\tAND "),
	)
	return relation, args, true
}

// episodeShowValuesSource is filterWhereClauseForSource for a list of the
// distinct values of a column that episodeCatalogSelectBody copies from the
// parent series. It selects each series with an episode in scope once, not
// once per episode. ok is false for filters filterWhereClauseForSource must
// handle: those that match nothing, and any that test more than the viewer's
// libraries and maturity limits. Such a filter can pick a few episodes, and
// finding those first is then the cheaper way.
func episodeShowValuesSource(filters BrowseFilters) (fromClause, whereClause string, args []any, ok bool) {
	allowed := filters.LibraryIDs
	if filters.LibraryID > 0 && allowed == nil {
		allowed, filters.LibraryID = []int{filters.LibraryID}, 0
	}
	rest := filters
	rest.Type, rest.LibraryIDs, rest.DisabledLibraryIDs, rest.MaturityLimits = "", nil, nil, access.MaturityLimits{}
	if filters.Type != browseTypeEpisode || (allowed != nil && len(allowed) == 0) || !reflect.ValueOf(rest).IsZero() {
		return "", "", nil, false
	}

	// The subselects hide the library IDs from the planner. For one its
	// statistics don't hold yet, such as a library just scanned, it expects a
	// single row and picks a plan that reads the whole library for each series.
	const libraryIDs = "ARRAY(SELECT unnest($%d::int[]))"
	argIdx := 1
	libraries := "ARRAY(SELECT id FROM media_folders)"
	if allowed != nil {
		libraries = fmt.Sprintf(libraryIDs, argIdx)
		args = append(args, allowed)
		argIdx++
	}
	inScope := "ece.series_id = mi.episode_series_id AND ece.media_folder_id = ANY(" + libraries + ")"
	if len(filters.DisabledLibraryIDs) > 0 {
		inScope += " AND NOT EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = ece.episode_id AND el.media_folder_id = ANY(" + fmt.Sprintf(libraryIDs, argIdx) + "))"
		args = append(args, filters.DisabledLibraryIDs)
		argIdx++
	}

	// The first OFFSET 0 applies the library checks of the series before the
	// lookup of its episodes, which reads every episode of a series in a
	// disabled library.
	series := []string{"TRUE"}
	appendEpisodeParentLibraryAccess("si.content_id", AccessFilter{AllowedLibraryIDs: allowed, DisabledLibraryIDs: filters.DisabledLibraryIDs}, &series, &args, &argIdx)
	fromClause = "(SELECT * FROM " + fmt.Sprintf(episodeCatalogShowRelation, strings.Join(series, " AND ")) + " OFFSET 0) mi"

	// episode_catalog_entries holds a row for each library of each episode, and
	// its (media_folder_id, series_id) index finds a series' first one. Testing
	// the series' episodes against episode_libraries instead reads all of them
	// when the library has none. The second OFFSET 0 keeps this a lookup per
	// series, not a join that reads every episode.
	conditions := []string{"EXISTS (SELECT 1 FROM episode_catalog_entries ece WHERE " + inScope + " OFFSET 0)"}
	applyEpisodeRelationAccessFilter("mi", AccessFilter{MaturityLimits: filters.MaturityLimits}, &conditions, &args, &argIdx)
	whereClause = "WHERE " + strings.Join(conditions, " AND ")
	return fromClause, whereClause, args, true
}

func catalogLibraryContentExprForScope(scope, alias string) string {
	if isEpisodeCatalogScope(scope) {
		return alias + ".content_id"
	}
	return alias + ".content_id"
}

func catalogLibraryMembershipTableAndKeyForScope(scope string) (string, string) {
	if isEpisodeCatalogScope(scope) {
		return "episode_libraries", "episode_id"
	}
	return "media_item_libraries", "content_id"
}

func catalogMediaFileJoinConditionForScope(scope, mediaFileAlias, itemAlias string) string {
	if isEpisodeCatalogScope(scope) {
		return mediaFileAlias + ".episode_id = " + itemAlias + ".content_id"
	}
	return mediaFileAlias + ".content_id = " + itemAlias + ".content_id"
}

func catalogMediaFileGroupExprForScope(scope, mediaFileAlias string) string {
	if isEpisodeCatalogScope(scope) {
		return mediaFileAlias + ".episode_id"
	}
	return mediaFileAlias + ".content_id"
}

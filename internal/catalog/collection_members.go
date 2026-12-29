package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// AllowCollectionMemberDeletes lets tx delete episode and season members of a
// library collection. The schema refuses a direct delete of one otherwise, so
// that a server of the release before them, which would delete them while
// syncing a list, fails instead (see docs/architecture/collection-members.md).
// Every statement that can directly delete an episode or season member,
// rather than through a cascade, calls it first in the same transaction.
func AllowCollectionMemberDeletes(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('silo.collection_member_writes', 'on', true)`); err != nil {
		return fmt.Errorf("allowing collection member deletes: %w", err)
	}
	return nil
}

// seasonCatalogColumnOverrides are the season relation's own values for the
// item columns; every other column carries the season's series' value, as
// the episode relation's do.
//
//nolint:goconst // The keys are column names, listed as the relation's data.
var seasonCatalogColumnOverrides = map[string]string{
	"content_id":           "s.content_id",
	"type":                 "'season'::text",
	"title":                seasonTitleSQL,
	"sort_title":           seasonTitleSQL,
	"original_title":       "COALESCE(s.original_title, '')",
	"year":                 "COALESCE(EXTRACT(YEAR FROM s.air_date)::integer, si.year)",
	"runtime":              "0",
	"overview":             "COALESCE(s.overview, '')",
	"tagline":              "COALESCE(s.tagline, '')",
	"overview_language":    "s.overview_language",
	"tagline_language":     "''::text",
	"rating_imdb":          "NULL::double precision",
	"rating_tmdb":          "NULL::double precision",
	"imdb_id":              "COALESCE(s.imdb_id, '')",
	"tmdb_id":              "COALESCE(s.tmdb_id, '')",
	"tvdb_id":              "COALESCE(s.tvdb_id, '')",
	"poster_path":          "COALESCE(NULLIF(s.poster_path, ''), si.poster_path)",
	"poster_source_path":   "CASE WHEN COALESCE(s.poster_path, '') <> '' THEN s.poster_source_path ELSE si.poster_source_path END",
	"poster_thumbhash":     "CASE WHEN COALESCE(s.poster_path, '') <> '' THEN s.poster_thumbhash ELSE si.poster_thumbhash END",
	"backdrop_source_path": "CASE WHEN COALESCE(s.backdrop_path, '') <> '' THEN s.backdrop_source_path ELSE si.backdrop_source_path END",
	"backdrop_path":        "COALESCE(NULLIF(s.backdrop_path, ''), si.backdrop_path)",
	"backdrop_thumbhash":   "CASE WHEN COALESCE(s.backdrop_path, '') <> '' THEN s.backdrop_thumbhash ELSE si.backdrop_thumbhash END",
	"metadata_s3_path":     "s.metadata_s3_path",
	"metadata_etag":        "s.metadata_etag",
	"season_count":         "NULL::integer",
	"release_date":         "s.air_date",
	"first_air_date":       "NULL::text",
	"created_at":           "s.created_at",
	"updated_at":           "s.updated_at",
}

var seasonTitleSQL = SeasonTitleSQL("s")

// SeasonTitleSQL is the title a season row aliased alias shows: its own, or
// the default a season without one gets.
func SeasonTitleSQL(alias string) string {
	return "COALESCE(NULLIF(BTRIM(" + alias + ".title), ''), " + defaultSeasonTitleSQL(alias+".season_number") + ")"
}

// seasonCatalogBaseRelation presents seasons in the item columns' shape,
// aliased mi like episodeCatalogBaseRelation, with the series in
// season_series_id. Only seasons of a TV series, for the reason the episode
// relation gives, with an episode on disk, as that relation's episodes are.
var seasonCatalogBaseRelation = func() string {
	exprs := make([]string, 0, len(itemColumnNames)+1)
	for _, column := range itemColumnNames {
		name, _, _ := strings.Cut(column, "::")
		expr, ok := seasonCatalogColumnOverrides[name]
		if !ok {
			expr = "si." + name
		}
		exprs = append(exprs, expr+" AS "+name)
	}
	// The columns the catalog executor reads beyond the item's, as the
	// episode relation projects them.
	exprs = append(exprs, "s.series_id AS season_series_id", "si.content_rating_age",
		"s.air_date AS last_air_date_at", "s.air_date AS "+latestAvailableAirDateColumn,
		"NULL::timestamptz AS "+latestEpisodeAddedColumn)
	return `(SELECT ` + strings.Join(exprs, ", ") + `
	FROM seasons s
	JOIN media_items si ON si.content_id = s.series_id AND si.type = 'series'
	WHERE EXISTS (
		SELECT 1 FROM episodes se
		JOIN episode_libraries sel ON sel.episode_id = se.content_id
		WHERE se.season_id = s.content_id)) mi`
}()

// collectionMemberRelation is where a stored collection's episode or season
// members are read: the relation presenting them as items, the
// library_collection_items column that holds them, and the relation's
// column naming their series. onDiskIn tests whether a member has an
// episode_libraries row fl that meets a given condition on fl.
type collectionMemberRelation struct {
	from, memberColumn, seriesColumn, onDiskIn string
}

//nolint:goconst // The columns are library_collection_items names, listed as data.
var collectionMemberRelations = []collectionMemberRelation{
	{episodeCatalogBaseRelation, "episode_id", "mi.episode_series_id",
		"EXISTS (SELECT 1 FROM episode_libraries fl WHERE fl.episode_id = mi.content_id AND %s)"},
	{seasonCatalogBaseRelation, "season_id", "mi.season_series_id",
		"EXISTS (SELECT 1 FROM episodes fe JOIN episode_libraries fl ON fl.episode_id = fe.content_id WHERE fe.season_id = mi.content_id AND %s)"},
}

// accessConditions returns the conditions under which the viewer sees one of
// the relation's members: they can see its series, as detail and playback
// decide, and it has an episode file in a library they may open, as playback
// needs. A series can span libraries with different access.
func (rel collectionMemberRelation) accessConditions(access AccessFilter, args *[]any, argIdx *int) []string {
	var conditions []string
	ApplyListedLibraryAccessFilter(rel.seriesColumn, access, &conditions, args, argIdx)
	if file := EpisodeFileLibraryAccessSQL("fl", access, args, argIdx); file != "" {
		conditions = append(conditions, fmt.Sprintf(rel.onDiskIn, file))
	}
	// Maturity limits and excluded types judge the series row, which carries
	// the rating ages the relations don't.
	var series []string
	applyAccessFilterKeyed("ser", "ser.content_id", AccessFilter{MaturityLimits: access.MaturityLimits, ExcludedMediaTypes: access.ExcludedMediaTypes}, &series, args, argIdx)
	if len(series) > 0 {
		conditions = append(conditions, "EXISTS (SELECT 1 FROM media_items ser WHERE ser.content_id = "+
			rel.seriesColumn+" AND "+strings.Join(series, " AND ")+")")
	}
	return conditions
}

// EpisodeFileLibraryAccessSQL returns the condition, on alias naming an
// episode_libraries row, under which the viewer may open that episode file:
// its library is one they may open, and the episode is in no library hidden
// from them, since membership in a disabled library hides an episode
// everywhere. It returns "" when access limits no library.
func EpisodeFileLibraryAccessSQL(alias string, access AccessFilter, args *[]any, argIdx *int) string {
	var file []string
	if access.AllowedLibraryIDs != nil {
		*args = append(*args, access.AllowedLibraryIDs)
		file = append(file, fmt.Sprintf("%s.media_folder_id = ANY($%d)", alias, *argIdx))
		*argIdx++
	}
	if len(access.DisabledLibraryIDs) > 0 {
		*args = append(*args, access.DisabledLibraryIDs)
		file = append(file, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM episode_libraries hidden_el WHERE hidden_el.episode_id = %s.episode_id AND hidden_el.media_folder_id = ANY($%d))",
			alias, *argIdx))
		*argIdx++
	}
	return strings.Join(file, " AND ")
}

// LibraryCollectionHoldsEpisodesOrSeasons reports whether a stored
// collection has an episode or season member, which readers of its titles
// alone would leave out. q is the pool, or the transaction whose snapshot the
// members are then read from.
func LibraryCollectionHoldsEpisodesOrSeasons(ctx context.Context, q searchQuerier, collectionID string) (bool, error) {
	var holds bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM library_collection_items
		WHERE collection_id = $1 AND media_item_id IS NULL)`, collectionID).Scan(&holds); err != nil {
		return false, fmt.Errorf("checking collection episode members: %w", err)
	}
	return holds, nil
}

// readLibraryCollectionMembers points executor at a stored collection's
// members through useLibraryCollectionMembersRelation when the collection has
// an episode or season member and def lists titles, and returns the
// definition and access to apply. A titles-only collection keeps the plain
// title query.
func readLibraryCollectionMembers(ctx context.Context, q searchQuerier, executor *QueryExecutor, collectionID string, def QueryDefinition, access AccessFilter) (QueryDefinition, AccessFilter, error) {
	if isEpisodeCatalogScope(def.MediaScope) {
		// Keep the episode relation and its visibility checks, but judge file
		// rules and sorts by every file serving each member, including spans.
		executor.CollectionMembers = true
		executor.MemberFileLibraryIDs, _ = access.LibraryScope(def.LibraryIDs)
		executor.MemberDisabledLibraryIDs = access.DisabledLibraryIDs
		return def, access, nil
	}
	holds, err := LibraryCollectionHoldsEpisodesOrSeasons(ctx, q, collectionID)
	if err != nil {
		return def, access, err
	}
	if holds {
		def, access = useLibraryCollectionMembersRelation(executor, collectionID, def, access)
	}
	return def, access, nil
}

// useLibraryCollectionMembersRelation points executor at a stored
// collection's members that the viewer can see: its titles, episodes and
// seasons in one relation, as searchCandidatesExecutor mixes titles and
// episodes. Each branch applies the collection's membership, def's library
// and media scopes and the viewer's access itself, since the executor's own library
// and rating filters read media_items and would drop episodes and seasons.
// It returns the definition and access the executor applies over the
// relation, without what the branches already applied.
func useLibraryCollectionMembersRelation(executor *QueryExecutor, collectionID string, def QueryDefinition, access AccessFilter) (QueryDefinition, AccessFilter) {
	branchAccess := access
	if libraryIDs, none := access.LibraryScope(def.LibraryIDs); none {
		branchAccess.AllowedLibraryIDs = []int{}
	} else if libraryIDs != nil {
		branchAccess.AllowedLibraryIDs = libraryIDs
	}
	columns := qualifiedItemColumns("mi") + ", mi.last_air_date_at, mi." + latestAvailableAirDateColumn +
		", mi." + latestEpisodeAddedColumn + ", mi.content_rating_age"
	args := []any{collectionID}
	argIdx := 2
	var relation strings.Builder
	relation.WriteString("(SELECT " + columns + `
	FROM library_collection_items lci
	JOIN media_items mi ON mi.content_id = lci.media_item_id
	WHERE lci.collection_id = $1`)
	if branchAccess.AllowedLibraryIDs != nil && len(branchAccess.AllowedLibraryIDs) == 0 {
		relation.WriteString(" AND FALSE")
	}
	for _, condition := range listedItemAccessConditions(branchAccess, &args, &argIdx) {
		relation.WriteString("\n\t  AND " + condition)
	}
	// A media scope picks title types, and an episode or season stands in a
	// series' place: a library's Series category keeps them, its Movies
	// category leaves them out.
	scopeTypes := MediaScopeItemTypes(def.MediaScope)
	if len(scopeTypes) > 0 {
		args = append(args, scopeTypes)
		fmt.Fprintf(&relation, "\n\t  AND mi.type = ANY($%d)", argIdx)
		argIdx++
	}
	if len(scopeTypes) == 0 || slices.Contains(scopeTypes, "series") {
		relation.WriteString(CollectionEpisodeAndSeasonMembersSQL(columns, "lci.collection_id = $1", branchAccess, &args, &argIdx))
	}
	relation.WriteString(") mi")
	executor.BaseRelationSQL = relation.String()
	executor.BaseRelationArgs = args
	// File rules keep the library scope the executor's own filters lose.
	executor.CollectionMembers = true
	executor.MemberFileLibraryIDs = branchAccess.AllowedLibraryIDs
	executor.MemberDisabledLibraryIDs = branchAccess.DisabledLibraryIDs
	// The relation applied the scope; left on the executor it would judge
	// every row as a title of that type, watch state included.
	executor.Scope = ""

	def.LibraryIDs = nil
	def.MediaScope = ""
	access.AllowedLibraryIDs = nil
	access.DisabledLibraryIDs = nil
	access.MaturityLimits = AccessFilter{}.MaturityLimits
	access.ExcludedMediaTypes = nil
	return def, access
}

// CollectionEpisodeAndSeasonMembersSQL returns UNION ALL branches that
// select selectList (over lci, library_collection_items, and mi, the member
// in an item's shape) for each stored episode and season member matching
// collectionMatch, a condition on lci, that the viewer sees. The branches
// read only non-title rows, through their partial index. Appended to a
// select of a collection's title members in the same columns, it lists every
// member the collection's page shows.
func CollectionEpisodeAndSeasonMembersSQL(selectList, collectionMatch string, access AccessFilter, args *[]any, argIdx *int) string {
	return collectionEpisodeAndSeasonMembersSQL(selectList, collectionMatch, "", access, args, argIdx)
}

// collectionEpisodeAndSeasonMembersSQL ends each branch with tail, an ORDER BY
// and LIMIT for a reader of only the first members. memberMatch can also test
// mi.
func collectionEpisodeAndSeasonMembersSQL(selectList, memberMatch, tail string, access AccessFilter, args *[]any, argIdx *int) string {
	var sql strings.Builder
	for _, rel := range collectionMemberRelations {
		sql.WriteString("\nUNION ALL\n(SELECT " + selectList + "\nFROM library_collection_items lci\nJOIN " +
			rel.from + " ON mi.content_id = lci." + rel.memberColumn +
			"\nWHERE lci.media_item_id IS NULL AND lci." + rel.memberColumn + " IS NOT NULL AND " + memberMatch)
		for _, condition := range rel.accessConditions(access, args, argIdx) {
			sql.WriteString("\n  AND " + condition)
		}
		sql.WriteString("\n" + tail + ")")
	}
	return sql.String()
}

// GetListedMembersByIDsWithAccess is GetListedByIDsWithAccess for a stored
// collection's members, which can be titles, episodes, or seasons. An
// episode or season comes back in an item's shape with its own type, and
// the viewer sees it when they can see its series, as detail and playback
// decide. An episode needs a file in some library, and a season an episode
// that has one.
func (r *ItemRepository) GetListedMembersByIDsWithAccess(ctx context.Context, contentIDs []string, access AccessFilter) ([]*models.MediaItem, error) {
	items, err := r.GetListedByIDsWithAccess(ctx, contentIDs, access)
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(items))
	for _, item := range items {
		found[item.ContentID] = true
	}
	rest := make([]string, 0, len(contentIDs)-len(items))
	for _, id := range contentIDs {
		if !found[id] {
			rest = append(rest, id)
		}
	}
	if len(rest) == 0 || (access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0) {
		return items, nil
	}
	for _, relation := range collectionMemberRelations {
		args := []any{rest}
		argIdx := 2
		conditions := relation.accessConditions(access, &args, &argIdx)
		sql := `SELECT ` + itemColumns + ` FROM ` + relation.from + ` WHERE ` +
			strings.Join(append([]string{"mi.content_id = ANY($1)"}, conditions...), " AND ")
		rows, err := r.pool.Query(ctx, sql, args...)
		if err != nil {
			return nil, fmt.Errorf("fetching collection episode and season members: %w", err)
		}
		more, err := scanItems(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, more...)
	}
	return items, nil
}

// EpisodeAndSeasonNames names each episode and season in contentIDs by its
// series, as its card does: "Series - S01E02 - Title" ("Series - 2026-11-20 -
// Title" when the series labels episodes by date) or "Series - Season 1".
// An untitled episode's placeholder title is dropped, and other IDs are left
// out. It judges no viewer's access, so it is for admins.
func (r *ItemRepository) EpisodeAndSeasonNames(ctx context.Context, contentIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(contentIDs))
	if len(contentIDs) == 0 {
		return names, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT e.content_id, COALESCE(si.title, ''),
			CASE WHEN si.episode_labels = $2 AND e.air_date IS NOT NULL THEN e.air_date::text
			ELSE 'S' || LPAD(e.season_number::text, GREATEST(2, LENGTH(e.season_number::text)), '0') ||
				'E' || LPAD(e.episode_number::text, GREATEST(2, LENGTH(e.episode_number::text)), '0') END,
			CASE WHEN e.title = `+sqlDefaultEpisodeTitle+` THEN '' ELSE COALESCE(e.title, '') END
		FROM episodes e LEFT JOIN media_items si ON si.content_id = e.series_id
		WHERE e.content_id = ANY($1)
		UNION ALL
		SELECT s.content_id, COALESCE(si.title, ''), '', `+seasonTitleSQL+`
		FROM seasons s LEFT JOIN media_items si ON si.content_id = s.series_id
		WHERE s.content_id = ANY($1)`, contentIDs, models.EpisodeLabelsAirDate)
	if err != nil {
		return nil, fmt.Errorf("naming episodes and seasons: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, series, label, title string
		if err := rows.Scan(&id, &series, &label, &title); err != nil {
			return nil, fmt.Errorf("scanning episode or season name: %w", err)
		}
		parts := slices.DeleteFunc([]string{series, label, title}, func(part string) bool { return strings.TrimSpace(part) == "" })
		names[id] = strings.Join(parts, " - ")
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("naming episodes and seasons: %w", err)
	}
	return names, nil
}

// applyMembersDisplay narrows executor, which reads a stored collection's
// members, to those display (LibraryCollectionDisplayFor) admits for the
// viewer in access.
func applyMembersDisplay(executor *QueryExecutor, display string, access AccessFilter) error {
	fragment, err := displayFilterDefinition(display)
	if err != nil || len(fragment.Groups) == 0 {
		return err
	}
	return applyDisplayPredicate(executor, libraryMembershipSourceWhere, fragment, access)
}

// displayedLibraryCollectionMembers returns an executor over a stored
// collection's members, with the display filter and the access to run over it.
func displayedLibraryCollectionMembers(pool *pgxpool.Pool, collectionID, display string, access AccessFilter) (*QueryExecutor, QueryDefinition, AccessFilter, error) {
	def, err := displayFilterDefinition(display)
	if err != nil {
		return nil, def, access, err
	}
	executor := &QueryExecutor{Pool: pool, SourceWhere: libraryMembershipSourceWhere, SourceArgs: []any{collectionID}}
	def, access = useLibraryCollectionMembersRelation(executor, collectionID, def, access)
	return executor, def, access, nil
}

// FilterLibraryCollectionMembersByDisplayQuery is
// FilterCollectionItemsByDisplayQuery for a stored collection's members, which
// can be episodes and seasons that a read of media_items would drop.
func FilterLibraryCollectionMembersByDisplayQuery(ctx context.Context, pool *pgxpool.Pool, collectionID string, items []*models.MediaItem, display string, access AccessFilter) ([]*models.MediaItem, error) {
	isEpisodeOrSeason := func(item *models.MediaItem) bool {
		return item.Type == CollectionMemberEpisode || item.Type == CollectionMemberSeason
	}
	if display == "" || !slices.ContainsFunc(items, isEpisodeOrSeason) {
		return FilterCollectionItemsByDisplayQuery(ctx, pool, items, display, access)
	}
	executor, def, access, err := displayedLibraryCollectionMembers(pool, collectionID, display, access)
	if err != nil {
		return nil, err
	}
	access.AllowedContentIDs = contentIDsFromMediaItems(items)
	matched, _, err := executor.Preview(ctx, def, access, len(items))
	if err != nil {
		return nil, fmt.Errorf("filtering collection members: %w", err)
	}
	shown := make(map[string]bool, len(matched))
	for _, item := range matched {
		shown[item.ContentID] = true
	}
	return slices.DeleteFunc(slices.Clone(items), func(item *models.MediaItem) bool { return !shown[item.ContentID] }), nil
}

func allLibraryCollectionMembers(ctx context.Context, pool *pgxpool.Pool, collectionID, display string, access AccessFilter) ([]*models.MediaItem, error) {
	executor := &QueryExecutor{Pool: pool, SourceArgs: []any{collectionID}}
	applyCollectionPositionOrder(executor, libraryMembershipOrderJoin, "member_id")
	def, access := useLibraryCollectionMembersRelation(executor, collectionID, QueryDefinition{}, access)
	if err := applyMembersDisplay(executor, display, access); err != nil {
		return nil, err
	}
	plan, err := executor.buildPreviewPagePlan(def, access, 0, 0)
	if err != nil {
		return nil, err
	}
	sql, args := plan.itemSQL(nil)
	rows, err := executor.query(ctx, pool, sql, args)
	if err != nil {
		return nil, fmt.Errorf("listing all collection members: %w", err)
	}
	defer rows.Close()
	return scanItemsWithMangaCounts(rows, plan.projectsAddedAt())
}

// PreviewLibraryCollectionMembers lists up to limit of a stored collection's
// members that the viewer can see in def's libraries, titles, episodes and
// seasons alike: in curated order when def.Sort names no field, otherwise by
// it, as the collection's catalog page lists them. With includeTotal it also
// counts them, less those display (LibraryCollectionDisplayFor) hides. It is
// for a reader of a collection that holds episodes or seasons.
func PreviewLibraryCollectionMembers(ctx context.Context, pool *pgxpool.Pool, collectionID string, def QueryDefinition, display string, access AccessFilter, limit int, includeTotal bool) ([]*models.MediaItem, int, error) {
	executor := &QueryExecutor{Pool: pool, SourceArgs: []any{collectionID}}
	if def.Sort.Field == "" {
		applyCollectionPositionOrder(executor, libraryMembershipOrderJoin, "member_id")
	} else {
		executor.SourceWhere = libraryMembershipSourceWhere
	}
	def, access = useLibraryCollectionMembersRelation(executor, collectionID, QueryDefinition{Sort: def.Sort, LibraryIDs: def.LibraryIDs}, access)
	if err := applyMembersDisplay(executor, display, access); err != nil {
		return nil, 0, err
	}
	items, total, _, err := executor.PreviewPage(ctx, def.Normalize(), access, limit, 0, includeTotal)
	if err != nil {
		return nil, 0, fmt.Errorf("listing collection members: %w", err)
	}
	return items, total, nil
}

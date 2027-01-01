package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	cursorSQLAscending  = "ASC"
	cursorSQLDescending = "DESC"
)

type QueryExecutor struct {
	GroupByWork bool
	// SourceWhere and SourceArgs are trusted internal source predicates. The
	// predicate numbers its parameters from $1; the executor rebinds them.
	SourceWhere string
	SourceArgs  []any
	SourceOrder []queryCursorTerm
	// SourceCTE and SourceJoin let a source project its membership and its
	// ordering key once, as a joined relation, instead of repeating a
	// correlated subquery for every candidate row. SourceCTE is a single CTE
	// definition without the leading "WITH " (e.g. `src AS (SELECT ...)`) and
	// SourceJoin is appended to the FROM clause of both the paged and the
	// count query (e.g. `JOIN src s ON s.id = mi.content_id`). Both number
	// their parameters from $1 in SourceArgs, like SourceWhere, and the
	// executor rebinds them.
	SourceCTE  string
	SourceJoin string
	// SourceOrderOnly marks a section order that leaves the whole scope eligible.
	SourceOrderOnly bool
	Pool            *pgxpool.Pool
	Scope           string
	// BaseRelationSQL, when set, replaces the default "media_items mi" source.
	// The relation must already be aliased as "mi".
	BaseRelationSQL string
	// SnapshotAt, when set, restricts results to items created at or before
	// this timestamp.  This prevents offset-based pagination drift when new
	// items are inserted between page fetches (e.g. during a scan).
	SnapshotAt *time.Time
	// SeekAnchors, when set, lets SeekCursor start from a cached anchor
	// instead of numbering every row before the target. Set it only with a
	// SnapshotAt the caller keeps across requests: anchors are cached per
	// snapshot.
	SeekAnchors *seekAnchorCache
	// LetterIndexes, when set, caches LetterIndex answers per query.
	LetterIndexes *letterIndexCache
	// ListingEstimates, when set, caches what listingReadsLess asks PostgreSQL.
	ListingEstimates *listingEstimateCache
	// InlineRulePredicates renders the subtitle-language and Dolby Vision rules
	// without the SQL functions of the index migration, for a schema older than
	// it. Only a restore reading an old backup sets it; it runs those rules
	// unindexed.
	InlineRulePredicates bool
	// historySource joins the profile's own plays, including removed titles.
	historySource bool
	// cursorPage is set on forCursorPage's copy.
	cursorPage bool
	// listedTitles is set on withListedMatches' copy.
	listedTitles bool
	// sortWindow, when set, limits a cursor page's rows, but not its count (see
	// sort_window.go).
	sortWindow *sortWindow
}

func (e *QueryExecutor) Preview(ctx context.Context, def QueryDefinition, access AccessFilter, limit int) ([]*models.MediaItem, int, error) {
	items, total, _, err := e.PreviewPage(ctx, def, access, limit, 0, true)
	return items, total, err
}

// MatchTitleIDs returns up to limit movie and series content IDs matching def
// under access (honoring def.Limit when smaller). Scopes that cannot hold
// movies or series (episode, audiobook, ebook, manga) still validate def and
// return an empty slice without querying.
func (e *QueryExecutor) MatchTitleIDs(ctx context.Context, def QueryDefinition, access AccessFilter, limit int) ([]string, error) {
	if e == nil || e.Pool == nil {
		return nil, errors.New("query executor requires a database pool")
	}
	return e.MatchTitleIDsWith(ctx, e.Pool, def, access, limit)
}

// MatchTitleIDsWith runs MatchTitleIDs against q (for example a *pgxpool.Pool
// or an open pgx.Tx snapshot).
func (e *QueryExecutor) MatchTitleIDsWith(ctx context.Context, q rowQuerier, def QueryDefinition, access AccessFilter, limit int) ([]string, error) {
	if e == nil || q == nil {
		return nil, errors.New("query executor requires a database queryer")
	}
	explicitLimit := def.Limit != nil && *def.Limit > 0 && *def.Limit < DefaultSmartCollectionItemLimit
	def = ApplySmartCollectionItemLimit(def.Normalize())
	allowPersonalized := strings.TrimSpace(access.ProfileID) != ""
	if err := def.ValidateWithOptions(allowPersonalized, allowPersonalized); err != nil {
		return nil, err
	}
	effectiveScope := e.Scope
	if effectiveScope == "" {
		effectiveScope = def.MediaScope
	}
	if effectiveScope != "" && effectiveScope != MediaScopeVideo && !userstore.AllowableTitleType(effectiveScope) {
		return []string{}, nil
	}
	if limit <= 0 {
		return []string{}, nil
	}
	effectiveLimit := limit
	if def.Limit != nil && *def.Limit > 0 && *def.Limit < effectiveLimit {
		effectiveLimit = *def.Limit
	}
	plan, err := e.buildPreviewPagePlan(def, access, effectiveLimit, 0)
	if err != nil {
		return nil, err
	}
	// For an uncapped mixed-scope query, narrow to movies and series in SQL so
	// non-allowable types (ebooks, audiobooks, manga) cannot fill the scan cap
	// before Go filters them out. An explicit def.Limit keeps exact top-N order.
	filterTitleTypes := effectiveScope == "" && !explicitLimit
	sql, args := plan.titleIDsSQL(filterTitleTypes)
	rows, err := e.query(ctx, q, sql, args)
	if err != nil {
		return nil, fmt.Errorf("querying matched title ids: %w", err)
	}
	defer rows.Close()

	ids := make([]string, 0)
	for rows.Next() {
		var id, itemType string
		if err := rows.Scan(&id, &itemType); err != nil {
			return nil, fmt.Errorf("scanning matched title id: %w", err)
		}
		if userstore.AllowableTitleType(itemType) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating matched title ids: %w", err)
	}
	return ids, nil
}

// Count answers how many items def matches for the viewer, capped at def.Limit,
// without reading a page. This count is exact even when a cursor page estimates it.
func (e *QueryExecutor) Count(ctx context.Context, def QueryDefinition, access AccessFilter) (int, error) {
	if e == nil || e.Pool == nil {
		return 0, fmt.Errorf("query executor requires a database pool")
	}
	countSQL, countArgs, err := e.buildCountQuery(def, access)
	if err != nil {
		return 0, err
	}
	var total int
	if err := e.queryRow(ctx, e.Pool, countSQL, countArgs).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting query matches: %w", err)
	}
	return total, nil
}

func (e *QueryExecutor) buildCountQuery(def QueryDefinition, access AccessFilter) (string, []any, error) {
	if countSQL, countArgs, ok, err := e.episodeCatalogCountQuery(def, access); ok || err != nil {
		return countSQL, countArgs, err
	}
	plan, err := e.buildPreviewPagePlan(def, access, 1, 0)
	if err != nil {
		return "", nil, err
	}
	if len(def.LibraryIDs) == 1 && def.MediaScope == "" && len(def.Groups) == 0 && def.Limit == nil &&
		!access.NarrowsCatalog() && access.NamePrefix == "" && e.SnapshotAt != nil && e.Scope == "" &&
		e.SourceWhere == "" && len(e.SourceOrder) == 0 && len(plan.ctes) == 0 && plan.fromClauseCount == "FROM "+mediaItemsBaseRelation {
		// Memberships are unique per library and reference media_items.
		// Count them directly, then check only items newer than the cutoff.
		// Both counts leave out chapters, including newly added ones.
		return `WITH listed AS NOT MATERIALIZED (
			SELECT mil.content_id FROM media_item_libraries mil
			WHERE mil.media_folder_id = $1 AND ` + MangaChapterExclusionWhere("mil") + `
		)
		SELECT (SELECT count(*) FROM listed)
			- (SELECT count(*) FROM media_items mi JOIN listed USING (content_id) WHERE mi.created_at > $2)`,
			[]any{def.LibraryIDs[0], *e.SnapshotAt}, nil
	}
	if def.Limit != nil && !e.GroupByWork {
		plan.maxResults = *def.Limit
	}
	if plan.countAlternatives, err = e.countAlternativePlans(def, access); err != nil {
		return "", nil, err
	}
	countSQL, countArgs := plan.countSQL()
	return countSQL, countArgs, nil
}

func (e *QueryExecutor) PreviewPage(
	ctx context.Context,
	def QueryDefinition,
	access AccessFilter,
	limit int,
	offset int,
	includeTotal bool,
) ([]*models.MediaItem, int, bool, error) {
	if e == nil || e.Pool == nil {
		return nil, 0, false, fmt.Errorf("query executor requires a database pool")
	}

	if e.usesEpisodeCatalogQueries() {
		if items, total, hasMore, ok, err := e.tryEpisodeCatalogUserStatePreviewPage(
			ctx,
			def,
			access,
			limit,
			offset,
			includeTotal,
		); ok || err != nil {
			return items, total, hasMore, err
		}

		if items, total, hasMore, ok, err := e.tryEpisodeCatalogEntriesPreviewPage(
			ctx,
			def,
			access,
			limit,
			offset,
			includeTotal,
		); ok || err != nil {
			return items, total, hasMore, err
		}

	}

	pageLimit, pageOffset, _ := normalizePreviewPageBounds(def, limit, offset)
	reader, err := e.listingMatches(ctx, def, access, pageLimit+1, pageOffset)
	if err != nil {
		return nil, 0, false, err
	}
	build, err := reader.buildPreviewPagePlan(def, access, limit, offset)
	if err != nil {
		return nil, 0, false, err
	}
	if includeTotal {
		if build.countAlternatives, err = e.countAlternativePlans(def, access); err != nil {
			return nil, 0, false, err
		}
	}

	return e.executePreviewPagePlan(ctx, build, includeTotal)
}

func (e *QueryExecutor) executePreviewPagePlan(ctx context.Context, build previewPagePlan, includeTotal bool) ([]*models.MediaItem, int, bool, error) {
	pagedSQL, pagedArgs := build.pagedSQL(false)
	rows, err := e.query(ctx, e.Pool, pagedSQL, pagedArgs)
	if err != nil {
		return nil, 0, false, fmt.Errorf("querying preview items: %w", err)
	}
	defer rows.Close()

	var (
		items []*models.MediaItem
		total int
	)
	items, err = scanItemsWithMangaCounts(rows)
	if err != nil {
		return nil, 0, false, err
	}
	hasMore := false
	if len(items) > build.limit {
		hasMore = true
		items = items[:build.limit]
	}
	// The preview path uses itemColumns which scans CreatedAt but not
	// AddedAt (set only by browse queries via MIN(mil.first_seen_at)).
	// Fall back to CreatedAt so the API response includes added_at.
	for _, item := range items {
		if item.AddedAt == nil && !item.CreatedAt.IsZero() {
			t := item.CreatedAt
			item.AddedAt = &t
		}
	}

	if includeTotal {
		// No extra row means this page exhausted the matches (or reached the
		// configured cap). An empty offset may have overshot the actual end,
		// and a zero limit fetches nothing, so neither proves an exact total.
		if !hasMore && build.limit > 0 && (len(items) > 0 || build.offset == 0) {
			total = build.offset + len(items)
		} else {
			countSQL, countArgs := build.countSQL()
			if err := e.queryRow(ctx, e.Pool, countSQL, countArgs).Scan(&total); err != nil {
				return nil, 0, false, fmt.Errorf("counting preview items: %w", err)
			}
		}
		hasMore = total > build.offset+len(items)
		return items, total, hasMore, nil
	}

	return items, 0, hasMore, nil
}

// previewPagePlan captures the rendered SQL fragments and bound args for a
// preview page query. It is produced by buildPreviewPagePlan and consumed by
// PreviewPage (to execute) and by tests (to inspect the emitted SQL without a
// database).
type previewPagePlan struct {
	cursorTerms []queryCursorTerm
	// ctes holds optional CTE definitions (without the leading "WITH "
	// keyword) prepended to the paged SELECT. cteArgs are bound at the
	// front of the final arg list — the CTE definitions reference $1..$N
	// for cteArgs, and the rest of the SQL has been rebased to start at
	// argIdx (len(cteArgs)+1). Used by the user_last_watched CTE
	// injection (audit 2026-05-01 §3.1 Pattern B).
	ctes    []string
	cteArgs []any
	// fromClausePaged is the FROM clause for the paged query (includes any
	// sort-plan joins).
	fromClausePaged string
	// fromClauseCount is the FROM clause for exact totals. It includes filter
	// joins, but intentionally excludes sort-only joins.
	fromClauseCount   string
	whereClause       string
	streamsDateViewed bool
	// typeWheres, when set, are whereClause narrowed to each of the scope's
	// types, which cursorSQL pages one at a time (see buildPreviewPagePlan).
	typeWheres            []string
	args                  []any
	orderBy               string
	sortArgs              []any
	limit                 int
	offset                int
	maxResults            int
	limitArgIdx           int
	deferEpisodeHydration bool
	// titleKey is the scope's title sort key, which title order sorts by and
	// the letter index files items under. It binds no arguments.
	titleKey string
	// titleOrder is true when the plan sorts by the scope's title key with no
	// source ordering. Seek anchors apply only to it.
	titleOrder bool
	// shows, when set, pages a date-added episode page shows first (see
	// episode_date_added_page.go).
	shows *episodeShowsPage
	// episodeFilePage reads the ordered keys before hydrating the episodes.
	episodeFilePage bool
	// countAlternatives, when set, are plans that match between them what this
	// plan matches; countSQL counts their union (see countAlternatives).
	countAlternatives []previewPagePlan
}

// countSQL renders a count-only query that returns the total number of rows
// matching the plan's WHERE clause, ignoring LIMIT/OFFSET/ORDER BY. PreviewPage
// uses it when callers need an exact total; keeping the count separate lets the
// data SELECT use top-N/index plans instead of forcing COUNT(*) OVER () across
// every matching row. Wraps the inner query in `SELECT COUNT(*) FROM (...) sub`
// so any GROUP BY in the inner query is preserved.
//
// Bind cteArgs + args only. Sort-only joins and their args are intentionally
// excluded because ordering does not affect the filtered row count.
func (p previewPagePlan) countSQL() (string, []any) {
	if len(p.countAlternatives) > 0 {
		return p.alternativesCountSQL()
	}
	args := append([]any{}, p.cteArgs...)
	args = append(args, p.args...)
	withClause := ""
	if len(p.ctes) > 0 {
		withClause = "WITH " + strings.Join(p.ctes, ",\n") + "\n"
	}
	if p.maxResults > 0 {
		countLimitArgIdx := len(args) + 1
		args = append(args, p.maxResults)
		sql := fmt.Sprintf(
			"%sSELECT COUNT(*) FROM (SELECT 1 %s %s LIMIT $%d) sub",
			withClause, p.fromClauseCount, p.whereClause, countLimitArgIdx,
		)
		return sql, args
	}
	sql := fmt.Sprintf(
		"%sSELECT COUNT(*) FROM (SELECT 1 %s %s) sub",
		withClause, p.fromClauseCount, p.whereClause,
	)
	return sql, args
}

func (p previewPagePlan) titleIDsSQL(filterTitleTypes bool) (string, []any) {
	args := append([]any{}, p.cteArgs...)
	args = append(args, p.args...)
	args = append(args, p.sortArgs...)
	args = append(args, p.limit)
	whereClause := p.whereClause
	if filterTitleTypes {
		typeArgIdx := len(args) + 1
		args = append(args, userstore.AllowanceTitleTypes)
		if strings.TrimSpace(whereClause) == "" {
			whereClause = fmt.Sprintf("WHERE mi.type = ANY($%d)", typeArgIdx)
		} else {
			whereClause = fmt.Sprintf("%s AND mi.type = ANY($%d)", whereClause, typeArgIdx)
		}
	}
	withClause := ""
	if len(p.ctes) > 0 {
		withClause = "WITH " + strings.Join(p.ctes, ",\n") + "\n"
	}
	sql := fmt.Sprintf(
		`%sSELECT mi.content_id, mi.type %s %s %s LIMIT $%d`,
		withClause,
		p.fromClausePaged,
		whereClause,
		p.orderBy,
		p.limitArgIdx,
	)
	return sql, args
}

// pagedSQL renders the final paged SELECT and returns it together with the
// fully-bound arg list. When includeTotal is false we ask the database for one
// extra row to detect more pages without an exact count. Exact totals are
// handled by countSQL instead of COUNT(*) OVER () so the page query can stop
// after the requested rows.
func (p previewPagePlan) pagedSQL(includeTotal bool) (string, []any) {
	queryLimit := p.limit
	if !includeTotal && (p.maxResults <= 0 || p.offset+p.limit < p.maxResults) {
		queryLimit++
	}
	args := append([]any{}, p.cteArgs...)
	args = append(args, p.args...)
	args = append(args, p.sortArgs...)
	args = append(args, queryLimit)
	offsetClause := ""
	if p.offset > 0 {
		offsetArgIdx := p.limitArgIdx + 1
		offsetClause = fmt.Sprintf(" OFFSET $%d", offsetArgIdx)
		args = append(args, p.offset)
	}
	// mangaCountColumns feeds the Vols/Ch poster chip on manga cards; the
	// library page browses through this preview path, not BrowseRepository.
	selectList := qualifiedListItemColumns("mi") + ", " + mangaCountColumns("mi")
	withClause := ""
	if len(p.ctes) > 0 {
		withClause = "WITH " + strings.Join(p.ctes, ",\n") + "\n"
	}
	// Source-specific builders can add CTEs after the base plan is built.
	// Keep those plans on the original renderer with their complete bindings.
	if p.deferEpisodeHydration && len(p.ctes) == 0 {
		// The episode base has one row per content ID. Selecting those IDs
		// first lets PostgreSQL prune metadata/season joins from the skipped
		// prefix. Hydrate and sort only the selected page in the same statement
		// snapshot; the original title order includes the content-ID tie-break.
		sql := fmt.Sprintf(`WITH page_ids AS MATERIALIZED (
			SELECT mi.content_id %s %s %s LIMIT $%d%s
		) SELECT %s %s
		JOIN page_ids ON page_ids.content_id = mi.content_id
		%s`, p.fromClausePaged, p.whereClause, p.orderBy, p.limitArgIdx, offsetClause,
			selectList, p.fromClausePaged, p.orderBy)
		return sql, args
	}
	sql := fmt.Sprintf(
		`%sSELECT %s %s %s %s LIMIT $%d%s`,
		withClause,
		selectList,
		p.fromClausePaged,
		p.whereClause,
		p.orderBy,
		p.limitArgIdx,
		offsetClause,
	)
	return sql, args
}

// buildPreviewPagePlan assembles the WHERE clause, FROM clause, args, and sort
// plan for a preview-page query. It performs no I/O. PreviewPage uses it to
// run the actual queries; tests use it (via buildPreviewPageSQL) to assert the
// emitted SQL.
func (e *QueryExecutor) buildPreviewPagePlan(
	def QueryDefinition,
	access AccessFilter,
	limit int,
	offset int,
) (previewPagePlan, error) {
	def = def.Normalize()
	allowPersonalized := strings.TrimSpace(access.ProfileID) != ""
	if err := def.ValidateWithOptions(allowPersonalized, allowPersonalized); err != nil {
		return previewPagePlan{}, err
	}

	libraryIDs, libraryScopeEmpty := access.LibraryScope(def.LibraryIDs)

	// Scope can be set externally (e.g. catalog resolver pre-fills it from
	// the request) or implied by the query definition's MediaScope (e.g.
	// section fetchers construct executors without setting Scope and rely
	// on def.MediaScope being authoritative). Without this fallback, an
	// "episode" def routed through a bare executor would keep the default
	// media_items base relation while QueryBuilder emits mi.episode_air_date.
	effectiveScope := e.Scope
	if effectiveScope == "" {
		effectiveScope = def.MediaScope
	}

	if e.cursorPage && isEpisodeCatalogScope(effectiveScope) && len(libraryIDs) == 1 {
		if plan, ok, err := e.episodeFileCursorPlan(def, access, limit); ok || err != nil {
			return plan, err
		}
	}

	baseRelation := e.BaseRelationSQL
	baseArgs := []any(nil)
	libraryScopeHandledInBaseRelation := false
	if isEpisodeCatalogScope(effectiveScope) {
		var handled bool
		baseRelation, baseArgs, handled = episodeCatalogBaseRelationForLibraries(
			libraryIDs,
			access.DisabledLibraryIDs,
			1,
			e.pagesByDateAdded(def, libraryIDs),
		)
		libraryScopeHandledInBaseRelation = handled
		if e.historySource && !handled && !libraryScopeEmpty {
			baseRelation = episodeHistoryBaseRelation
		}
	}
	if strings.TrimSpace(baseRelation) == "" {
		baseRelation = mediaItemsBaseRelation
	}

	builder := NewQueryBuilder("mi").
		WithArgIdx(len(baseArgs)+1).
		WithUserScope(access.UserID, access.ProfileID).
		WithMediaScope(effectiveScope).
		WithLibraryScope(libraryIDs)
	if baseRelation == mediaItemsBaseRelation {
		builder.WithMediaItemsRelation()
	}
	if e.limitsCandidates(access) {
		builder.WithPerRowCompletion()
	}
	if e.InlineRulePredicates {
		builder.WithInlineRulePredicates()
	}
	if e.listedTitles {
		builder.WithListedTitles()
	}
	if e.cursorPage && e.streamsDateViewed(def, effectiveScope, access) {
		builder.WithDateViewedStream()
		// The stream already selects visible completed plays. Its gate
		// guarantees the watched rule is the entire filter.
		def.Groups = nil
	}
	filterWhere, filterArgs, err := builder.Build(def)
	if err != nil {
		return previewPagePlan{}, err
	}
	filterArgOffset := len(baseArgs)
	filterWhere = rebindSQLPlaceholders(filterWhere, filterArgOffset)

	var conditions []string
	args := append(append([]any{}, baseArgs...), filterArgs...)
	argIdx := builder.ArgIdx() + filterArgOffset

	sourceArgShift := argIdx - 1
	sourceCTE, sourceJoin := "", ""
	if e.SourceCTE != "" {
		sourceCTE = rebindSQLPlaceholders(e.SourceCTE, sourceArgShift)
	}
	if e.SourceJoin != "" {
		sourceJoin = rebindSQLPlaceholders(e.SourceJoin, sourceArgShift)
	}
	if e.SourceWhere != "" {
		conditions = append(conditions, "("+rebindSQLPlaceholders(e.SourceWhere, sourceArgShift)+")")
	}
	if e.SourceWhere != "" || sourceJoin != "" || sourceCTE != "" {
		args = append(args, e.SourceArgs...)
		argIdx += len(e.SourceArgs)
	}
	if filterWhere != "" {
		// QueryBuilder.Build returns a parenthesized expression, so AND-ing
		// access, library, and other outer constraints onto it cannot let a
		// match-any OR arm escape them.
		conditions = append(conditions, filterWhere)
	}
	var typeTest *scopeTypeTest
	if def.MediaScope != "" && !isEpisodeCatalogScope(def.MediaScope) {
		scopeTypes := MediaScopeItemTypes(def.MediaScope)
		if len(scopeTypes) == 1 {
			conditions = append(conditions, fmt.Sprintf("mi.type = $%d", argIdx))
			args = append(args, scopeTypes[0])
		} else {
			typeTest = &scopeTypeTest{position: len(conditions), argIdx: argIdx, types: len(scopeTypes)}
			conditions = append(conditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
			args = append(args, scopeTypes)
		}
		argIdx++
	}
	libScopeWhere, libScopeArgs, hasLibraryScope := "", []any(nil), false
	if !libraryScopeHandledInBaseRelation {
		libScopeWhere, libScopeArgs, hasLibraryScope = buildLibraryScopeJoin(
			libraryIDs,
			access.DisabledLibraryIDs,
			argIdx,
			def.MediaScope,
			catalogLibraryContentExprForScope(def.MediaScope, "mi"),
		)
	}
	if hasLibraryScope {
		// The single-library date sort inner joins this membership. Repeating
		// it as an EXISTS makes PostgreSQL underestimate the matches and sort
		// the library. Counts omit the sort join and still need the test.
		// Keep it for a title filter too: without it, a filter few titles
		// match, such as one year, walks the library in date order.
		sortScopesPage := baseRelation == mediaItemsBaseRelation && !isEpisodeCatalogScope(def.MediaScope) &&
			filterWhere == "" && e.pagesByDateAdded(def, libraryIDs) && len(access.DisabledLibraryIDs) == 0
		if !sortScopesPage {
			conditions = append(conditions, libScopeWhere)
			args = append(args, libScopeArgs...)
			argIdx += len(libScopeArgs)
		}
	} else if baseRelation == mediaItemsBaseRelation {
		// Other relations (episodes, the search cursor's pre-filtered union)
		// carry their own membership.
		conditions = append(conditions, listingMembershipWhere(e.historySource))
	}
	if libraryScopeEmpty {
		conditions = append(conditions, "1 = 0")
	}
	if access.AllowedContentIDs != nil {
		if len(access.AllowedContentIDs) == 0 {
			conditions = append(conditions, "1 = 0")
		} else {
			conditions = append(conditions, fmt.Sprintf("mi.content_id = ANY($%d)", argIdx))
			args = append(args, access.AllowedContentIDs)
			argIdx++
		}
	}

	accessStart := len(conditions)
	if isEpisodeCatalogScope(effectiveScope) {
		applyEpisodeRelationAccessFilter("mi", access, &conditions, &args, &argIdx)
	} else {
		applyAccessFilter("mi", access, &conditions, &args, &argIdx)
	}
	accessEnd := len(conditions)

	if e.SnapshotAt != nil {
		conditions = append(conditions, fmt.Sprintf("mi.created_at <= $%d", argIdx))
		args = append(args, *e.SnapshotAt)
		argIdx++
	}

	// Manga chapters (type='ebook' rows linked into a manga series) are internal
	// sub-units and must never surface as standalone catalog items.
	conditions = append(conditions, MangaChapterExclusionWhere("mi"))
	mangaEnd := len(conditions)

	if prefix := strings.TrimSpace(access.NamePrefix); prefix != "" {
		// Match only the scope-specific sort key that title sorting orders by,
		// like sortTitlePrefixCondition in browse.go: title="The Office" with
		// sort_title="Office, The" belongs under O, not also under T.
		condition, arg := namePrefixCondition(builder.normalizedTitleExpr(), prefix, argIdx)
		conditions = append(conditions, condition)
		args = append(args, arg)
		argIdx++
	}

	if e.cursorPage && e.sortWindow != nil {
		condition, windowArgs := e.sortWindow.condition(argIdx)
		conditions = append(conditions, condition)
		args = append(args, windowArgs...)
		argIdx += len(windowArgs)
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}
	fromClauseBase := "FROM " + baseRelation
	if sourceJoin != "" {
		fromClauseBase += " " + sourceJoin
	}
	fromClauseCount := fromClauseBase

	limit, offset, maxResults := normalizePreviewPageBounds(def, limit, offset)
	sortPlan, err := builder.WithArgIdx(argIdx).BuildSortPlan(def.Sort)
	if err != nil {
		return previewPagePlan{}, err
	}
	if len(e.SourceOrder) > 0 {
		terms := append([]queryCursorTerm(nil), e.SourceOrder...)
		clauses := make([]string, len(terms))
		for i := range terms {
			terms[i].expression = rebindSQLPlaceholders(terms[i].expression, sourceArgShift)
			direction := cursorSQLAscending
			if terms[i].descending {
				direction = cursorSQLDescending
			}
			nulls := "NULLS FIRST"
			if terms[i].nullsLast {
				nulls = "NULLS LAST"
			}
			clauses[i] = terms[i].expression + " " + direction + " " + nulls
		}
		sortPlan = QuerySortPlan{OrderBy: "ORDER BY " + strings.Join(clauses, ", "), terms: terms}
	}
	fromClausePaged := fromClauseBase
	if sortPlan.Source != "" {
		fromClausePaged = dateViewedStreamFrom(sortPlan.Source, baseRelation)
	}
	if len(sortPlan.Joins) > 0 {
		fromClausePaged += " " + strings.Join(sortPlan.Joins, " ")
	}
	limitArgIdx := argIdx + len(sortPlan.Args)
	typeWheres := e.perTypeWheres(typeTest, conditions, baseRelation, sourceJoin, sortPlan)

	var ctes []string
	var cteArgs []any
	if sourceCTE != "" {
		ctes = append(ctes, sourceCTE)
	}
	// When the filter clause references last_watched, the QueryBuilder flips
	// requireUserHistoryCTE so we splice in the user_last_watched CTE and a
	// LEFT JOIN aliased uhist (audit 2026-05-01 §3.1 Pattern B). The CTE
	// args are bound at $1, $2 — every other placeholder shifts by 2.
	if builder.RequiresUserHistoryCTE() {
		const cteShift = 2
		cteArgs = builder.UserHistoryCTEArgs()
		for i := range ctes {
			ctes[i] = rebindSQLPlaceholders(ctes[i], cteShift)
		}
		ctes = append([]string{UserHistoryCTESQL(1)}, ctes...)

		fromClausePaged = rebindSQLPlaceholders(fromClausePaged, cteShift)
		fromClauseCount = rebindSQLPlaceholders(fromClauseCount, cteShift)
		whereClause = rebindSQLPlaceholders(whereClause, cteShift)
		rebindEachSQLPlaceholders(typeWheres, cteShift)
		sortPlan.OrderBy = rebindSQLPlaceholders(sortPlan.OrderBy, cteShift)
		for i := range sortPlan.terms {
			sortPlan.terms[i].expression = rebindSQLPlaceholders(sortPlan.terms[i].expression, cteShift)
		}
		fromClausePaged += " LEFT JOIN user_last_watched uhist ON uhist.media_item_id = mi.content_id"
		fromClauseCount += " LEFT JOIN user_last_watched uhist ON uhist.media_item_id = mi.content_id"
		limitArgIdx += cteShift
	}

	titleOrder := NormalizeQuerySort(def.Sort).Field == querySortTitle && len(e.SourceOrder) == 0

	plan := previewPagePlan{
		cursorTerms:       sortPlan.terms,
		streamsDateViewed: sortPlan.Source != "",
		ctes:              ctes,
		cteArgs:           cteArgs,
		fromClausePaged:   fromClausePaged,
		fromClauseCount:   fromClauseCount,
		whereClause:       whereClause,
		typeWheres:        typeWheres,
		args:              args,
		orderBy:           sortPlan.OrderBy,
		sortArgs:          sortPlan.Args,
		limit:             limit,
		offset:            offset,
		maxResults:        maxResults,
		limitArgIdx:       limitArgIdx,
		titleKey:          builder.normalizedTitleExpr(),
		titleOrder:        titleOrder,
		// Keep non-episode relations, sort joins, history CTEs and source-ordered
		// plans on their existing paths. Only the built-in episode relation
		// guarantees the unique IDs and simple, deterministic title sort required
		// by deferred hydration.
		deferEpisodeHydration: isEpisodeCatalogScope(effectiveScope) && offset > 0 &&
			titleOrder && len(sortPlan.Joins) == 0 && len(ctes) == 0 && e.SourceJoin == "",
	}
	// See episode_date_added_page.go for the pages that take their own form.
	if isEpisodeCatalogScope(effectiveScope) && e.pagesByDateAdded(def, libraryIDs) {
		plan.shows = episodeShowsPageFor(def, libraryIDs, access, sortPlan, conditions, filterWhere,
			conditions[accessStart:accessEnd], conditions[accessEnd:mangaEnd])
	}
	if e.GroupByWork {
		return plan.groupedByWork(), nil
	}
	return plan, nil
}

func normalizePreviewPageBounds(def QueryDefinition, limit int, offset int) (int, int, int) {
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	if def.Limit == nil || *def.Limit <= 0 {
		return limit, offset, 0
	}

	maxResults := *def.Limit
	remaining := maxResults - offset
	if remaining <= 0 {
		return 0, offset, maxResults
	}
	if limit > remaining {
		limit = remaining
	}
	return limit, offset, maxResults
}

// buildPreviewPageSQL is a test-friendly facade over buildPreviewPagePlan that
// returns the rendered paged SELECT plus the bound args. It performs no I/O.
// includeTotal only controls whether the page query fetches exactly limit rows
// or an extra row for has-more detection; exact totals are rendered separately
// by previewPagePlan.countSQL.
func (e *QueryExecutor) buildPreviewPageSQL(
	def QueryDefinition,
	access AccessFilter,
	limit int,
	offset int,
	includeTotal bool,
) (string, []any, error) {
	build, err := e.buildPreviewPagePlan(def, access, limit, offset)
	if err != nil {
		return "", nil, err
	}
	sql, args := build.pagedSQL(includeTotal)
	return sql, args, nil
}

// escapePrefixForLike lower-cases the prefix and escapes %, _, and \ so the
// resulting string is safe to use as a LIKE pattern with ESCAPE '\'.
func escapePrefixForLike(s string) string {
	return escapeLikeLiteral(strings.ToLower(strings.TrimSpace(s)))
}

// escapeLikeLiteral escapes LIKE wildcards and the escape character itself
// for use with ESCAPE '\', leaving case to the database.
func escapeLikeLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// buildLibraryScopeJoin returns a WHERE clause that scopes the outer query
// to items whose library membership matches the allow/deny lists. The clause
// is an EXISTS / NOT EXISTS semi-join that uses membership indexes
// directly without fanning out for items present in multiple libraries — Audit
// Pattern D (2026-05-01 §3 Pattern D). The prior
// shape wrapped the join in a SELECT DISTINCT subquery to defuse that
// fanout; the DISTINCT was load-bearing because the PK is on the (content,
// folder) PAIR, not on content alone. EXISTS is the canonical non-fanout
// idiom and lets the planner hash-semi-join.
//
// Returns the WHERE clause (without a leading "AND"), the bound args, and a
// boolean indicating whether scoping was applied. The caller appends the
// clause to its conditions slice and the args to its arg list.
func buildLibraryScopeJoin(
	allowedLibraryIDs,
	disabledLibraryIDs []int,
	argIdx int,
	mediaScope string,
	itemContentExpr string,
) (string, []any, bool) {
	if len(allowedLibraryIDs) == 0 && len(disabledLibraryIDs) == 0 {
		return "", nil, false
	}

	if strings.TrimSpace(itemContentExpr) == "" {
		itemContentExpr = "mi.content_id"
	}
	tableName, keyColumn := catalogLibraryMembershipTableAndKeyForScope(mediaScope)

	clauses := make([]string, 0, 2)
	args := make([]any, 0, 2)

	if len(allowedLibraryIDs) > 0 {
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM %s mil_scope_in WHERE mil_scope_in.%s = %s AND mil_scope_in.media_folder_id = ANY($%d))`,
			tableName, keyColumn, itemContentExpr, argIdx,
		))
		args = append(args, allowedLibraryIDs)
		argIdx++
	}

	if len(disabledLibraryIDs) > 0 {
		// Match per-item access: a disabled-only scope must not admit orphan
		// items through a vacuous NOT EXISTS.
		if len(allowedLibraryIDs) == 0 {
			clauses = append(clauses, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM %s mil_scope_in WHERE mil_scope_in.%s = %s)`,
				tableName, keyColumn, itemContentExpr,
			))
		}
		clauses = append(clauses, fmt.Sprintf(
			`NOT EXISTS (SELECT 1 FROM %s mil_scope_out WHERE mil_scope_out.%s = %s AND mil_scope_out.media_folder_id = ANY($%d))`,
			tableName, keyColumn, itemContentExpr, argIdx,
		))
		args = append(args, disabledLibraryIDs)
		argIdx++
	}

	if isEpisodeCatalogScope(mediaScope) {
		parentAccess := AccessFilter{DisabledLibraryIDs: disabledLibraryIDs}
		if len(allowedLibraryIDs) > 0 {
			parentAccess.AllowedLibraryIDs = allowedLibraryIDs
		}
		var parentClauses []string
		appendEpisodeParentLibraryAccessByEpisodeID(itemContentExpr, parentAccess, &parentClauses, &args, &argIdx)
		clauses = append(clauses, parentClauses...)
	}

	return strings.Join(clauses, " AND "), args, true
}

func intersectInts(a, b []int) []int {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	allowed := make(map[int]struct{}, len(b))
	for _, value := range b {
		allowed[value] = struct{}{}
	}
	var result []int
	seen := make(map[int]struct{})
	for _, value := range a {
		if _, ok := allowed[value]; !ok {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

var sqlPlaceholderPattern = regexp.MustCompile(`\$(\d+)`)

func rebindSQLPlaceholders(sql string, offset int) string {
	if offset <= 0 || strings.TrimSpace(sql) == "" {
		return sql
	}
	return sqlPlaceholderPattern.ReplaceAllStringFunc(sql, func(match string) string {
		value, err := strconv.Atoi(match[1:])
		if err != nil {
			return match
		}
		return fmt.Sprintf("$%d", value+offset)
	})
}

// scopeTypeTest is where a several-type scope's test sits in a plan's
// conditions and the argument that binds the scope's types as one array.
type scopeTypeTest struct {
	position, argIdx, types int
}

// perTypeWheres returns conditions as one WHERE clause per type of the
// scope, each testing a single type in place of the scope's test, when a page
// of the plan is read one type at a time; nil otherwise. No index orders several types' rows by created_at together, so a
// several-type page in that order would sort every match. Each type's own
// rows come in that order from (type, created_at), and the page's rows are
// among the first of their type, so cursorSQL pages each type separately
// and merges them. The merge rejoins media_items, so only a plan whose order
// reads media_items alone qualifies.
func (e *QueryExecutor) perTypeWheres(test *scopeTypeTest, conditions []string, baseRelation, sourceJoin string, sortPlan QuerySortPlan) []string {
	if test == nil || e.GroupByWork || baseRelation != mediaItemsBaseRelation || sourceJoin != "" ||
		len(e.SourceOrder) > 0 || len(sortPlan.Joins) > 0 || len(sortPlan.terms) == 0 ||
		sortPlan.terms[0].expression != "mi.created_at" {
		return nil
	}
	wheres := make([]string, test.types)
	for i := range wheres {
		typeConditions := slices.Clone(conditions)
		typeConditions[test.position] = fmt.Sprintf("mi.type = ($%d::text[])[%d]", test.argIdx, i+1)
		wheres[i] = "WHERE " + strings.Join(typeConditions, " AND ")
	}
	return wheres
}

// rebindEachSQLPlaceholders shifts the placeholders of every fragment by shift.
func rebindEachSQLPlaceholders(fragments []string, shift int) {
	for i := range fragments {
		fragments[i] = rebindSQLPlaceholders(fragments[i], shift)
	}
}

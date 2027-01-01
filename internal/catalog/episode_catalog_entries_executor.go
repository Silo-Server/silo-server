package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/models"
)

type episodeCatalogEntryPageRow struct {
	episodeID string
	addedAt   time.Time
}

type episodeCatalogUserStatePlan struct {
	entryDef             QueryDefinition
	source               string
	alias                string
	positiveSource       bool
	userClauses          []string
	userArgs             []any
	sortField            string
	sortOrder            string
	sortOnly             bool
	requiresFullPageGate bool
	requireProgressRatio bool
}

// applyEpisodeCatalogAccessFilter applies the section access constraints the
// episode_catalog_entries table supports. The table has no `type` column, so
// the compat audiobook/podcast media-type exclusion cannot be expressed here:
// emitting `NOT (ece.type = ANY(...))` raised SQLSTATE 42703 and degraded the
// whole query to empty. The exclusion is therefore dropped on this path.
//
// Dropping it is NOT a no-op masquerading as cosmetic: episode_catalog_entries
// is NOT episodes-of-TV-series only — episode_libraries is populated from any
// media_files row with a non-null episode_id, so podcast episodes
// (media_items.type = 'podcast') also land here. What keeps non-TV episodes out
// of episode-scoped results is library scoping plus the `si.type = 'series'`
// guard in episodeCatalogSelectBody (hydration), not the media-type clause.
// content_rating filtering is preserved here (that column exists). Every row
// here is an episode, so excluding the episode type matches nothing.
//
// The parent series must belong to libraryID, the one library the read
// resolved to, as the general episode relation requires; the viewer's wider
// allowlist would admit a series filed only in another library.
//
// Because hydration's si.type='series' guard drops non-series rows AFTER the
// page/count scans select them, the scan and hydration would otherwise diverge:
// pages could under-fill and TotalRecordCount could count rows that never
// render. episodeCatalogSeriesParentGuard re-expresses that same constraint at
// the entry-scan level so both queries stay aligned with hydration.
//
// It returns the positions in whereParts of the two parent-series checks (the
// series is in libraryID, and it is a series), which episodeCatalogFencedWhere
// fences for short pages and seeks.
func applyEpisodeCatalogAccessFilter(libraryID int, access AccessFilter, whereParts *[]string, args *[]any, argIdx *int) (parentChecks []int) {
	if len(access.DisabledLibraryIDs) > 0 {
		*whereParts = append(*whereParts,
			"EXISTS (SELECT 1 FROM episode_libraries el_scope_any WHERE el_scope_any.episode_id = ece.episode_id)",
		)
		*whereParts = append(*whereParts, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM episode_libraries el_scope_out WHERE el_scope_out.episode_id = ece.episode_id AND el_scope_out.media_folder_id = ANY($%d))",
			*argIdx,
		))
		*args = append(*args, access.DisabledLibraryIDs)
		*argIdx++
	}
	parentAccess := AccessFilter{AllowedLibraryIDs: []int{libraryID}, DisabledLibraryIDs: access.DisabledLibraryIDs}
	// With AllowedLibraryIDs set, the first predicate appended is the
	// series-in-library EXISTS.
	parentChecks = append(parentChecks, len(*whereParts))
	appendEpisodeParentLibraryAccess("ece.series_id", parentAccess, whereParts, args, argIdx)
	if slices.Contains(access.ExcludedMediaTypes, "episode") {
		*whereParts = append(*whereParts, "1 = 0")
	}
	// Episodes pass through their series' allowance, so the maturity limits
	// key on ece.series_id; ExcludedMediaTypes was handled above.
	ApplyEpisodeMaturityLimits("ece", access, whereParts, args, argIdx)
	parentChecks = append(parentChecks, len(*whereParts))
	*whereParts = append(*whereParts, episodeCatalogSeriesParentGuard)
	return parentChecks
}

// episodeCatalogFencedRowLimit is the most entries a page or seek may read, in
// sort order, and still use the fenced WHERE. A fenced read probes both parent
// checks for every entry it passes, so its cost grows with the offset; up to
// this many entries that stays within milliseconds. A deeper read keeps the
// unfenced WHERE, which the planner answers with hash joins once it expects to
// read that far. Measured on a production-sized catalog, a fenced read costs
// about two index probes per entry passed and the unfenced hash joins have a
// fixed cost of 10-40 ms, so the two cross in the low thousands of entries.
const episodeCatalogFencedRowLimit = 1000

// episodeCatalogFencedWhere renders whereParts for a short page or seek, with
// the parent-series checks at parentChecks fenced by OFFSET 0. A check that is
// not a single EXISTS (...) stays unfenced, so a change to the shape of those
// predicates falls back to the unfenced plan instead of producing invalid SQL.
//
// Unfenced, PostgreSQL pulls both checks up into semi-joins and costs them as
// independent filters, although nearly every entry in the library passes both.
// For a small library, or a viewer with a rating or advisory-age limit, the
// estimate then drops below the page size, and the planner gathers and sorts
// every match instead of walking the sort index, which turns a page of
// milliseconds into one of seconds. Fenced, each check is a per-row probe on
// the rows the walk reaches.
//
// The total, and any read past episodeCatalogFencedRowLimit, keeps the
// unfenced form: reading most of a large library needs the hash joins the
// fence rules out, and runs several times slower fenced.
func episodeCatalogFencedWhere(whereParts []string, parentChecks []int) string {
	parts := slices.Clone(whereParts)
	for _, i := range parentChecks {
		if p := parts[i]; strings.HasPrefix(p, "EXISTS (") && strings.HasSuffix(p, ")") {
			parts[i] = strings.TrimSuffix(p, ")") + " OFFSET 0)"
		}
	}
	return "WHERE " + strings.Join(parts, " AND ")
}

// The parent checks and file checks have different costs. Only short pages
// fence the parents. Every bounded read can skip a long prefix of titles
// rejected by a file rule, even when its offset is small.
type episodeCatalogWhere struct {
	total, page, shortPage string
}

// episodeCatalogQuery is a definition rendered against
// episode_catalog_entries. A page and its total share the same arguments.
type episodeCatalogQuery struct {
	// empty marks a definition that matches nothing for this viewer.
	empty    bool
	withCTEs string
	from     string
	sortJoin string
	where    episodeCatalogWhere
	orderBy  string
	args     []any
	// requiresFullPageGate sends a short page to the general query; see
	// episodeCatalogUserStatePlan.
	requiresFullPageGate bool
	// titleBearing marks a definition with a title or show-title rule.
	titleBearing bool
	// checkSpanReconcile is true for resolution and bitrate sorts so the
	// indexed page query probes episode_catalog_span_reconcile once and
	// reconciles pending multi-episode/renumber markers before re-reading.
	checkSpanReconcile bool
	libraryID          int
	libraryArgIdx      int
}

// episodeCatalogShowTitleJoin adds the parent series' title for a show-title
// rule. It joins on the primary key, so it adds no rows.
const episodeCatalogShowTitleJoin = " JOIN media_items ece_show ON ece_show.content_id = ece.series_id"

// episodeCatalogTitleRules reports whether any rule of the normalized def
// names title or show_title (titleBearing), and whether any names show_title.
// Every title-specific decision of this path reads it.
func episodeCatalogTitleRules(def QueryDefinition) (titleBearing, showTitle bool) {
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			switch rule.Field {
			case querySortTitle:
				titleBearing = true
			case ruleFieldShowTitle:
				titleBearing, showTitle = true, true
			}
		}
	}
	return titleBearing, showTitle
}

// readWhere returns the WHERE for a page or seek that reads up to rows entries
// in sort order.
func (q episodeCatalogQuery) readWhere(rows int) string {
	if rows <= episodeCatalogFencedRowLimit {
		return q.where.shortPage
	}
	return q.where.page
}

// episodeCatalogDeclinesTitleRoute reports whether a title-bearing def must be
// answered by the general path: a rule on a file or time fact, a sort on one,
// or a progress filter with a progress sort. The one-library path answers
// those differently from the general relation, so a title rule never moves them.
//
// It reads def as the caller passed it (normalized), before
// extractEpisodeCatalogUserStatePlan moves the user-state rules out of the
// groups, and counts every operator: isSameFileTechnicalRule skips is_not, but
// the one-library path still reads a different file fact for it.
//
// The progress part: once a user-state rule is present, extraction drops the
// progress-ratio gate (COALESCE(uwp.duration_seconds, 0) > 0), so a stored
// negative duration with a positive position sorts first here and last (NULL)
// on the general path, which breaks order parity.
func episodeCatalogDeclinesTitleRoute(def QueryDefinition) bool {
	if titleBearing, _ := episodeCatalogTitleRules(def); !titleBearing {
		return false
	}
	sortField := NormalizeQuerySort(def.Sort).Field
	if sortField == querySortResolution || sortField == querySortBitrate {
		return true
	}
	progressFilter := false
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			if slices.Contains(episodeCatalogTitleDeclinedFields, rule.Field) {
				return true
			}
			if value, ok := rule.Value.(bool); rule.Field == ruleFieldInProgress && ok && value {
				progressFilter = true
			}
		}
	}
	return progressFilter && sortField == querySortProgress
}

// Rule fields the title route reads by name. They are rule names, not sort
// names: a sort field of the same spelling can change without moving them.
const (
	ruleFieldResolution       = "resolution"
	ruleFieldHDR              = "hdr"
	ruleFieldDolbyVision      = "dolby_vision"
	ruleFieldBitrate          = "bitrate"
	ruleFieldAudioLanguage    = "audio_language"
	ruleFieldSubtitleLanguage = "subtitle_language"
	ruleFieldAddedAt          = "added_at"
	ruleFieldLastWatched      = "last_watched"
	ruleFieldInProgress       = "in_progress"
)

// episodeCatalogTitleDeclinedFields are the rule fields that send a
// title-bearing definition to the general path: file facts and times.
var episodeCatalogTitleDeclinedFields = []string{
	ruleFieldResolution, ruleFieldHDR, ruleFieldDolbyVision, ruleFieldBitrate,
	ruleFieldAudioLanguage, ruleFieldSubtitleLanguage, ruleFieldAddedAt, ruleFieldLastWatched,
}

// usesEpisodeCatalogQueries reports whether the executor may answer from
// episode_catalog_entries: work grouping and source predicates exist only on
// the general query.
func (e *QueryExecutor) usesEpisodeCatalogQueries() bool {
	return !e.GroupByWork && e.SourceWhere == "" && e.SourceJoin == "" && len(e.SourceOrder) == 0
}

// episodeCatalogTotalQuery renders every row of def against
// episode_catalog_entries, choosing between the user-state and entry queries
// as PreviewPage does for a page with its total. ok is false when neither
// applies and the general query must answer.
func (e *QueryExecutor) episodeCatalogTotalQuery(def QueryDefinition, access AccessFilter) (episodeCatalogQuery, bool, error) {
	if !e.usesEpisodeCatalogQueries() {
		return episodeCatalogQuery{}, false, nil
	}
	q, ok, err := e.episodeCatalogUserStateQuery(def, access, true)
	if err == nil && !ok {
		q, ok, err = e.episodeCatalogEntriesQuery(def, access)
	}
	return q, ok, err
}

// episodeCatalogCountQuery renders the total PreviewPage reports for def from
// episode_catalog_entries. ok is false when the general query must count.
func (e *QueryExecutor) episodeCatalogCountQuery(def QueryDefinition, access AccessFilter) (string, []any, bool, error) {
	q, ok, err := e.episodeCatalogTotalQuery(def, access)
	if err != nil || !ok {
		return "", nil, ok, err
	}
	if q.empty {
		return "SELECT 0", nil, true, nil
	}
	_, _, maxResults := normalizePreviewPageBounds(def, 1, 0)
	countSQL, countArgs := episodeCatalogCountSQL(q.withCTEs, q.from, q.where, q.args, maxResults)
	return countSQL, countArgs, true, nil
}

// episodeCatalogSeekSorts are the sorts whose episode_catalog_entries order
// is pinned to the general episode relation's, so a row number in one names
// the same episode in the other.
var episodeCatalogSeekSorts = []string{querySortTitle, defaultSortField, querySortReleaseDate, querySortLastAirDate}

// episodeCatalogSeek finds the cursor offset rows into def. Numbering rows in
// the general relation evaluates and sorts every match, so it numbers them in
// episode_catalog_entries and reads that episode's sort tuple from the general
// plan, where the cursor's pages continue. ok is false when the general query
// must seek.
func (e *QueryExecutor) episodeCatalogSeek(ctx context.Context, def QueryDefinition, access AccessFilter, plan previewPagePlan, offset int) (*QueryCursor, bool, error) {
	if !slices.Contains(episodeCatalogSeekSorts, NormalizeQuerySort(def.Sort).Field) {
		return nil, false, nil
	}
	q, ok, err := e.episodeCatalogTotalQuery(def, access)
	if err != nil || !ok {
		return nil, ok, err
	}
	if q.empty {
		return nil, true, pgx.ErrNoRows
	}
	withClause := ""
	if q.withCTEs != "" {
		withClause = "WITH " + q.withCTEs + "\n"
	}
	args := append(append([]any{}, q.args...), offset)
	sql := fmt.Sprintf("%sSELECT ece.episode_id %s%s %s %s LIMIT 1 OFFSET $%d", withClause, q.from, q.sortJoin, q.readWhere(offset+1), q.orderBy, len(args))
	// A title rule can match an episode an edit then renames, so the position
	// and the tuple are read from one snapshot, as PreviewCursorPage reads its
	// page and total. Other queries read each on the pool as before. The reader
	// is typed with the package's one-method QueryRow interface, which the pool
	// and a pgx.Tx both satisfy.
	var reader searchIndexProviderQuerier = e.Pool
	if q.titleBearing {
		tx, err := e.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, true, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		reader = tx
	}
	var episodeID string
	if err := e.queryRow(ctx, reader, sql, args).Scan(&episodeID); err != nil {
		if episodeCatalogEntriesUnavailable(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	key, err := e.queryTupleFor(ctx, reader, plan, episodeID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The projection listed an episode the general relation does not:
		// seek there instead of handing out a cursor it cannot continue.
		slog.WarnContext(ctx, "catalog: episode catalog seek target missing from the episode relation", "component", "catalog", "episode_id", episodeID)
		return nil, false, nil
	}
	return key, true, err
}

func (e *QueryExecutor) episodeCatalogUserStateQuery(
	def QueryDefinition,
	access AccessFilter,
	includeTotal bool,
) (episodeCatalogQuery, bool, error) {
	def = def.Normalize()
	effectiveScope := e.Scope
	if effectiveScope == "" {
		effectiveScope = def.MediaScope
	}
	if !isEpisodeCatalogScope(effectiveScope) || episodeCatalogDeclinesTitleRoute(def) {
		return episodeCatalogQuery{}, false, nil
	}
	if access.UserID == 0 || strings.TrimSpace(access.ProfileID) == "" {
		return episodeCatalogQuery{}, false, nil
	}
	// The general path refuses an invalid definition. Validate the title
	// definitions this route answers the same way; one without a title rule
	// keeps its answer.
	if titleBearing, _ := episodeCatalogTitleRules(def); titleBearing {
		if err := def.ValidateWithOptions(true, true); err != nil {
			return episodeCatalogQuery{}, true, err
		}
	}

	plan, ok, err := extractEpisodeCatalogUserStatePlan(def)
	if err != nil || !ok {
		return episodeCatalogQuery{}, ok, err
	}
	// A sort-only plan joins just the viewed or in-progress episodes, so it
	// can order a page but not count the definition.
	if includeTotal && plan.sortOnly {
		return episodeCatalogQuery{}, false, nil
	}

	libraryID, empty, ok := singleEpisodeCatalogLibraryID(def, access)
	if !ok {
		return episodeCatalogQuery{}, false, nil
	}
	if empty {
		return episodeCatalogQuery{empty: true}, true, nil
	}

	titleBearing, showTitle := episodeCatalogTitleRules(plan.entryDef)
	args := []any{access.UserID, access.ProfileID, libraryID}
	argIdx := 4
	whereParts := []string{"ece.media_folder_id = $3"}

	if access.AllowedContentIDs != nil {
		if len(access.AllowedContentIDs) == 0 {
			return episodeCatalogQuery{empty: true}, true, nil
		}
		whereParts = append(whereParts, fmt.Sprintf("ece.episode_id = ANY($%d)", argIdx))
		args = append(args, access.AllowedContentIDs)
		argIdx++
	}

	parentChecks := applyEpisodeCatalogAccessFilter(libraryID, access, &whereParts, &args, &argIdx)
	e.appendEpisodeCatalogViewerFilters(access, &whereParts, &args, &argIdx)

	queryWhere, queryArgs, nextArgIdx, ok, err := episodeCatalogRuleFilters(plan.entryDef, 3, argIdx, e.InlineRulePredicates)
	if err != nil || !ok {
		return episodeCatalogQuery{}, ok, err
	}
	ruleIndex := len(whereParts)
	if queryWhere.all != "" {
		whereParts = append(whereParts, queryWhere.all)
		args = append(args, queryArgs...)
		argIdx = nextArgIdx
	}

	whereParts = append(whereParts, rebindUserStateClauses(plan.userClauses, argIdx)...)
	args = append(args, plan.userArgs...)

	orderBy, ok := episodeCatalogUserStateOrderBy(plan)
	if !ok {
		return episodeCatalogQuery{}, false, nil
	}
	from := episodeCatalogUserStateFromClause(plan)
	if showTitle {
		from += episodeCatalogShowTitleJoin
	}
	checkSpanReconcile := plan.sortField == querySortResolution || plan.sortField == querySortBitrate
	return episodeCatalogQuery{
		withCTEs:             episodeCatalogUserStateCTE(plan),
		from:                 from,
		sortJoin:             episodeCatalogEntrySortJoin(plan.sortField),
		where:                queryWhere.render(whereParts, ruleIndex, parentChecks),
		orderBy:              orderBy,
		args:                 args,
		requiresFullPageGate: plan.requiresFullPageGate,
		titleBearing:         titleBearing,
		checkSpanReconcile:   checkSpanReconcile,
		libraryID:            libraryID,
		libraryArgIdx:        3,
	}, true, nil
}

var errEpisodeFileSchemaMissing = errors.New("episode file sort schema unavailable")

// Only the direct-file projection and its ordering function can trigger
// a retry. Other references in the same statement must still fail.
func episodeFileSchemaMissing(sql string, err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Position < 1 {
		return false
	}
	if pgErr.Code == "42883" {
		// In simple protocol pgx expands parameters before ORDER BY, so
		// PostgreSQL's position refers to different SQL. The qualified
		// signature is independent of the surrounding translated text.
		return strings.Contains(pgErr.Message, "public.episode_catalog_file_order(integer, boolean)")
	}
	// The projection columns precede the first parameter in both protocols.
	if pgErr.Code != "42703" {
		return false
	}
	query := []rune(sql)
	if int(pgErr.Position) > len(query) {
		return false
	}
	at := string(query[pgErr.Position-1:])
	return strings.HasPrefix(at, "ece.file_sort_override ") ||
		strings.HasPrefix(at, "ece.direct_bitrate ") ||
		strings.HasPrefix(at, "ece.direct_resolution_rank ")
}

// episodeFileCursorPlan orders a single library by the same direct-file
// maxima as mediaFileSortJoin. The offset page's maxima also include files
// spanning an episode and ignore nonpositive bitrates. File and time rules
// can likewise differ, so leave those definitions on the general relation.
func (e *QueryExecutor) episodeFileCursorPlan(def QueryDefinition, access AccessFilter, limit int) (previewPagePlan, bool, error) {
	// Match the expression indexes. Both overrides can be NULL.
	var key string
	switch def.Sort.Field {
	case querySortBitrate:
		key = "CASE WHEN ece.file_sort_override THEN ece.direct_bitrate ELSE ece.max_bitrate END"
	case querySortResolution:
		key = "CASE WHEN ece.file_sort_override THEN ece.direct_resolution_rank ELSE ece.max_resolution_rank END"
	default:
		return previewPagePlan{}, false, nil
	}
	if !e.usesEpisodeCatalogQueries() || e.SourceCTE != "" || e.InlineRulePredicates ||
		(def.MediaScope != "" && !isEpisodeCatalogScope(def.MediaScope)) ||
		(e.BaseRelationSQL != "" && e.BaseRelationSQL != episodeCatalogBaseRelation) {
		return previewPagePlan{}, false, nil
	}
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			if slices.Contains(episodeCatalogTitleDeclinedFields, rule.Field) {
				return previewPagePlan{}, false, nil
			}
		}
	}
	q, ok, err := e.episodeCatalogEntriesQuery(def, access)
	if err != nil || !ok || q.empty {
		return previewPagePlan{}, false, err
	}
	desc := def.Sort.Order != querySortAsc
	return previewPagePlan{
		episodeFilePage: true,
		fromClausePaged: fmt.Sprintf("FROM (SELECT ece.episode_id, ece.sort_key, %s AS file_key %s %s) ece", key, q.from, q.readWhere(limit+1)),
		args:            q.args,
		limit:           limit,
		orderBy:         "ORDER BY " + episodeFileOrder(desc),
		cursorTerms: []queryCursorTerm{
			{expression: "ece.file_key", kind: cursorKindNumber, descending: desc, nullsLast: true},
			{expression: "ece.sort_key", kind: cursorKindText, notNull: true},
			{expression: "ece.episode_id", kind: cursorKindText, notNull: true},
		},
	}, true, nil
}

// The signed cursor still carries the raw, nullable file key. Only the SQL
// order and seek use the indexes' non-null, ascending representation.
func episodeFileOrder(desc bool) string {
	return fmt.Sprintf("public.episode_catalog_file_order(ece.file_key, %t), ece.sort_key, ece.episode_id", desc)
}

// Compare the whole tuple in one range condition. A bound on the file key
// alone still walks all earlier titles with the same resolution.
func (p previewPagePlan) episodeFileSeek(after *QueryCursor, args []any) (string, []any, error) {
	if after.Keys[1].Value == nil || after.Keys[2].Value == nil {
		return "", nil, fmt.Errorf("%w: missing episode title key or ID", ErrCatalogCursorChanged)
	}
	desc := p.cursorTerms[0].descending
	start := len(args) + 1
	seek := fmt.Sprintf("(%s) > (public.episode_catalog_file_order($%d::integer, %t), $%d::text, $%d::text)",
		episodeFileOrder(desc), start, desc, start+1, start+2)
	var value any
	if key := after.Keys[0].Value; key != nil {
		value = *key
	}
	return seek, append(args, value, *after.Keys[1].Value, *after.Keys[2].Value), nil
}

func (e *QueryExecutor) episodeCatalogEntriesQuery(def QueryDefinition, access AccessFilter) (episodeCatalogQuery, bool, error) {
	def = def.Normalize()
	effectiveScope := e.Scope
	if effectiveScope == "" {
		effectiveScope = def.MediaScope
	}
	if !isEpisodeCatalogScope(effectiveScope) || episodeCatalogDeclinesTitleRoute(def) {
		return episodeCatalogQuery{}, false, nil
	}

	allowPersonalized := strings.TrimSpace(access.ProfileID) != ""
	if err := def.ValidateWithOptions(allowPersonalized, allowPersonalized); err != nil {
		return episodeCatalogQuery{}, true, err
	}

	libraryID, empty, ok := singleEpisodeCatalogLibraryID(def, access)
	if !ok {
		return episodeCatalogQuery{}, false, nil
	}
	if empty {
		return episodeCatalogQuery{empty: true}, true, nil
	}

	titleBearing, showTitle := episodeCatalogTitleRules(def)
	whereParts := []string{"ece.media_folder_id = $1"}
	args := []any{libraryID}
	argIdx := 2

	if access.AllowedContentIDs != nil {
		if len(access.AllowedContentIDs) == 0 {
			return episodeCatalogQuery{empty: true}, true, nil
		}
		whereParts = append(whereParts, fmt.Sprintf("ece.episode_id = ANY($%d)", argIdx))
		args = append(args, access.AllowedContentIDs)
		argIdx++
	}

	parentChecks := applyEpisodeCatalogAccessFilter(libraryID, access, &whereParts, &args, &argIdx)
	e.appendEpisodeCatalogViewerFilters(access, &whereParts, &args, &argIdx)

	queryWhere, queryArgs, _, ok, err := episodeCatalogRuleFilters(def, 1, argIdx, e.InlineRulePredicates)
	if err != nil || !ok {
		return episodeCatalogQuery{}, ok, err
	}
	ruleIndex := len(whereParts)
	if queryWhere.all != "" {
		whereParts = append(whereParts, queryWhere.all)
		args = append(args, queryArgs...)
	}

	orderBy, ok := episodeCatalogEntryOrderBy(def.Sort)
	if !ok {
		return episodeCatalogQuery{}, false, nil
	}
	from := "FROM episode_catalog_entries ece"
	if showTitle {
		from += episodeCatalogShowTitleJoin
	}
	checkSpanReconcile := def.Sort.Field == querySortResolution || def.Sort.Field == querySortBitrate
	return episodeCatalogQuery{
		from:               from,
		sortJoin:           episodeCatalogEntrySortJoin(def.Sort.Field),
		where:              queryWhere.render(whereParts, ruleIndex, parentChecks),
		orderBy:            orderBy,
		args:               args,
		titleBearing:       titleBearing,
		checkSpanReconcile: checkSpanReconcile,
		libraryID:          libraryID,
		libraryArgIdx:      1,
	}, true, nil
}

// appendEpisodeCatalogViewerFilters adds the executor's snapshot and the
// viewer's name prefix.
func (e *QueryExecutor) appendEpisodeCatalogViewerFilters(access AccessFilter, whereParts *[]string, args *[]any, argIdx *int) {
	if e.SnapshotAt != nil {
		*whereParts = append(*whereParts, fmt.Sprintf("ece.episode_created_at <= $%d", *argIdx))
		*args = append(*args, *e.SnapshotAt)
		*argIdx++
	}
	if prefix := strings.TrimSpace(access.NamePrefix); prefix != "" {
		// sort_key is the lowered episode sort title, else its title (or
		// "episode N"), the key the list sorts by, so it alone decides the
		// letter.
		condition, arg := namePrefixCondition("ece.sort_key", prefix, *argIdx)
		*whereParts = append(*whereParts, condition)
		*args = append(*args, arg)
		*argIdx++
	}
}

func (e *QueryExecutor) tryEpisodeCatalogUserStatePreviewPage(
	ctx context.Context,
	def QueryDefinition,
	access AccessFilter,
	limit int,
	offset int,
	includeTotal bool,
) ([]*models.MediaItem, int, bool, bool, error) {
	q, ok, err := e.episodeCatalogUserStateQuery(def, access, includeTotal)
	if err != nil || !ok {
		return nil, 0, false, ok, err
	}
	return e.episodeCatalogPreviewPage(ctx, q, def, limit, offset, includeTotal)
}

func (e *QueryExecutor) tryEpisodeCatalogEntriesPreviewPage(
	ctx context.Context,
	def QueryDefinition,
	access AccessFilter,
	limit int,
	offset int,
	includeTotal bool,
) ([]*models.MediaItem, int, bool, bool, error) {
	q, ok, err := e.episodeCatalogEntriesQuery(def, access)
	if err != nil || !ok {
		return nil, 0, false, ok, err
	}
	return e.episodeCatalogPreviewPage(ctx, q, def, limit, offset, includeTotal)
}

// episodeCatalogPreviewPage reads one page of q and, with includeTotal, its
// total. ok is false when the general query must answer instead.
func (e *QueryExecutor) episodeCatalogPreviewPage(
	ctx context.Context,
	q episodeCatalogQuery,
	def QueryDefinition,
	limit int,
	offset int,
	includeTotal bool,
) ([]*models.MediaItem, int, bool, bool, error) {
	if q.empty {
		return []*models.MediaItem{}, 0, false, true, nil
	}
	limit, offset, maxResults := normalizePreviewPageBounds(def.Normalize(), limit, offset)

	pageLimit := limit
	if maxResults <= 0 || offset+limit < maxResults {
		pageLimit++
	}
	pageArgs := append([]any{}, q.args...)
	limitArgIdx := len(pageArgs) + 1
	pageArgs = append(pageArgs, pageLimit)
	offsetClause := ""
	if offset > 0 {
		offsetClause = fmt.Sprintf(" OFFSET $%d", limitArgIdx+1)
		pageArgs = append(pageArgs, offset)
	}
	withClause := ""
	if q.withCTEs != "" {
		withClause = "WITH " + q.withCTEs + "\n"
	}

	if q.titleBearing {
		return e.episodeCatalogTitlePreviewPage(ctx, q, titlePreviewBounds{
			limit: limit, offset: offset, pageLimit: pageLimit, maxResults: maxResults,
			includeTotal: includeTotal, pageArgs: pageArgs, limitArgIdx: limitArgIdx, offsetClause: offsetClause,
		})
	}

	pageSQL := func(orderBy string) string {
		return fmt.Sprintf(`%sSELECT ece.episode_id, ece.added_at
		%s%s
		%s
		%s
		LIMIT $%d%s`, withClause, q.from, q.sortJoin, q.readWhere(offset+pageLimit), orderBy, limitArgIdx, offsetClause)
	}

	var (
		pageRows       []episodeCatalogEntryPageRow
		needsReconcile bool
		err            error
	)
	if q.checkSpanReconcile {
		probeSQL := fmt.Sprintf(
			`%sSELECT ece.episode_id, ece.added_at,
			EXISTS (
				SELECT 1
				FROM public.episode_catalog_span_reconcile r
				WHERE r.media_folder_id = $%d
			) AS needs_reconcile
			%s%s
			%s
			%s
			LIMIT $%d%s`,
			withClause,
			q.libraryArgIdx,
			q.from,
			q.sortJoin,
			q.readWhere(offset+pageLimit),
			q.orderBy,
			limitArgIdx,
			offsetClause,
		)
		pageRows, needsReconcile, err = e.queryEpisodeCatalogEntryPageWithReconcile(ctx, probeSQL, pageArgs...)
		if err == nil && needsReconcile {
			if recErr := e.reconcileEpisodeCatalogSpans(ctx, q.libraryID); recErr != nil {
				if ctx.Err() != nil {
					return nil, 0, false, true, ctx.Err()
				}
				if episodeCatalogEntriesUnavailable(recErr) {
					return nil, 0, false, false, nil
				}
				if !errors.Is(recErr, errSpanRepairPending) && !isLockNotAvailable(recErr) {
					return nil, 0, false, true, recErr
				}
			} else {
				// A writer can commit after cleanup. Trust the indexed page
				// only if its own snapshot has no pending markers.
				pageRows, needsReconcile, err = e.queryEpisodeCatalogEntryPageWithReconcile(ctx, probeSQL, pageArgs...)
			}
			if err == nil && needsReconcile {
				// Work remains or a writer raced the repair. Order pending
				// series by live files in the same statement that reads the
				// markers. Don't retry cleanup on a busy library.
				orderBy := episodeCatalogFileOrderBy(NormalizeQuerySort(def.Sort), q.libraryArgIdx)
				pageRows, err = e.queryEpisodeCatalogEntryPage(ctx, pageSQL(orderBy), pageArgs...)
			}
		}
	} else {
		pageRows, err = e.queryEpisodeCatalogEntryPage(ctx, pageSQL(q.orderBy), pageArgs...)
	}
	if err != nil {
		if episodeCatalogEntriesUnavailable(err) {
			return nil, 0, false, false, nil
		}
		return nil, 0, false, true, err
	}
	if q.requiresFullPageGate && len(pageRows) < pageLimit {
		return nil, 0, false, false, nil
	}

	hasMore := len(pageRows) > limit
	if hasMore {
		pageRows = pageRows[:limit]
	}

	items, err := e.hydrateEpisodeCatalogEntryPage(ctx, pageRows)
	if err != nil {
		if episodeCatalogEntriesUnavailable(err) {
			return nil, 0, false, false, nil
		}
		return nil, 0, false, true, err
	}

	total := 0
	if includeTotal {
		countSQL, countArgs := episodeCatalogCountSQL(q.withCTEs, q.from, q.where, q.args, maxResults)
		if err := e.queryRow(ctx, e.Pool, countSQL, countArgs).Scan(&total); err != nil {
			if episodeCatalogEntriesUnavailable(err) {
				return nil, 0, false, false, nil
			}
			return nil, 0, false, true, fmt.Errorf("counting episode catalog entries: %w", err)
		}
		hasMore = total > offset+len(items)
	}

	return items, total, hasMore, true, nil
}

// titlePreviewBounds is the page window episodeCatalogPreviewPage computed for
// episodeCatalogTitlePreviewPage.
type titlePreviewBounds struct {
	limit, offset, pageLimit, maxResults int
	includeTotal                         bool
	pageArgs                             []any
	limitArgIdx                          int
	offsetClause                         string
}

// episodeCatalogTitlePreviewPage answers a title-bearing preview the way the
// general path does: one statement selects the page's entries in order and
// hydrates them, so the page cannot lose a row between two statements and the
// item's added time is the episode's created time. A page that is short of its
// limit proves the total without a count.
func (e *QueryExecutor) episodeCatalogTitlePreviewPage(ctx context.Context, q episodeCatalogQuery, b titlePreviewBounds) ([]*models.MediaItem, int, bool, bool, error) {
	pageIDs := fmt.Sprintf("SELECT ece.episode_id %s%s %s %s LIMIT $%d%s",
		q.from, q.sortJoin, q.readWhere(b.offset+b.pageLimit), q.orderBy, b.limitArgIdx, b.offsetClause)
	items, err := e.hydrateEpisodeCatalogTitlePage(ctx, q.withCTEs, pageIDs, b.pageArgs)
	if err != nil {
		if episodeCatalogEntriesUnavailable(err) {
			return nil, 0, false, false, nil
		}
		return nil, 0, false, true, err
	}
	// Every selected entry hydrates within one statement: the parent guard on
	// the entry and the hydration's si.type = 'series' are one predicate.
	if q.requiresFullPageGate && len(items) < b.pageLimit {
		return nil, 0, false, false, nil
	}
	extraRow := len(items) > b.limit
	if extraRow {
		items = items[:b.limit]
	}
	if !b.includeTotal {
		return items, 0, extraRow, true, nil
	}
	total, ok, err := e.episodeCatalogTitlePageTotal(ctx, q, b, extraRow, len(items))
	if err != nil || !ok {
		return nil, 0, false, ok, err
	}
	return items, total, total > b.offset+len(items), true, nil
}

// episodeCatalogTitlePageTotal reports the total of a title preview whose page
// holds pageItems entries. No extra row means the page exhausted the matches
// (or reached the configured cap), which proves the total without a count. An
// empty offset page may have overshot the end, and a zero limit fetches
// nothing, so neither proves an exact total and the count runs. ok is false
// when the general query must answer.
func (e *QueryExecutor) episodeCatalogTitlePageTotal(ctx context.Context, q episodeCatalogQuery, b titlePreviewBounds, extraRow bool, pageItems int) (total int, ok bool, err error) {
	if !extraRow && b.limit > 0 && (pageItems > 0 || b.offset == 0) {
		return b.offset + pageItems, true, nil
	}
	countSQL, countArgs := episodeCatalogCountSQL(q.withCTEs, q.from, q.where, q.args, b.maxResults)
	if err := e.queryRow(ctx, e.Pool, countSQL, countArgs).Scan(&total); err != nil {
		if episodeCatalogEntriesUnavailable(err) {
			return 0, false, nil
		}
		return 0, true, fmt.Errorf("counting episode catalog entries: %w", err)
	}
	return total, true, nil
}

// hydrateEpisodeCatalogTitlePage reads the entry IDs pageIDs selects, numbered
// by position, and hydrates each from the episode relation in the same
// statement, in position order. The page CTE is MATERIALIZED so the page select
// runs once, ahead of the lateral hydration. AddedAt is the created time, as
// executePreviewPagePlan sets it.
func (e *QueryExecutor) hydrateEpisodeCatalogTitlePage(ctx context.Context, withCTEs, pageIDs string, args []any) ([]*models.MediaItem, error) {
	ctes := "page AS MATERIALIZED (SELECT ids.episode_id, ids.pos FROM unnest(ARRAY(" + pageIDs + ")) WITH ORDINALITY AS ids(episode_id, pos))"
	if strings.TrimSpace(withCTEs) != "" {
		ctes = withCTEs + ",\n" + ctes
	}
	relation := fmt.Sprintf(episodeCatalogSelectBody, "e.content_id = page.episode_id")
	sql := "WITH " + ctes + "\nSELECT hydrated.* FROM page" +
		" JOIN LATERAL (SELECT " + qualifiedListItemColumns("mi") + " FROM " + relation + " OFFSET 0) hydrated ON true" +
		" ORDER BY page.pos"
	rows, err := e.query(ctx, e.Pool, sql, args)
	if err != nil {
		return nil, fmt.Errorf("querying episode catalog title page: %w", err)
	}
	defer rows.Close()
	items, err := scanItems(rows)
	if err != nil {
		return nil, fmt.Errorf("scanning episode catalog title page: %w", err)
	}
	for _, item := range items {
		if item.AddedAt == nil && !item.CreatedAt.IsZero() {
			t := item.CreatedAt
			item.AddedAt = &t
		}
	}
	return items, nil
}

func episodeCatalogCountSQL(
	withCTEs string,
	fromClause string,
	where episodeCatalogWhere,
	args []any,
	maxResults int,
) (string, []any) {
	countArgs := append([]any{}, args...)
	withClause := ""
	if strings.TrimSpace(withCTEs) != "" {
		withClause = "WITH " + withCTEs + "\n"
	}
	if maxResults > 0 {
		limitArgIdx := len(countArgs) + 1
		countArgs = append(countArgs, maxResults)
		return fmt.Sprintf(
			`%sSELECT COUNT(*)
			FROM (SELECT 1 %s %s LIMIT $%d) sub`,
			withClause,
			fromClause,
			where.page,
			limitArgIdx,
		), countArgs
	}
	return fmt.Sprintf(
		`%sSELECT COUNT(*)
		%s
		%s`,
		withClause,
		fromClause,
		where.total,
	), countArgs
}

func extractEpisodeCatalogUserStatePlan(def QueryDefinition) (episodeCatalogUserStatePlan, bool, error) {
	plan := episodeCatalogUserStatePlan{
		entryDef:  def,
		sortField: NormalizeQuerySort(def.Sort).Field,
		sortOrder: NormalizeQuerySort(def.Sort).Order,
	}
	switch plan.sortField {
	case "date_viewed", "plays":
		plan.source = "viewed"
		plan.alias = "uv"
		plan.positiveSource = true
		plan.sortOnly = true
		plan.requiresFullPageGate = true
	case "progress":
		plan.source = "progress"
		plan.alias = "up"
		plan.positiveSource = true
		plan.sortOnly = true
		plan.requiresFullPageGate = true
	}

	if len(def.Groups) == 0 {
		if plan.source == "" {
			return episodeCatalogUserStatePlan{}, false, nil
		}
		plan.requireProgressRatio = plan.source == "progress" && plan.sortOnly
		return plan, true, nil
	}
	if def.Match != "all" {
		return episodeCatalogUserStatePlan{}, false, nil
	}

	filteredGroups := make([]QueryGroup, 0, len(def.Groups))
	for _, group := range def.Groups {
		if group.Match != "all" {
			for _, rule := range group.Rules {
				if episodeCatalogUserStateRule(rule) {
					return episodeCatalogUserStatePlan{}, false, nil
				}
			}
			filteredGroups = append(filteredGroups, group)
			continue
		}

		filteredRules := make([]QueryRule, 0, len(group.Rules))
		for _, rule := range group.Rules {
			source, alias, positive, clause, args, ok, err := buildEpisodeCatalogUserStateRule(rule)
			if err != nil {
				return episodeCatalogUserStatePlan{}, true, err
			}
			if !ok {
				filteredRules = append(filteredRules, rule)
				continue
			}
			if plan.source != "" && plan.source != source {
				return episodeCatalogUserStatePlan{}, false, nil
			}
			plan.source = source
			plan.alias = alias
			plan.positiveSource = positive
			plan.userClauses = append(plan.userClauses, clause)
			plan.userArgs = append(plan.userArgs, args...)
			plan.sortOnly = false
			plan.requiresFullPageGate = false
		}
		if len(filteredRules) > 0 {
			group.Rules = filteredRules
			filteredGroups = append(filteredGroups, group)
		}
	}
	if plan.source == "" {
		return episodeCatalogUserStatePlan{}, false, nil
	}
	plan.entryDef.Groups = filteredGroups
	plan.requireProgressRatio = plan.source == "progress" && plan.sortOnly
	return plan, true, nil
}

func episodeCatalogUserStateRule(rule QueryRule) bool {
	switch rule.Field {
	case "watched", "in_progress", "last_watched":
		return true
	default:
		return false
	}
}

func buildEpisodeCatalogUserStateRule(rule QueryRule) (string, string, bool, string, []any, bool, error) {
	switch rule.Field {
	case "watched":
		value, ok := rule.Value.(bool)
		if !ok {
			return "", "", false, "", nil, true, fmt.Errorf("watched requires a boolean value")
		}
		if value {
			return "viewed", "uv", true, "uv.episode_id IS NOT NULL", nil, true, nil
		}
		return "viewed", "uv", false, "uv.episode_id IS NULL", nil, true, nil
	case "in_progress":
		value, ok := rule.Value.(bool)
		if !ok {
			return "", "", false, "", nil, true, fmt.Errorf("in_progress requires a boolean value")
		}
		if value {
			return "progress", "up", true, "up.episode_id IS NOT NULL", nil, true, nil
		}
		return "progress", "up", false, "up.episode_id IS NULL", nil, true, nil
	case "last_watched":
		switch rule.Op {
		case "gt", "gte", "between", "in_last":
		default:
			return "", "", false, "", nil, false, nil
		}
		clause, args, err := buildEpisodeCatalogLastWatchedClause(rule)
		if err != nil {
			return "", "", false, "", nil, true, err
		}
		return "viewed", "uv", true, clause, args, true, nil
	default:
		return "", "", false, "", nil, false, nil
	}
}

func buildEpisodeCatalogLastWatchedClause(rule QueryRule) (string, []any, error) {
	switch rule.Op {
	case "gt", "gte":
		operator := map[string]string{"gt": ">", "gte": ">="}[rule.Op]
		return "uv.last_watched " + operator + " $%d::timestamptz", []any{rule.Value}, nil
	case "between":
		values, err := toBetweenValues(rule.Value)
		if err != nil {
			return "", nil, fmt.Errorf("between requires [min, max] array: %w", err)
		}
		return "uv.last_watched >= $%d::timestamptz AND uv.last_watched <= $%d::timestamptz", []any{values[0], values[1]}, nil
	case "in_last":
		duration, ok := rule.Value.(string)
		if !ok {
			return "", nil, fmt.Errorf("in_last requires a duration string like '30d'")
		}
		interval, err := parseDuration(duration)
		if err != nil {
			return "", nil, err
		}
		return "uv.last_watched >= NOW() - INTERVAL '" + interval + "'", nil, nil
	default:
		return "", nil, fmt.Errorf("unsupported last_watched operator %q", rule.Op)
	}
}

func rebindUserStateClauses(clauses []string, argIdx int) []string {
	if len(clauses) == 0 {
		return nil
	}
	out := make([]string, len(clauses))
	nextArg := argIdx
	for i, clause := range clauses {
		for strings.Contains(clause, "$%d") {
			clause = strings.Replace(clause, "$%d", "$"+strconv.Itoa(nextArg), 1)
			nextArg++
		}
		out[i] = clause
	}
	return out
}

func episodeCatalogUserStateCTE(plan episodeCatalogUserStatePlan) string {
	switch plan.source {
	case "progress":
		progressRatioGate := ""
		if plan.requireProgressRatio {
			progressRatioGate = `
				  AND COALESCE(uwp.duration_seconds, 0) > 0`
		}
		return fmt.Sprintf(`user_progress AS (
				SELECT uwp.media_item_id AS episode_id,
					uwp.position_seconds::double precision / NULLIF(uwp.duration_seconds, 0) AS progress_ratio
				FROM user_watch_progress uwp
			LEFT JOIN user_history_hidden_items hhi
				ON hhi.user_id = $1
			   AND hhi.profile_id = $2
			   AND hhi.media_item_id = uwp.media_item_id
			WHERE uwp.user_id = $1
				  AND uwp.profile_id = $2
				  AND uwp.position_seconds > 0%s
				  AND (hhi.media_item_id IS NULL OR uwp.updated_at > hhi.hidden_before)
			)`, progressRatioGate)
	default:
		return `user_viewed AS (
			SELECT src.episode_id,
				MAX(src.last_watched) AS last_watched,
				NULLIF(GREATEST(
					COALESCE(MAX(src.history_play_count), 0),
					COALESCE(MAX(src.progress_play_count), 0)
				), 0) AS play_count
			FROM (
				SELECT uwh.media_item_id AS episode_id,
					MAX(uwh.watched_at) AS last_watched,
					COUNT(*)::integer AS history_play_count,
					NULL::integer AS progress_play_count
				FROM user_watch_history uwh
				LEFT JOIN user_history_hidden_items hhi
					ON hhi.user_id = $1
				   AND hhi.profile_id = $2
				   AND hhi.media_item_id = uwh.media_item_id
				WHERE uwh.user_id = $1
				  AND uwh.profile_id = $2
				  AND uwh.completed = TRUE
				  AND (hhi.media_item_id IS NULL OR uwh.watched_at > hhi.hidden_before)
				GROUP BY uwh.media_item_id
				UNION ALL
				SELECT uwp.media_item_id AS episode_id,
					uwp.updated_at AS last_watched,
					NULL::integer AS history_play_count,
					1 AS progress_play_count
				FROM user_watch_progress uwp
				LEFT JOIN user_history_hidden_items hhi
					ON hhi.user_id = $1
				   AND hhi.profile_id = $2
				   AND hhi.media_item_id = uwp.media_item_id
				WHERE uwp.user_id = $1
				  AND uwp.profile_id = $2
				  AND uwp.completed = TRUE
				  AND (hhi.media_item_id IS NULL OR uwp.updated_at > hhi.hidden_before)
			) src
			GROUP BY src.episode_id
		)`
	}
}

func episodeCatalogUserStateFromClause(plan episodeCatalogUserStatePlan) string {
	tableName := "user_viewed"
	if plan.source == "progress" {
		tableName = "user_progress"
	}
	if plan.positiveSource {
		return fmt.Sprintf(
			"FROM %s %s JOIN episode_catalog_entries ece ON ece.episode_id = %s.episode_id",
			tableName,
			plan.alias,
			plan.alias,
		)
	}
	return fmt.Sprintf(
		"FROM episode_catalog_entries ece LEFT JOIN %s %s ON %s.episode_id = ece.episode_id",
		tableName,
		plan.alias,
		plan.alias,
	)
}

func episodeCatalogUserStateOrderBy(plan episodeCatalogUserStatePlan) (string, bool) {
	dir := "DESC"
	if plan.sortOrder == "asc" {
		dir = "ASC"
	}
	switch plan.sortField {
	case "date_viewed":
		return fmt.Sprintf("ORDER BY uv.last_watched %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "plays":
		return fmt.Sprintf("ORDER BY uv.play_count %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "progress":
		return fmt.Sprintf("ORDER BY up.progress_ratio %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	default:
		return episodeCatalogEntryOrderBy(QuerySort{Field: plan.sortField, Order: plan.sortOrder})
	}
}

func (e *QueryExecutor) queryEpisodeCatalogEntryPage(
	ctx context.Context,
	sql string,
	args ...any,
) ([]episodeCatalogEntryPageRow, error) {
	rows, err := e.query(ctx, e.Pool, sql, args)
	if err != nil {
		return nil, fmt.Errorf("querying episode catalog entry page: %w", err)
	}
	defer rows.Close()

	pageRows := make([]episodeCatalogEntryPageRow, 0)
	for rows.Next() {
		var row episodeCatalogEntryPageRow
		if err := rows.Scan(&row.episodeID, &row.addedAt); err != nil {
			return nil, fmt.Errorf("scanning episode catalog entry page: %w", err)
		}
		pageRows = append(pageRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating episode catalog entry page: %w", err)
	}
	return pageRows, nil
}

func (e *QueryExecutor) queryEpisodeCatalogEntryPageWithReconcile(
	ctx context.Context,
	sql string,
	args ...any,
) ([]episodeCatalogEntryPageRow, bool, error) {
	rows, err := e.query(ctx, e.Pool, sql, args)
	if err != nil {
		return nil, false, fmt.Errorf("querying episode catalog entry page: %w", err)
	}
	defer rows.Close()

	pageRows := make([]episodeCatalogEntryPageRow, 0)
	needsReconcile := false
	for rows.Next() {
		var row episodeCatalogEntryPageRow
		var dirty bool
		if err := rows.Scan(&row.episodeID, &row.addedAt, &dirty); err != nil {
			return nil, false, fmt.Errorf("scanning episode catalog entry page: %w", err)
		}
		needsReconcile = needsReconcile || dirty
		pageRows = append(pageRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterating episode catalog entry page: %w", err)
	}
	return pageRows, needsReconcile, nil
}

const episodeCatalogSpanReconcileBatch = 100

var errSpanRepairPending = errors.New("episode catalog span repair pending")

// A preview can repair cached keys opportunistically, but a metadata edit
// must not hold up the page. Keep the timeout local to this transaction. Each
// statement after a lock needs its own snapshot, whatever the database default.
func (e *QueryExecutor) withSpanLockTimeout(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, e.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '50ms'`); err != nil {
			return err
		}
		return fn(tx)
	})
}

// episodeCatalogSpanTargetsSQL selects target_id, the episodes in library $1
// at a position recorded by the markers in the bigint[] expression markerIDs.
// Materialize it before a stale check, or the planner can check every episode.
func episodeCatalogSpanTargetsSQL(markerIDs string) string {
	return `SELECT DISTINCT covered.content_id AS target_id
		FROM public.episode_catalog_span_reconcile m
		JOIN public.episodes covered ON covered.series_id = m.series_id
		     AND ` + EpisodeFileSeasonSQL("covered") + ` = m.file_season
		     AND ` + EpisodeFileEpisodeSQL("covered") + ` BETWEEN m.span_start AND m.span_end
		JOIN public.episode_libraries el ON el.episode_id = covered.content_id
		     AND el.media_folder_id = m.media_folder_id
		WHERE m.media_folder_id = $1 AND m.id = ANY(` + markerIDs + `)`
}

// clearEpisodeCatalogSpans deletes markers once no episode at their positions
// is stale. An open writer can have checked a key before this preview fixed
// it, or be about to store a key it read earlier. The series locks wait for
// the first to commit and the entry locks for the second. The recheck then
// runs in a later statement, so it reads what they committed.
func clearEpisodeCatalogSpans(ctx context.Context, tx pgx.Tx, libraryID int, markerIDs []int64) error {
	if _, err := tx.Exec(ctx, `
		SELECT pg_advisory_xact_lock(key)
		FROM (
			SELECT DISTINCT public.episode_catalog_marker_lock_key(series_id) AS key
			FROM public.episode_catalog_span_reconcile
			WHERE media_folder_id = $1 AND id = ANY($2::bigint[])
			ORDER BY key
		) locks`, libraryID, markerIDs); err != nil {
		return err
	}
	targets := episodeCatalogSpanTargetsSQL("$2::bigint[]")
	var lockedIDs []string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(array_agg(episode_id), ARRAY[]::text[])
		FROM (
			SELECT ece.episode_id
			FROM public.episode_catalog_entries ece
			WHERE ece.media_folder_id = $1 AND ece.episode_id IN (`+targets+`)
			ORDER BY ece.episode_id
			FOR SHARE OF ece
		) locked`, libraryID, markerIDs).Scan(&lockedIDs); err != nil {
		return err
	}
	var stale bool
	if err := tx.QueryRow(ctx, `
		WITH targets AS MATERIALIZED (`+targets+`)
		SELECT EXISTS (
			SELECT 1 FROM targets
			WHERE target_id <> ALL($3::text[])
			   OR public.episode_catalog_entry_stale(target_id, $1)
		)`, libraryID, markerIDs, lockedIDs).Scan(&stale); err != nil {
		return err
	}
	if stale {
		return errors.New("entries changed during the repair")
	}
	_, err := tx.Exec(ctx, `
		DELETE FROM public.episode_catalog_span_reconcile
		WHERE id IN (
			SELECT id
			FROM public.episode_catalog_span_reconcile
			WHERE media_folder_id = $1
			  AND id = ANY($2::bigint[])
			ORDER BY id
			FOR UPDATE
		)`, libraryID, markerIDs)
	return err
}

// Spend at most half the remaining request time on one batch, leaving the
// caller's context available for a live page even if a refresh times out.
func (e *QueryExecutor) reconcileEpisodeCatalogSpans(ctx context.Context, libraryID int) error {
	budget := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	repairCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	err := e.repairEpisodeCatalogSpanBatch(repairCtx, libraryID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if repairCtx.Err() != nil {
		return errSpanRepairPending
	}
	return err
}

// A single marker can cover many stale entries. Limit both markers and
// refreshes. Each refresh commits independently so the next preview can
// continue and a renumber locking entries in display order cannot deadlock
// with us. Cleanup rechecks every covered entry before deleting markers.
func (e *QueryExecutor) repairEpisodeCatalogSpanBatch(ctx context.Context, libraryID int) error {
	var (
		markerIDs      []int64
		staleTargetIDs []string
	)
	if err := e.Pool.QueryRow(ctx, `
		WITH markers AS MATERIALIZED (
			SELECT id
			FROM public.episode_catalog_span_reconcile
			WHERE media_folder_id = $1
			ORDER BY id
			LIMIT $2
		),
		marker_ids AS MATERIALIZED (
			SELECT COALESCE(array_agg(id ORDER BY id), ARRAY[]::bigint[]) AS ids FROM markers
		),
		targets AS MATERIALIZED (`+episodeCatalogSpanTargetsSQL("(SELECT ids FROM marker_ids)::bigint[]")+`)
		SELECT ids, ARRAY(
			SELECT target_id
			FROM targets
			WHERE public.episode_catalog_entry_stale(target_id, $1)
			ORDER BY target_id
			LIMIT $2
		)
		FROM marker_ids`,
		libraryID, episodeCatalogSpanReconcileBatch,
	).Scan(&markerIDs, &staleTargetIDs); err != nil {
		return fmt.Errorf("reading episode catalog span markers for library %d: %w", libraryID, err)
	}
	if len(markerIDs) == 0 {
		return nil
	}
	for _, epID := range staleTargetIDs {
		if err := e.withSpanLockTimeout(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT public.refresh_episode_catalog_entry($1, $2)`, epID, libraryID)
			return err
		}); err != nil {
			return fmt.Errorf("refreshing episode catalog entry %s for library %d: %w", epID, libraryID, err)
		}
	}
	if err := e.withSpanLockTimeout(ctx, func(tx pgx.Tx) error {
		return clearEpisodeCatalogSpans(ctx, tx, libraryID, markerIDs)
	}); err != nil {
		return fmt.Errorf("%w for library %d: %w", errSpanRepairPending, libraryID, err)
	}
	return nil
}

func (e *QueryExecutor) hydrateEpisodeCatalogEntryPage(
	ctx context.Context,
	pageRows []episodeCatalogEntryPageRow,
) ([]*models.MediaItem, error) {
	if len(pageRows) == 0 {
		return []*models.MediaItem{}, nil
	}

	ids := make([]string, 0, len(pageRows))
	addedAtByID := make(map[string]time.Time, len(pageRows))
	for _, row := range pageRows {
		ids = append(ids, row.episodeID)
		addedAtByID[row.episodeID] = row.addedAt
	}

	relation := fmt.Sprintf(episodeCatalogSelectBody, "e.content_id = ANY($1)")
	sql := "SELECT " + qualifiedListItemColumns("mi") + " FROM " + relation
	rows, err := e.Pool.Query(ctx, sql, ids)
	if err != nil {
		return nil, fmt.Errorf("hydrating episode catalog entry page: %w", err)
	}
	defer rows.Close()

	hydrated, err := scanItems(rows)
	if err != nil {
		return nil, err
	}

	itemsByID := make(map[string]*models.MediaItem, len(hydrated))
	for _, item := range hydrated {
		if item == nil {
			continue
		}
		if addedAt, ok := addedAtByID[item.ContentID]; ok {
			t := addedAt
			item.AddedAt = &t
		} else if item.AddedAt == nil && !item.CreatedAt.IsZero() {
			t := item.CreatedAt
			item.AddedAt = &t
		}
		itemsByID[item.ContentID] = item
	}

	ordered := make([]*models.MediaItem, 0, len(pageRows))
	for _, row := range pageRows {
		if item := itemsByID[row.episodeID]; item != nil {
			ordered = append(ordered, item)
		}
	}
	return ordered, nil
}

func singleEpisodeCatalogLibraryID(def QueryDefinition, access AccessFilter) (int, bool, bool) {
	libraryIDs, empty := access.LibraryScope(def.LibraryIDs)
	if empty {
		return 0, true, true
	}
	if len(libraryIDs) != 1 {
		return 0, false, false
	}
	libraryID := libraryIDs[0]
	if libraryID <= 0 {
		return 0, true, true
	}
	return libraryID, false, true
}

type episodeRuleOptions struct {
	inline, probeFiles bool
}

type episodeRuleFilters struct {
	all, page string
}

// An uncapped total visits every matching row and can use a bulk anti-join.
// A page or capped count can stop early and needs to avoid rescanning matches.
// Both forms bind exactly the same arguments in the same order.
func episodeCatalogRuleFilters(def QueryDefinition, libraryArgIdx, argIdx int, inline bool) (episodeRuleFilters, []any, int, bool, error) {
	opts := episodeRuleOptions{inline: inline}
	all, args, next, ok, err := buildEpisodeCatalogEntryQueryWhereWithOptions(def, libraryArgIdx, argIdx, opts)
	if err != nil || !ok {
		return episodeRuleFilters{}, nil, argIdx, ok, err
	}
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			if rule.Op == "is_not" && (rule.Field == "resolution" || rule.Field == "audio_language" || rule.Field == "subtitle_language") {
				opts.probeFiles = true
				page, _, _, ok, err := buildEpisodeCatalogEntryQueryWhereWithOptions(def, libraryArgIdx, argIdx, opts)
				return episodeRuleFilters{all: all, page: page}, args, next, ok, err
			}
		}
	}
	return episodeRuleFilters{all: all}, args, next, true, nil
}

func (r episodeRuleFilters) render(parts []string, ruleIndex int, parentChecks []int) episodeCatalogWhere {
	total := "WHERE " + strings.Join(parts, " AND ")
	page := total
	if r.page != "" {
		parts = slices.Clone(parts)
		parts[ruleIndex] = r.page
		page = "WHERE " + strings.Join(parts, " AND ")
	}
	return episodeCatalogWhere{total: total, page: page, shortPage: episodeCatalogFencedWhere(parts, parentChecks)}
}

func buildEpisodeCatalogEntryQueryWhere(def QueryDefinition, argIdx int) (string, []any, int, bool, error) {
	return buildEpisodeCatalogEntryQueryWhereWithOptions(def, 1, argIdx, episodeRuleOptions{})
}

func buildEpisodeCatalogEntryQueryWhereWithOptions(
	def QueryDefinition,
	libraryArgIdx int,
	argIdx int,
	opts episodeRuleOptions,
) (string, []any, int, bool, error) {
	if len(def.Groups) == 0 {
		return "", nil, argIdx, true, nil
	}

	topJoiner := " AND "
	if def.Match == "any" {
		topJoiner = " OR "
	}
	nonEmptyGroups := 0
	for _, group := range def.Groups {
		if len(group.Rules) > 0 {
			nonEmptyGroups++
		}
	}
	anyGroup := def.Match == "any" && nonEmptyGroups > 1

	var args []any
	var groupClauses []string
	for _, group := range def.Groups {
		inDisjunction := anyGroup || (group.Match == "any" && len(group.Rules) > 1)
		clause, groupArgs, nextArgIdx, ok, err := buildEpisodeCatalogEntryGroupWhere(group, libraryArgIdx, argIdx, inDisjunction, opts)
		if err != nil || !ok {
			return "", nil, argIdx, ok, err
		}
		argIdx = nextArgIdx
		args = append(args, groupArgs...)
		if clause != "" {
			groupClauses = append(groupClauses, clause)
		}
	}

	switch len(groupClauses) {
	case 0:
		return "", args, argIdx, true, nil
	// The returned expression is always parenthesized, mirroring
	// QueryBuilder.Build: a match-any group emits a top-level OR, and the
	// callers AND library, rating, snapshot, and other access constraints
	// onto the result. Without the parentheses, SQL precedence lets an OR
	// arm bypass every one of them.
	case 1:
		return "(" + groupClauses[0] + ")", args, argIdx, true, nil
	default:
		wrapped := make([]string, len(groupClauses))
		for i, clause := range groupClauses {
			wrapped[i] = "(" + clause + ")"
		}
		return "(" + strings.Join(wrapped, topJoiner) + ")", args, argIdx, true, nil
	}
}

func buildEpisodeCatalogEntryGroupWhere(
	group QueryGroup,
	libraryArgIdx int,
	argIdx int,
	inDisjunction bool,
	opts episodeRuleOptions,
) (string, []any, int, bool, error) {
	if len(group.Rules) == 0 {
		return "", nil, argIdx, true, nil
	}
	if group.Match == "all" && countSameFileTechnicalRules(group.Rules) > 1 {
		return "", nil, argIdx, false, nil
	}

	joiner := " AND "
	if group.Match == "any" {
		joiner = " OR "
	}

	var args []any
	var clauses []string
	for _, rule := range group.Rules {
		clause, ruleArgs, nextArgIdx, ok, err := buildEpisodeCatalogEntryRuleWhere(rule, libraryArgIdx, argIdx, inDisjunction, opts)
		if err != nil || !ok {
			return "", nil, argIdx, ok, err
		}
		argIdx = nextArgIdx
		args = append(args, ruleArgs...)
		if clause != "" {
			clauses = append(clauses, clause)
		}
	}
	if len(clauses) == 0 {
		return "", args, argIdx, true, nil
	}
	return strings.Join(clauses, joiner), args, argIdx, true, nil
}

func buildEpisodeCatalogEntryRuleWhere(
	rule QueryRule,
	libraryArgIdx int,
	argIdx int,
	inDisjunction bool,
	opts episodeRuleOptions,
) (string, []any, int, bool, error) {
	switch rule.Field {
	case "type":
		return buildEpisodeCatalogTypeClause(rule, argIdx)
	case querySortTitle:
		return buildEpisodeCatalogTextClause("ece.title", rule, argIdx)
	case ruleFieldShowTitle:
		return buildEpisodeCatalogTextClause("ece_show.title", rule, argIdx)
	case "genre":
		return buildEpisodeCatalogArrayClause("ece.genres", rule, argIdx)
	case "studio":
		return buildEpisodeCatalogArrayClause("ece.studios", rule, argIdx)
	case "network":
		return buildEpisodeCatalogArrayClause("ece.networks", rule, argIdx)
	case "country":
		return buildEpisodeCatalogArrayClause("ece.countries", rule, argIdx)
	case "year":
		return buildEpisodeCatalogComparisonClause("ece.year", rule, argIdx, "")
	case "rating_imdb":
		return buildEpisodeCatalogComparisonClause("ece.rating_imdb", rule, argIdx, "")
	case "original_language":
		return buildEpisodeCatalogEqualityClause("ece.original_language", rule, argIdx)
	case "content_rating":
		return buildEpisodeCatalogEqualityClause("ece.content_rating", rule, argIdx)
	case "added_at":
		return buildEpisodeCatalogComparisonClause("ece.episode_created_at", rule, argIdx, "timestamptz")
	case "release_date":
		return buildEpisodeCatalogComparisonClause("ece.episode_air_date", rule, argIdx, "date")
	case "status":
		return buildEpisodeCatalogEqualityClause("ece.status", rule, argIdx)
	case "resolution", "hdr", "dolby_vision", "bitrate", "audio_language", "subtitle_language":
		return buildEpisodeCatalogLiveFileRuleClause(rule, libraryArgIdx, argIdx, inDisjunction, opts)
	case "actor", "director", "writer", "producer", "watched", "favorited", "in_watchlist", "in_progress", "last_watched":
		return "", nil, argIdx, false, nil
	default:
		return "", nil, argIdx, false, nil
	}
}

// buildEpisodeCatalogLiveFileRuleClause evaluates episode file rules against
// live committed media_files and episodes using the same episodeFileRuleSQL
// predicates that QueryBuilder uses. Reading live served
// files keeps single-library counts, offset pages, cursor pages, and seeks
// strictly consistent across concurrent shared-file updates, episode
// renumbers, and anchor deletions without needing series-wide write locks or
// deferred triggers.
func buildEpisodeCatalogLiveFileRuleClause(
	rule QueryRule,
	libraryArgIdx int,
	argIdx int,
	inDisjunction bool,
	opts episodeRuleOptions,
) (string, []any, int, bool, error) {
	var (
		predicate string
		args      []any
		negate    bool
	)
	switch rule.Field {
	case "resolution":
		if rule.Op != "is" && rule.Op != "is_not" && rule.Op != "contains" {
			return "", nil, argIdx, true, fmt.Errorf("unsupported array operator %q", rule.Op)
		}
		value, ok := rule.Value.(string)
		if !ok {
			return "", nil, argIdx, true, fmt.Errorf("resolution requires a string value")
		}
		predicate = fmt.Sprintf("%s = $%d", normalizedResolutionExpr("mf.resolution"), argIdx)
		args = []any{normalizeResolutionValue(value)}
		argIdx++
		negate = rule.Op == "is_not"
	case "hdr":
		if rule.Op != "is" {
			return "", nil, argIdx, true, fmt.Errorf("unsupported boolean operator %q", rule.Op)
		}
		value, ok := rule.Value.(bool)
		if !ok {
			return "", nil, argIdx, true, fmt.Errorf("hdr requires a boolean value")
		}
		predicate = fmt.Sprintf("mf.hdr = $%d", argIdx)
		args = []any{value}
		argIdx++
	case "dolby_vision":
		if rule.Op != "is" {
			return "", nil, argIdx, true, fmt.Errorf("unsupported boolean operator %q", rule.Op)
		}
		value, ok := rule.Value.(bool)
		if !ok {
			return "", nil, argIdx, true, fmt.Errorf("dolby_vision requires a boolean value")
		}
		predicate = dolbyVisionPredicate("mf", value, opts.inline)
	case "bitrate":
		switch rule.Op {
		case "gt", "gte", "lt", "lte":
			operator := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[rule.Op]
			predicate = fmt.Sprintf("mf.bitrate %s $%d", operator, argIdx)
			args = []any{rule.Value}
			argIdx++
		case "between":
			return "", nil, argIdx, false, nil
		default:
			return "", nil, argIdx, true, fmt.Errorf("unsupported bitrate operator %q", rule.Op)
		}
	case "audio_language":
		if rule.Op != "is" && rule.Op != "is_not" && rule.Op != "contains" {
			return "", nil, argIdx, true, fmt.Errorf("unsupported array operator %q", rule.Op)
		}
		value, ok := rule.Value.(string)
		if !ok {
			return "", nil, argIdx, true, fmt.Errorf("audio_language requires a string value")
		}
		predicate = fmt.Sprintf("mf.audio_language_codes @> ARRAY[$%d]::text[]", argIdx)
		args = []any{strings.ToLower(value)}
		argIdx++
		negate = rule.Op == "is_not"
	case "subtitle_language":
		if rule.Op != "is" && rule.Op != "is_not" && rule.Op != "contains" {
			return "", nil, argIdx, true, fmt.Errorf("unsupported array operator %q", rule.Op)
		}
		value, ok := rule.Value.(string)
		if !ok {
			return "", nil, argIdx, true, fmt.Errorf("subtitle_language requires a string value")
		}
		qb := &QueryBuilder{argIdx: argIdx, inlineRulePredicates: opts.inline}
		predicate = qb.subtitleLanguagePredicate("mf", value)
		args = qb.args
		argIdx = qb.argIdx
		negate = rule.Op == "is_not"
	default:
		return "", nil, argIdx, false, nil
	}

	condition := fmt.Sprintf("mf.media_folder_id = $%d\n\t\t  AND %s", libraryArgIdx, predicate)
	clause := episodeFileRuleSQL("ece.episode_id", condition, negate, inDisjunction, opts.probeFiles)
	return clause, args, argIdx, true, nil
}

func buildEpisodeCatalogTypeClause(rule QueryRule, argIdx int) (string, []any, int, bool, error) {
	value, ok := rule.Value.(string)
	if !ok {
		return "", nil, argIdx, true, fmt.Errorf("type requires a string value")
	}
	// The general episode relation compares its type exactly.
	isEpisode := value == browseTypeEpisode
	switch rule.Op {
	case "is":
		if isEpisode {
			return "1 = 1", nil, argIdx, true, nil
		}
		return "1 = 0", nil, argIdx, true, nil
	case "is_not":
		if isEpisode {
			return "1 = 0", nil, argIdx, true, nil
		}
		return "1 = 1", nil, argIdx, true, nil
	default:
		return "", nil, argIdx, true, fmt.Errorf("unsupported type operator %q", rule.Op)
	}
}

// buildEpisodeCatalogTextClause renders a text rule through the renderer the
// general path uses, so both read the same trimming, case and escaping.
func buildEpisodeCatalogTextClause(column string, rule QueryRule, argIdx int) (string, []any, int, bool, error) {
	clause, arg, err := textRuleClause(column, rule, argIdx)
	if err != nil {
		return "", nil, argIdx, true, err
	}
	return clause, []any{arg}, argIdx + 1, true, nil
}

func buildEpisodeCatalogArrayClause(column string, rule QueryRule, argIdx int) (string, []any, int, bool, error) {
	if rule.Op != "is" && rule.Op != "is_not" && rule.Op != "contains" {
		return "", nil, argIdx, true, fmt.Errorf("unsupported array operator %q", rule.Op)
	}
	clause := fmt.Sprintf("%s @> ARRAY[$%d]::text[]", column, argIdx)
	if rule.Op == "is_not" {
		clause = "NOT (" + clause + ")"
	}
	return clause, []any{rule.Value}, argIdx + 1, true, nil
}

func buildEpisodeCatalogEqualityClause(column string, rule QueryRule, argIdx int) (string, []any, int, bool, error) {
	if rule.Op != "is" && rule.Op != "is_not" {
		return "", nil, argIdx, true, fmt.Errorf("unsupported equality operator %q", rule.Op)
	}
	clause := fmt.Sprintf("%s = $%d", column, argIdx)
	if rule.Op == "is_not" {
		clause = "NOT (" + clause + ")"
	}
	return clause, []any{rule.Value}, argIdx + 1, true, nil
}

func buildEpisodeCatalogComparisonClause(column string, rule QueryRule, argIdx int, cast string) (string, []any, int, bool, error) {
	placeholder := func(idx int) string {
		if cast == "" {
			return "$" + strconv.Itoa(idx)
		}
		return "$" + strconv.Itoa(idx) + "::" + cast
	}

	switch rule.Op {
	case "gt", "gte", "lt", "lte":
		operator := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[rule.Op]
		return fmt.Sprintf("%s %s %s", column, operator, placeholder(argIdx)), []any{rule.Value}, argIdx + 1, true, nil
	case "between":
		values, err := toBetweenValues(rule.Value)
		if err != nil {
			return "", nil, argIdx, true, fmt.Errorf("between requires [min, max] array: %w", err)
		}
		return fmt.Sprintf("%s >= %s AND %s <= %s", column, placeholder(argIdx), column, placeholder(argIdx+1)),
			[]any{values[0], values[1]}, argIdx + 2, true, nil
	case "is":
		return fmt.Sprintf("%s = %s", column, placeholder(argIdx)), []any{rule.Value}, argIdx + 1, true, nil
	case "is_not":
		return fmt.Sprintf("NOT (%s = %s)", column, placeholder(argIdx)), []any{rule.Value}, argIdx + 1, true, nil
	case ruleOpInLast, ruleOpNotInLast:
		interval, err := ruleInterval(rule)
		if err != nil {
			return "", nil, argIdx, true, err
		}
		cutoff := fmt.Sprintf("NOW() - INTERVAL '%s'", interval)
		if cast == "date" {
			cutoff = fmt.Sprintf("(CURRENT_DATE - INTERVAL '%s')::date", interval)
		}
		return relativeDateClause(column, rule.Op, cutoff), nil, argIdx, true, nil
	default:
		return "", nil, argIdx, true, fmt.Errorf("unsupported comparison operator %q", rule.Op)
	}
}

// episodeCatalogEntrySortJoin adds the joins needed to sort episode catalog
// entries accurately: series title and episode numbers break air-date ties.
func episodeCatalogEntrySortJoin(field string) string {
	switch field {
	case querySortReleaseDate, querySortLastAirDate:
		return " JOIN episodes sort_episode ON sort_episode.content_id = ece.episode_id" +
			" JOIN media_items sort_series ON sort_series.content_id = ece.series_id"
	default:
		return ""
	}
}

func episodeCatalogEntryOrderBy(sortConfig QuerySort) (string, bool) {
	sortConfig = NormalizeQuerySort(sortConfig)
	dir := "DESC"
	if sortConfig.Order == "asc" {
		dir = "ASC"
	}

	switch sortConfig.Field {
	case "title":
		return fmt.Sprintf("ORDER BY ece.sort_key %s, ece.episode_id ASC", dir), true
	case "added_at":
		return fmt.Sprintf("ORDER BY ece.added_at %s, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "release_date", "last_air_date":
		return fmt.Sprintf(
			"ORDER BY ece.episode_air_date %[1]s NULLS LAST, %[2]s ASC, ece.series_id ASC, sort_episode.season_number %[1]s, sort_episode.episode_number %[1]s, ece.episode_id ASC",
			dir,
			queryColumnSQL("sort_series", querySortDefs["title"].columnSQL),
		), true
	case "year":
		return fmt.Sprintf("ORDER BY ece.year %s, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "content_rating":
		// The stored age, with SQL's default NULL ordering: last ascending,
		// first descending — the same order the dropped content_rating_rank
		// column produced with 2147483647 for an unknown rating, and the order
		// idx_episode_catalog_entries_content_rating is built for.
		return fmt.Sprintf("ORDER BY ece.content_rating_age %s, ece.content_rating_label %s, ece.sort_key ASC, ece.episode_id ASC", dir, dir), true
	case "runtime":
		return fmt.Sprintf("ORDER BY ece.runtime %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "rating_imdb":
		return fmt.Sprintf("ORDER BY ece.rating_imdb %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "rating_tmdb":
		return fmt.Sprintf("ORDER BY ece.rating_tmdb %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", dir), true
	case "rating_rt_critic", "rating_rt_audience":
		return "ORDER BY ece.sort_key ASC, ece.episode_id ASC", true
	case querySortResolution, querySortBitrate:
		return episodeCatalogFileOrderBy(sortConfig, 0), true
	default:
		return "", false
	}
}

// A zero library argument selects the ordinary, index-backed ordering.
func episodeCatalogFileOrderBy(sortConfig QuerySort, libraryArg int) string {
	key, aggregate := "ece.max_bitrate", "MAX(mf.bitrate) FILTER (WHERE mf.bitrate > 0)"
	if sortConfig.Field == querySortResolution {
		key, aggregate = "ece.max_resolution_rank", "MAX(public.episode_catalog_resolution_rank(mf.resolution))"
	}
	if libraryArg != 0 {
		key = fmt.Sprintf(`CASE WHEN ece.series_id IN (
			SELECT series_id FROM public.episode_catalog_span_reconcile WHERE media_folder_id = $%d
		) THEN (SELECT %s FROM public.episode_serving_files(ece.episode_id, ece.media_folder_id) mf)
		ELSE %s END`, libraryArg, aggregate, key)
	}
	dir := "DESC"
	if sortConfig.Order == querySortAsc {
		dir = "ASC"
	}
	return fmt.Sprintf("ORDER BY %s %s NULLS LAST, ece.sort_key ASC, ece.episode_id ASC", key, dir)
}

func countSameFileTechnicalRules(rules []QueryRule) int {
	count := 0
	for _, rule := range rules {
		if isSameFileTechnicalRule(rule) {
			count++
		}
	}
	return count
}

func episodeCatalogEntriesUnavailable(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "42P01" || pgErr.Code == "42883"
}

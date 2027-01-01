package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	querySortYear               = "year"
	querySortRuntime            = "runtime"
	querySortRatingIMDb         = "rating_imdb"
	querySortRatingTMDb         = "rating_tmdb"
	querySortRatingRTCritic     = "rating_rt_critic"
	querySortRatingRTAudience   = "rating_rt_audience"
	querySortResolution         = "resolution"
	querySortProgress           = "progress"
	querySortLatestEpisodeAdded = "latest_episode_added"
	querySortPlays              = "plays"
	querySortTitle              = "title"
	querySortDateViewed         = "date_viewed"
	querySortContentRating      = "content_rating"
	cursorContentIDColumn       = "content_id"
	cursorKindText              = "text"
	cursorKindNumber            = "number"
	cursorKindTimestamp         = "timestamp"
	cursorKindDate              = "date"
	cursorContentIDExpression   = "mi.content_id"
	cursorTruePredicate         = "TRUE"
	querySortAsc                = "asc"
	querySortReleaseDate        = "release_date"
	querySortLastAirDate        = "last_air_date"
	querySortBitrate            = "bitrate"
	querySortRandom             = "random"
)

// QueryCursor carries the complete SQL ordering tuple. The API must bind it to
// the normalized query and viewer scope in its signed cursor envelope.
// Values retain PostgreSQL's text precision rather than passing through float64.
type QueryCursor struct {
	Search     *CatalogSearchCursor `json:"search,omitempty"`
	Collection *CollectionCursor    `json:"collection,omitempty"`
	Keys       []QueryCursorValue   `json:"keys"`
	Consumed   int                  `json:"consumed"`
}
type QueryCursorValue struct {
	Kind  string  `json:"kind"`
	Value *string `json:"value"`
}
type QueryCursorPage struct {
	Items      []*models.MediaItem
	Total      int
	TotalExact bool
	HasMore    bool
	Next       *QueryCursor
}
type QueryCursorIDPage struct {
	IDs     []string
	HasMore bool
	Next    *QueryCursor
}
type queryCursorTerm struct {
	expression string
	kind       string
	descending bool
	nullsLast  bool
	// notNull marks an expression that is never NULL. Its seek needs no NULL
	// arms, and a leading notNull term also bounds the seek so PostgreSQL can
	// start an index range scan at the cursor instead of the first row.
	notNull bool
	// sqlType, when set, is the SQL type a cursor value binds as instead of
	// the kind's default. An integer expression compared with a numeric value
	// is cast to numeric, which keeps an index on it from bounding the seek.
	sqlType string
}

func setCursorTermKinds(terms []queryCursorTerm, field string) {
	for i := range terms {
		if terms[i].kind == "" {
			terms[i].kind = cursorKindText
		}
		if !terms[i].descending {
			terms[i].nullsLast = true
		}
	}
	if len(terms) == 0 {
		return
	}
	switch field {
	case querySortLastAirDate:
		terms[0].kind = cursorKindDate
	case querySortReleaseDate:
		if strings.HasSuffix(terms[0].expression, ".episode_air_date") {
			terms[0].kind = cursorKindDate
		}
	case defaultSortField, querySortDateViewed, querySortLatestEpisodeAdded:
		terms[0].kind = cursorKindTimestamp
	case querySortYear, querySortRuntime, querySortRatingIMDb, querySortRatingTMDb, querySortRatingRTCritic, querySortRatingRTAudience, querySortResolution, querySortBitrate, querySortProgress, querySortPlays, querySortContentRating:
		terms[0].kind = cursorKindNumber
	case playableTypeSeries:
		terms[1].kind = cursorKindNumber
	}
}

func (t queryCursorTerm) cast() string {
	if t.sqlType != "" {
		return t.sqlType
	}
	switch t.kind {
	case cursorKindDate:
		return cursorKindDate
	case cursorKindNumber:
		return "numeric"
	case cursorKindTimestamp:
		return "timestamptz"
	default:
		return cursorKindText
	}
}

func validateCursorKeys(terms []queryCursorTerm, after *QueryCursor) error {
	if len(after.Keys) != len(terms) {
		return fmt.Errorf("%w: cursor key count does not match sort", ErrCatalogCursorChanged)
	}
	for i, term := range terms {
		if after.Keys[i].Kind != term.kind {
			return fmt.Errorf("%w: cursor key %d has invalid kind", ErrCatalogCursorChanged, i)
		}
	}
	return nil
}

// cursorSeekSQL expands a mixed-direction, nullable tuple comparison. SQL row
// comparisons alone cannot express NULLS LAST or a descending primary key with
// ascending title and identity tie breakers.
//
// PostgreSQL cannot derive an index range from the OR of those arms, so a
// leading notNull term is also bounded on its own (expr >= value, or <= when
// descending); without it every continuation scans from the first sorted row.
func cursorSeekSQL(terms []queryCursorTerm, after *QueryCursor, start int) (string, []any, error) {
	if after == nil {
		return "", nil, nil
	}
	if err := validateCursorKeys(terms, after); err != nil {
		return "", nil, err
	}
	var arms, equal []string
	var args []any
	bound := ""
	for i, term := range terms {
		key := after.Keys[i]
		expr := term.expression
		comparison := "FALSE"
		equality := expr + " IS NULL"
		if key.Value == nil {
			if !term.nullsLast {
				comparison = expr + " IS NOT NULL"
			}
		} else {
			param := fmt.Sprintf("$%d::%s", start+len(args), term.cast())
			args = append(args, *key.Value)
			operator := ">"
			if term.descending {
				operator = "<"
			}
			comparison = fmt.Sprintf("%s %s %s", expr, operator, param)
			if term.nullsLast && !term.notNull {
				comparison = "(" + comparison + " OR " + expr + " IS NULL)"
			}
			equality = fmt.Sprintf("%s = %s", expr, param)
			if i == 0 && term.notNull {
				bound = fmt.Sprintf("%s %s= %s", expr, operator, param)
			}
		}
		prefix := append(append([]string{}, equal...), comparison)
		arms = append(arms, "("+strings.Join(prefix, " AND ")+")")
		equal = append(equal, equality)
	}
	seek := "(" + strings.Join(arms, " OR ") + ")"
	if bound != "" {
		seek = "(" + bound + " AND " + seek + ")"
	}
	return seek, args, nil
}

// cursorPageMax is the most items PreviewCursorPage answers at once.
const cursorPageMax = 200

// Only the cursor page reader can skip the count, run the stream with JIT off
// and give an episode page its own form. Opt in on a copy so counts,
// seeks, membership queries and previews sharing the executor keep the general
// plan.
func (e *QueryExecutor) forCursorPage() *QueryExecutor {
	if e == nil {
		return nil
	}
	page := *e
	page.cursorPage = true
	return &page
}

func (e *QueryExecutor) prepareCursorPagePlan(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, after *QueryCursor) (previewPagePlan, int, bool, error) {
	if e == nil || e.Pool == nil {
		return previewPagePlan{}, 0, false, errors.New("query executor requires a database pool")
	}
	if limit < 1 || limit > cursorPageMax {
		return previewPagePlan{}, 0, false, fmt.Errorf("cursor limit must be between 1 and %d", cursorPageMax)
	}
	consumed := 0
	if after != nil {
		consumed = after.Consumed
		if consumed < 0 {
			return previewPagePlan{}, 0, false, errors.New("invalid cursor consumed count")
		}
	}
	if def.Limit != nil && !e.GroupByWork {
		if *def.Limit <= 0 {
			return previewPagePlan{}, 0, false, errors.New("query limit must be positive")
		}
		if consumed >= *def.Limit {
			return previewPagePlan{}, consumed, true, nil
		}
		limit = min(limit, *def.Limit-consumed)
	}
	e, err := e.listingMatches(ctx, def, access, limit+1, 0)
	if err != nil {
		return previewPagePlan{}, 0, false, err
	}
	if n := e.recentHistoryLimit(def, consumed, limit); e.cursorPage && n > 0 {
		recent := *e
		// Only the SQL changes. SourceArgs may also carry search terms.
		recent.SourceCTE, _ = historyCursorProjection(access, e.SnapshotAt, def.MediaScope, n)
		e = &recent
	}
	plan, err := e.buildPreviewPagePlan(def, access, limit, 0)
	if err != nil {
		return previewPagePlan{}, 0, false, err
	}
	if def.Limit != nil && !e.GroupByWork {
		plan.maxResults = *def.Limit - consumed
	}
	return plan, consumed, false, nil
}

// PreviewCursorPage uses a SQL keyset, including the identity tie breaker.
// Episode optimizations preserve the general relation's typed tuple.
// A first page that holds the whole list reports its length as the total. Any
// other total is Count's, except on a streamed date-viewed page, which reports
// an estimate.
// Page rows and optional count share
// one database snapshot; later pages observe live updates, not a retained snapshot.
func (e *QueryExecutor) PreviewCursorPage(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, after *QueryCursor, includeTotal bool) (QueryCursorPage, error) {
	read := func(planner *QueryExecutor) (QueryCursorPage, error) {
		plan, consumed, empty, err := planner.prepareCursorPagePlan(ctx, def, access, limit, after)
		if err != nil {
			return QueryCursorPage{}, err
		}
		if empty {
			return QueryCursorPage{Items: []*models.MediaItem{}}, nil
		}
		return e.executeCursorPage(ctx, def, access, plan, consumed, after, includeTotal)
	}
	page, err := read(e.forCursorPage())
	if errors.Is(err, errEpisodeFileSchemaMissing) {
		// The primary hasn't migrated yet or rolled back. The failed read's
		// transaction is closed, so the general page and count can start afresh.
		return read(e)
	}
	return page, err
}

func (e *QueryExecutor) executeCursorPage(ctx context.Context, def QueryDefinition, access AccessFilter, plan previewPagePlan, consumed int, after *QueryCursor, includeTotal bool) (QueryCursorPage, error) {
	sql, args, err := plan.cursorSQL(after)
	if err != nil {
		return QueryCursorPage{}, err
	}
	// Counting a streamed date-viewed result reads the profile's whole
	// history, seconds for a long one, while the page reads a page's worth of
	// plays; it answers an estimate instead, exact only when the first page
	// holds the whole result.
	estimateTotal := includeTotal && plan.streamsDateViewed
	if estimateTotal {
		includeTotal = false
	}
	// A lone page statement already reads one snapshot. The count, and the
	// further reads a short history page needs, take a transaction to share it.
	read := e.recentHistoryLimit(def, consumed, plan.limit)
	var q rowQuerier = e.Pool
	var tx pgx.Tx
	if includeTotal || read > 0 {
		if tx, err = e.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}); err != nil {
			return QueryCursorPage{}, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		q = tx
	}
	items, keys, err := e.queryCursorPageRows(ctx, q, plan, sql, args)
	if err != nil {
		if plan.episodeFilePage && episodeFileSchemaMissing(sql, err) {
			return QueryCursorPage{}, errEpisodeFileSchemaMissing
		}
		return QueryCursorPage{}, err
	}
	var total int
	if includeTotal && after == nil && read == 0 && len(items) <= plan.limit {
		// No row came back past the limit, so this first page is the whole
		// list and its length is the total. A history page read from only
		// recent plays (read > 0) can miss titles, so it still counts.
		total = len(items)
	} else if includeTotal {
		countSQL, countArgs, err := e.buildCountQuery(def, access)
		if err != nil {
			return QueryCursorPage{}, err
		}
		if err := e.queryRow(ctx, tx, countSQL, countArgs).Scan(&total); err != nil {
			return QueryCursorPage{}, fmt.Errorf("counting cursor page: %w", err)
		}
	}
	// The extra row proves no older play can affect the page or has_more.
	// An exact count can also prove the first page holds the whole result.
	complete := func() bool {
		return len(items) > plan.limit || includeTotal && after == nil && len(items) == total
	}
	if read > 0 && !complete() {
		// Most viewers have few plays, and the prefix already read them all.
		played, err := e.historyPlayCount(ctx, q, access)
		if err != nil {
			return QueryCursorPage{}, err
		}
		// A viewer who binges a few shows needs more plays than the prefix,
		// but rarely all of them. Widen once before reading everything.
		for _, plays := range []int{historyWiderPlays, 0} {
			if complete() || played <= read {
				break
			}
			read = plays
			wider := *e
			wider.SourceCTE, _ = historyCursorProjection(access, e.SnapshotAt, def.MediaScope, plays)
			full, err := wider.buildPreviewPagePlan(def, access, plan.limit, 0)
			if err != nil {
				return QueryCursorPage{}, err
			}
			sql, args, err = full.cursorSQL(after)
			if err != nil {
				return QueryCursorPage{}, err
			}
			items, keys, err = e.queryCursorPageRows(ctx, q, full, sql, args)
			if err != nil {
				return QueryCursorPage{}, err
			}
		}
	}
	result := QueryCursorPage{Items: items, HasMore: len(items) > plan.limit, Total: total, TotalExact: includeTotal}
	if result.HasMore {
		result.Items = items[:plan.limit]
	}
	if result.HasMore && len(result.Items) > 0 {
		result.Next = &keys[len(result.Items)-1]
		result.Next.Consumed = consumed + len(result.Items)
	}
	for _, item := range result.Items {
		if item.AddedAt == nil && !item.CreatedAt.IsZero() {
			item.AddedAt = new(item.CreatedAt)
		}
	}
	if estimateTotal {
		result.Total = consumed + len(result.Items)
		if result.HasMore {
			result.Total++
		}
		result.TotalExact = after == nil && !result.HasMore
	}
	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return QueryCursorPage{}, err
		}
	}
	return result, nil
}

// queryCursorPageRows runs a cursor page's statement and returns its items
// and each row's cursor key. A streamed date-viewed page runs with JIT off:
// the planner costs it far above jit_above_cost, so where an operator turned
// JIT on, compiling it took about a second of a page that runs in
// milliseconds. A streamed page never counts, so it needs no shared
// transaction, and readtx sends the setting in the same round trip as the
// query.
func (e *QueryExecutor) queryCursorPageRows(ctx context.Context, q rowQuerier, plan previewPagePlan, sql string, args []any) ([]*models.MediaItem, []QueryCursor, error) {
	var wrapped *cursorRows
	var items []*models.MediaItem
	scanPage := func(rows pgx.Rows) error {
		wrapped = &cursorRows{Rows: rows, terms: plan.cursorTerms}
		var err error
		items, err = scanItemsWithMangaCounts(wrapped)
		return err
	}
	if plan.streamsDateViewed {
		if err := readtx.Query(ctx, e.Pool, sql, args, scanPage, readtx.NoJIT); err != nil {
			return nil, nil, fmt.Errorf("querying cursor page: %w", err)
		}
		return items, wrapped.keys, nil
	}
	rows, err := e.query(ctx, q, sql, args) //nolint:rowserrcheck // scanItemsWithMangaCounts checks Err through the cursorRows wrapper
	if err != nil {
		return nil, nil, fmt.Errorf("querying cursor page: %w", err)
	}
	err = scanPage(rows)
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	return items, wrapped.keys, nil
}

// PreviewCursorIDs is PreviewCursorPage projecting only content_id (plus the
// keyset cursor tuple) under the exact same filter, access, grouping, and
// ordering predicates. Callers that only need ordered content IDs avoid
// transferring the full 65-column item projection and manga count subqueries.
func (e *QueryExecutor) PreviewCursorIDs(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, after *QueryCursor) (QueryCursorIDPage, error) {
	plan, consumed, empty, err := e.prepareCursorPagePlan(ctx, def, access, limit, after)
	if err != nil {
		return QueryCursorIDPage{}, err
	}
	if empty {
		return QueryCursorIDPage{IDs: []string{}}, nil
	}
	sql, args, err := plan.cursorIDsSQL(after)
	if err != nil {
		return QueryCursorIDPage{}, err
	}
	rows, err := e.query(ctx, e.Pool, sql, args)
	if err != nil {
		return QueryCursorIDPage{}, fmt.Errorf("querying cursor id page: %w", err)
	}
	defer rows.Close()
	wrapped := &cursorRows{Rows: rows, terms: plan.cursorTerms}
	ids := make([]string, 0, min(plan.limit+1, cursorPageMax+1))
	for wrapped.Next() {
		var id string
		if err := wrapped.Scan(&id); err != nil {
			return QueryCursorIDPage{}, fmt.Errorf("scanning cursor page id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return QueryCursorIDPage{}, fmt.Errorf("iterating cursor page ids: %w", err)
	}
	result := QueryCursorIDPage{IDs: ids, HasMore: len(ids) > plan.limit}
	if result.HasMore {
		result.IDs = ids[:plan.limit]
	}
	if result.HasMore && len(result.IDs) > 0 {
		result.Next = &wrapped.keys[len(result.IDs)-1]
		result.Next.Consumed = consumed + len(result.IDs)
	}
	return result, nil
}

func (p previewPagePlan) cursorSQL(after *QueryCursor) (string, []any, error) {
	return p.cursorSQLWithColumns(after, qualifiedListItemColumns("mi")+", "+mangaCountColumns("mi"))
}

func (p previewPagePlan) cursorIDsSQL(after *QueryCursor) (string, []any, error) {
	return p.cursorSQLWithColumns(after, cursorContentIDExpression)
}

func (p previewPagePlan) cursorSQLWithColumns(after *QueryCursor, baseColumns string) (string, []any, error) {
	seek, args, err := p.seekAfter(after)
	if err != nil {
		return "", nil, err
	}
	columns := baseColumns
	for _, term := range p.cursorTerms {
		columns += ", (" + term.expression + ")::text"
	}
	queryLimit := p.limit + 1
	if p.maxResults > 0 {
		queryLimit = min(queryLimit, p.maxResults)
	}
	args = append(args, queryLimit)
	if p.episodeFilePage {
		// Keep the wide episode rows out of the sort, including when a
		// selective rule makes a filter index cheaper than the order index.
		return fmt.Sprintf(`WITH page AS MATERIALIZED (
	SELECT * %s %s %s LIMIT $%d
)
SELECT %s FROM page ece
JOIN LATERAL (SELECT * FROM %s OFFSET 0) mi ON true
%s`, p.fromClausePaged, andWhere("", seek), p.orderBy, len(args),
			columns, fmt.Sprintf(episodeCatalogSelectBody, "e.content_id = ece.episode_id"), p.orderBy), args, nil
	}
	if p.shows != nil {
		dateSeek := ""
		if after != nil {
			// The date is the first key, so its argument is seek's first.
			if dateSeek, _, err = cursorSeekSQL(p.cursorTerms[:1], &QueryCursor{Keys: after.Keys[:1]}, p.limitArgIdx); err != nil {
				return "", nil, err
			}
		}
		return p.shows.sql(p, columns, seek, dateSeek, len(args)), args, nil
	}
	from, where := p.fromClausePaged, andWhere(p.whereClause, seek)
	if len(p.typeWheres) > 0 {
		// The types are disjoint and each arm keeps its type's first rows in
		// the page's order, so the merged arms hold the page's rows.
		arms := make([]string, len(p.typeWheres))
		for i, typeWhere := range p.typeWheres {
			arms[i] = fmt.Sprintf("(SELECT mi.content_id %s %s %s LIMIT $%d)", p.fromClausePaged, andWhere(typeWhere, seek), p.orderBy, len(args))
		}
		from = fmt.Sprintf("FROM (%s) typed_page JOIN %s ON mi.content_id = typed_page.content_id", strings.Join(arms, " UNION ALL "), mediaItemsBaseRelation)
		where = ""
	}
	return fmt.Sprintf("%sSELECT %s %s %s %s LIMIT $%d", p.withClause(), columns, from, where, p.orderBy, len(args)), args, nil
}

// whereAfter is the plan's WHERE clause narrowed to the rows after the
// cursor (all rows when after is nil), with every argument it binds.
func (p previewPagePlan) whereAfter(after *QueryCursor) (string, []any, error) {
	seek, args, err := p.seekAfter(after)
	if err != nil {
		return "", nil, err
	}
	return andWhere(p.whereClause, seek), args, nil
}

// seekAfter is the condition that keeps the rows after the cursor (empty when
// after is nil), with every argument the plan and that condition bind.
func (p previewPagePlan) seekAfter(after *QueryCursor) (string, []any, error) {
	args := append([]any{}, p.cteArgs...)
	args = append(args, p.args...)
	args = append(args, p.sortArgs...)
	if p.episodeFilePage && after != nil {
		if err := validateCursorKeys(p.cursorTerms, after); err != nil {
			return "", nil, err
		}
		return p.episodeFileSeek(after, args)
	}
	seek, seekArgs, err := cursorSeekSQL(p.cursorTerms, after, len(args)+1)
	if err != nil {
		return "", nil, err
	}
	return seek, append(args, seekArgs...), nil
}

// andWhere adds condition, when set, to a WHERE clause that may be empty.
func andWhere(where, condition string) string {
	switch {
	case condition == "":
		return where
	case where == "":
		return "WHERE " + condition
	default:
		return where + " AND " + condition
	}
}

func (p previewPagePlan) withClause() string {
	if len(p.ctes) == 0 {
		return ""
	}
	return "WITH " + strings.Join(p.ctes, ",\n") + "\n"
}

type cursorRows struct {
	pgx.Rows
	terms []queryCursorTerm
	keys  []QueryCursor
}

func (r *cursorRows) Scan(dest ...any) error {
	key := QueryCursor{Keys: make([]QueryCursorValue, len(r.terms))}
	for i, term := range r.terms {
		key.Keys[i].Kind = term.kind
		dest = append(dest, &key.Keys[i].Value)
	}
	if err := r.Rows.Scan(dest...); err != nil {
		return err
	}
	r.keys = append(r.keys, key)
	return nil
}

// SeekCursor locates the tuple immediately before a requested zero-based page
// position. Only explicit jumps use OFFSET, and with seek anchors they walk
// from the nearest anchor instead of the first row; continuations always use
// the tuple. The caller still binds the resulting cursor to its query and
// viewer scope.
func (e *QueryExecutor) SeekCursor(ctx context.Context, def QueryDefinition, access AccessFilter, index int) (*QueryCursor, error) {
	if index < 0 || index > 10000000 {
		return nil, fmt.Errorf("jump index must be between 0 and 10000000")
	}
	if index == 0 {
		return nil, nil
	}
	if e == nil || e.Pool == nil {
		return nil, fmt.Errorf("query executor requires a database pool")
	}
	if def.Limit != nil && *def.Limit > 0 && index >= *def.Limit {
		return nil, pgx.ErrNoRows
	}
	e, err := e.listingMatches(ctx, def, access, 1, index)
	if err != nil {
		return nil, err
	}
	plan, err := e.buildPreviewPagePlan(def, access, 1, 0)
	if err != nil {
		return nil, err
	}
	key, ok, err := e.episodeCatalogSeek(ctx, def, access, plan, index-1)
	if !ok {
		var anchored bool
		key, anchored, err = e.anchoredSeek(ctx, plan, index-1)
		if !anchored {
			key, err = e.queryTuple(ctx, plan, nil, index-1)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("seeking cursor: %w", err)
	}
	key.Consumed = index
	return key, nil
}

// queryTuple reads the sort tuple offset rows past the cursor (past the
// start when after is nil).
func (e *QueryExecutor) queryTuple(ctx context.Context, plan previewPagePlan, after *QueryCursor, offset int) (*QueryCursor, error) {
	where, args, err := plan.whereAfter(after)
	if err != nil {
		return nil, err
	}
	args = append(args, offset)
	return e.scanTuple(ctx, e.Pool, plan, fmt.Sprintf("%s %s LIMIT 1 OFFSET $%d", where, plan.orderBy, len(args)), args)
}

// queryTupleFor reads the sort tuple of the row with contentID through q, when
// the plan matches it. The pool and a pgx.Tx both satisfy q, so a caller can
// read tuples inside its own snapshot.
func (e *QueryExecutor) queryTupleFor(ctx context.Context, q searchIndexProviderQuerier, plan previewPagePlan, contentID string) (*QueryCursor, error) {
	where, args, err := plan.whereAfter(nil)
	if err != nil {
		return nil, err
	}
	args = append(args, contentID)
	match := fmt.Sprintf("%s = $%d", cursorContentIDExpression, len(args))
	if where == "" {
		where = "WHERE " + match
	} else {
		where += " AND " + match
	}
	return e.scanTuple(ctx, q, plan, where+" LIMIT 1", args)
}

// scanTuple selects the plan's sort tuple from its paged relation through q,
// filtered and bounded by tail.
func (e *QueryExecutor) scanTuple(ctx context.Context, q searchIndexProviderQuerier, plan previewPagePlan, tail string, args []any) (*QueryCursor, error) {
	columns := make([]string, len(plan.cursorTerms))
	key := &QueryCursor{Keys: make([]QueryCursorValue, len(plan.cursorTerms))}
	dest := make([]any, len(columns))
	for i, term := range plan.cursorTerms {
		columns[i] = "(" + term.expression + ")::text"
		key.Keys[i].Kind = term.kind
		dest[i] = &key.Keys[i].Value
	}
	sql := fmt.Sprintf("%sSELECT %s %s %s", plan.withClause(), strings.Join(columns, ", "), plan.fromClausePaged, tail)
	if err := e.queryRow(ctx, q, sql, args).Scan(dest...); err != nil {
		return nil, err
	}
	return key, nil
}

package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	browseSortRecentlyAdded  = "recently_added"
	browseTypeEpisode        = "episode"
	BrowseSortTitle          = "sort_title"
	BrowseSortReleaseDate    = "release_date"
	BrowseSortCreatedAt      = "created_at"
	BrowseSortYear           = "year"
	BrowseSortRatingIMDB     = "rating_imdb"
	BrowseSortRatingRTCritic = "rating_rt_critic"
	BrowseOrderDescending    = "desc"
)

// BrowseFilters represents all supported filter, sort, and pagination parameters
// for the /items browse endpoint.
type BrowseFilters struct {
	Type               string // single type ("movie") or comma-separated ("movie,series")
	Genre              string // single genre filter (GIN index)
	UserID             int
	ProfileID          string
	IsFavorite         bool
	IsPlayed           *bool
	IsResumable        bool
	Genres             []string // any matching genre
	Years              []int    // exact release years
	SearchTerm         string   // case-insensitive literal title substring
	NamePrefix         string   // case-insensitive prefix filter on the sort_title order key
	ContentIDs         []string // optional allowlist of exact content IDs
	LibraryID          int      // filter by specific library
	LibraryIDs         []int    // accessible library IDs (nil = all)
	DisabledLibraryIDs []int    // libraries whose membership globally hides an item
	// MaturityLimits and ExcludedMediaTypes mirror AccessFilter's.
	access.MaturityLimits
	ExcludedMediaTypes []string
	YearMin            int      // minimum year (inclusive)
	YearMax            int      // maximum year (inclusive)
	ContentRating      []string // comma-separated content ratings (e.g., PG-13, TV-MA)
	Status             string   // pending, matched, unmatched (optional filter)
	PersonID           int64    // filter items by person (joins item_people)
	Sort               string   // created_at, release_date, rating_imdb, rating_tmdb, rating_rt_critic, year, sort_title, recently_added
	Order              string   // asc, desc
	Limit              int
	MaxLimit           int // optional caller-specific cap; zero keeps the default browse cap
	Offset             int
	SnapshotAt         *time.Time // pagination fence: exclude items created after this timestamp
	RequireBackdrop    bool       // only return items with a non-empty backdrop_path (Jellyfin ImageTypes=Backdrop filter)
	AudioLanguages     []string   // any accessible file has an audio track in one of these languages
	SubtitleLanguages  []string   // any accessible file has an embedded or external subtitle in one of these languages
	MaxPlaybackQuality string     // viewer quality ceiling for file-level language predicates and facets
	// Jellyfin-compat predicates, applied by appendCompatBrowsePredicates.
	// NameLessThan and NameStartsWithOrGreater compare the sort_title order key
	// so a count of the preceding rows is a grid position (letter jump).
	NameLessThan            string
	NameStartsWithOrGreater string
	ExcludeContentIDs       []string
	Studios                 []string // any matching studio name
	OfficialRatings         []string // exact content ratings
	MinCommunityRating      float64  // minimum rating_imdb, the compat CommunityRating
	MinCriticRating         float64  // minimum rating_rt_critic, the compat CriticRating
	MinPremiereDate         string   // inclusive YYYY-MM-DD on release/first-air date
	MaxPremiereDate         string   // inclusive YYYY-MM-DD on release/first-air date
	// ScopeFacetFilesToAccess limits the audio/subtitle language facets to
	// files the viewer may play (library lists and MaxPlaybackQuality), as the
	// Jellyfin-compat Filters2 languages must agree with its language filters.
	ScopeFacetFilesToAccess bool
	// Viewer is the viewer's own access, which the fields above narrow to a list
	// (AccessFilter.Viewer).
	Viewer *AccessFilter
	// Internal source scope stays in SQL instead of materializing an ID allowlist.
	historySource     bool
	contentSourceSQL  string
	contentSourceArgs []any
}

// BrowseResult contains the paginated result of a browse query.
type BrowseResult struct {
	Items   []*models.MediaItem `json:"items"`
	Total   int                 `json:"total"`
	HasMore bool                `json:"has_more"`
}

// BrowseRepository provides browse/filter queries on the media_items table.
type BrowseRepository struct {
	pool *pgxpool.Pool
	// facetValues caches facet value lists for typeahead; every resolver
	// over this repository shares it.
	facetValues *facetValueCache
	// technicalFacets caches the resolution and track language lists of
	// scopes; see technicalFacetCache.
	technicalFacets *technicalFacetCache
	// bookmarks, when set, resume pages past the first; see PageBookmarks.
	bookmarks *PageBookmarks
}

// NewBrowseRepository creates a new BrowseRepository.
func NewBrowseRepository(pool *pgxpool.Pool) *BrowseRepository {
	return &BrowseRepository{
		pool:            pool,
		facetValues:     newFacetValueCache(facetValueCacheTTL, facetValueCacheBudget),
		technicalFacets: newTechnicalFacetCache(),
	}
}

// WithPageBookmarks makes later pages of a browse resume from bookmarks.
func (r *BrowseRepository) WithPageBookmarks(bookmarks *PageBookmarks) *BrowseRepository {
	r.bookmarks = bookmarks
	return r
}

// facetFetcher returns the production facetFetcher over this repository.
func (r *BrowseRepository) facetFetcher() *pgxFacetFetcher {
	return &pgxFacetFetcher{pool: r.pool, values: r.facetValues, technical: r.technicalFacets}
}

// Pool returns the underlying pgx pool for ad-hoc queries.
func (r *BrowseRepository) Pool() *pgxpool.Pool {
	return r.pool
}

// Browse executes a filtered, sorted, paginated query against media_items.
func (r *BrowseRepository) Browse(ctx context.Context, filters BrowseFilters) (*BrowseResult, error) {
	return r.browse(ctx, filters, true)
}

func (r *BrowseRepository) BrowsePage(ctx context.Context, filters BrowseFilters, includeTotal bool) (*BrowseResult, error) {
	return r.browse(ctx, filters, includeTotal)
}

func (r *BrowseRepository) browse(ctx context.Context, filters BrowseFilters, includeTotal bool) (*BrowseResult, error) {
	plan, earlyEmpty, err := r.buildBrowsePlan(filters)
	if err != nil {
		return nil, err
	}
	if earlyEmpty {
		return &BrowseResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false}, nil
	}

	var list *bookmarkedList
	if plan.groupByClause == "" {
		list = r.bookmarks.open(filters, plan.fromClause+" "+plan.whereClause, strings.TrimPrefix(plan.orderBy, "ORDER BY "), plan.args, plan.offset, plan.limit)
		plan.selectClause += list.keyColumns(func(expression string) string { return expression })
	}
	var (
		items []*models.MediaItem
		total int
	)
	read := func(page browseQueryPlan, resumed bool) (int, error) {
		dataQuery, queryArgs := page.pagedSQL(false)
		if resumed {
			queryArgs = database.PlanPerRunArgs(r.pool, queryArgs)
		}
		rows, err := r.pool.Query(ctx, dataQuery, queryArgs...)
		if err != nil {
			return 0, fmt.Errorf("browsing media items: %w", err)
		}
		defer rows.Close()
		items, err = scanBrowseItems(list.keyedRows(rows))
		return len(items), err
	}
	resumed, err := list.resume(plan.limitArgIdx, func(seek string, args []any, skip int) (int, error) {
		return read(plan.after(seek, args, skip), true)
	})
	if err == nil && !resumed {
		_, err = read(plan, false)
	}
	if err != nil {
		return nil, err
	}

	hasMore := false
	hasExtraRow := len(items) > plan.limit
	if hasExtraRow {
		items = items[:plan.limit]
	}
	list.remember(hasExtraRow)
	if includeTotal {
		switch {
		case plan.offset == 0 && len(items) == 0:
			total = 0
		case !hasExtraRow && len(items) > 0:
			total = plan.offset + len(items)
		default:
			countSQL, countArgs := plan.countSQL()
			if total, err = list.total(ctx, r.pool, hasExtraRow, countSQL, countArgs); err != nil {
				return nil, fmt.Errorf("count browse page: %w", err)
			}
		}
		hasMore = total > plan.offset+plan.limit
	} else if hasExtraRow {
		hasMore = true
	}

	return &BrowseResult{
		Items:   items,
		Total:   total,
		HasMore: hasMore,
	}, nil
}

// BrowseCount returns the total a browse of filters would report without
// fetching a page (Jellyfin's Limit=0).
func (r *BrowseRepository) BrowseCount(ctx context.Context, filters BrowseFilters) (int, error) {
	// The sort never changes which items match, and the count has no ORDER
	// BY, so leave it out: recently_added would join and group every
	// membership row only to order them.
	filters.Sort = ""
	plan, earlyEmpty, err := r.buildBrowsePlan(filters)
	if err != nil {
		return 0, err
	}
	if earlyEmpty {
		return 0, nil
	}
	countSQL, countArgs := plan.countSQL()
	var total int
	if err := r.pool.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count browse: %w", err)
	}
	return total, nil
}

// BrowseContentIDs returns the content ids of the items a browse of filters
// lists, in one statement and without their rows, for a caller that needs the
// whole listing rather than a page of it. It returns at most limit ids, the
// items the catalog has had longest first (created_at, then content_id), and
// does not use the filters' Sort, Order, Limit and Offset.
//
// The read runs on db, the pool or a transaction, so a caller that already
// holds a transaction does not take a second connection for it.
func (r *BrowseRepository) BrowseContentIDs(ctx context.Context, db RowQuerier, filters BrowseFilters, limit int) ([]string, error) {
	plan, earlyEmpty, err := r.buildBrowsePlan(filters)
	if err != nil || earlyEmpty {
		return nil, err
	}
	query, args := plan.contentIDsSQL(limit)
	rows, _ := db.Query(ctx, query, args...)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("browse content ids: %w", err)
	}
	return ids, nil
}

// BrowseRecentlyAddedAcrossLibraries serves a recently_added browse spanning
// multiple libraries by running the proven single-library index path once per
// library and merging the already-sorted results in memory. Each per-library
// query filters on exactly one media_folder_id, so it takes the
// singleLibraryNoDedup fast path and walks idx_item_libraries_folder_seen_content
// as a top-N index scan (~1ms). N small walks replace one multi-library
// MIN(first_seen_at) + GROUP BY scan of the whole catalog (HashAggregate over
// ~180k groups + top-N heapsort, ~2s with a wide projection and cold cache).
//
// It only serves offset 0 — the /Items/Latest hot path. A per-library top-Limit
// fetch cannot satisfy a deep global offset, so callers must route offset>0
// pages to BrowsePage; passing a positive Offset here is an error rather than a
// silently-wrong page.
//
// Cross-library dedup is performed app-side: a content_id present in more than
// one library keeps the EARLIEST first_seen_at, preserving the
// MIN(first_seen_at) "added at" semantics of the multi-library GROUP BY path.
// The reported Total is a lower bound (exact when the page is the whole result),
// chosen so HasMore remains correct for offset 0.
//
// Known limitation vs the exact GROUP BY query, bounded to content_ids that
// live in 2+ libraries: such a dup is only deduped against the slices actually
// fetched, so if its true MIN(first_seen_at) library does not rank it in that
// library's top-Limit, the merge sees only a later first_seen_at and may rank it
// too recent (or drop it if it is outside top-Limit in every library holding it).
// This is acceptable for an approximate "recently added" rail; do not reuse this
// path where exact MIN ranking across libraries is required.
func (r *BrowseRepository) BrowseRecentlyAddedAcrossLibraries(ctx context.Context, base BrowseFilters, libraryIDs []int) (*BrowseResult, error) {
	if base.Offset > 0 {
		return nil, fmt.Errorf("browse recently added across libraries: offset %d unsupported, use BrowsePage", base.Offset)
	}
	limit := base.Limit
	if limit <= 0 {
		limit = 20
	}
	// Each per-library subquery is clamped to MaxLimit by BrowsePage, but the
	// merged page is trimmed to this `limit`; clamp it too so the final result
	// honors the same BrowseFilters.MaxLimit contract as the single-library path.
	if base.MaxLimit > 0 && limit > base.MaxLimit {
		limit = base.MaxLimit
	}

	perLibrary := make([][]*models.MediaItem, 0, len(libraryIDs))
	anyLibraryHasMore := false
	for _, id := range libraryIDs {
		sub := recentlyAddedLibraryBrowseFilters(base, id, limit)
		res, err := r.BrowsePage(ctx, sub, false)
		if err != nil {
			return nil, fmt.Errorf("browse recently added in library %d: %w", id, err)
		}
		if res == nil {
			continue
		}
		perLibrary = append(perLibrary, res.Items)
		if res.HasMore {
			anyLibraryHasMore = true
		}
	}

	merged := mergeRecentlyAddedItems(perLibrary)
	// More results exist when the merged set already overflows the page, or when
	// any single library still has rows behind its own top-Limit window (which
	// implies that library alone holds more than `limit` items).
	hasMore := anyLibraryHasMore || len(merged) > limit
	total := len(merged)
	if hasMore && total <= limit {
		// A library has rows beyond the page but the merged set fit exactly;
		// nudge the total so offset-0 HasMore stays true for total-driven callers.
		total = limit + 1
	}
	if len(merged) > limit {
		merged = merged[:limit]
	}

	return &BrowseResult{Items: merged, Total: total, HasMore: hasMore}, nil
}

func recentlyAddedLibraryBrowseFilters(base BrowseFilters, libraryID, limit int) BrowseFilters {
	base.LibraryID = libraryID
	// Clear the multi-library allowlist to select the direct single-library
	// index path. Keep the global deny list: an item also linked to a disabled
	// library must remain hidden even while this subquery walks an enabled one.
	base.LibraryIDs = nil
	base.Offset = 0
	base.Limit = limit
	return base
}

// mergeRecentlyAddedItems merges per-library recently_added result slices — each
// already sorted by first_seen_at DESC, content_id ASC — into a single globally
// ordered slice. Duplicate content_ids are collapsed to one entry whose AddedAt
// is the EARLIEST across libraries, mirroring MIN(first_seen_at) from the
// multi-library GROUP BY path. The result is sorted by AddedAt DESC, content_id
// ASC and is NOT truncated; callers trim to the page size and derive HasMore.
func mergeRecentlyAddedItems(perLibrary [][]*models.MediaItem) []*models.MediaItem {
	byID := make(map[string]*models.MediaItem)
	order := make([]*models.MediaItem, 0)
	for _, items := range perLibrary {
		for _, it := range items {
			if it == nil {
				continue
			}
			existing, ok := byID[it.ContentID]
			if !ok {
				byID[it.ContentID] = it
				order = append(order, it)
				continue
			}
			// Keep the earliest first_seen_at to preserve MIN semantics.
			if addedAtBefore(it.AddedAt, existing.AddedAt) {
				existing.AddedAt = it.AddedAt
			}
		}
	}
	// Re-sort after dedup because collapsing to MIN(first_seen_at) can move an
	// item earlier than its position in any single per-library slice.
	slices.SortStableFunc(order, compareRecentlyAdded)
	return order
}

// compareRecentlyAdded orders items by AddedAt DESC, then content_id ASC,
// matching "ORDER BY mil.first_seen_at DESC, mi.content_id ASC". A nil AddedAt
// sorts last (treated as the oldest).
func compareRecentlyAdded(a, b *models.MediaItem) int {
	at, bt := a.AddedAt, b.AddedAt
	switch {
	case at == nil && bt == nil:
		// fall through to the content_id tie-break
	case at == nil:
		return 1
	case bt == nil:
		return -1
	default:
		if at.After(*bt) {
			return -1
		}
		if at.Before(*bt) {
			return 1
		}
	}
	return strings.Compare(a.ContentID, b.ContentID)
}

// addedAtBefore reports whether a is strictly earlier than b, treating nil as
// the oldest possible value so a real timestamp always wins the MIN.
func addedAtBefore(a, b *time.Time) bool {
	if a == nil {
		return b != nil
	}
	if b == nil {
		return false
	}
	return a.Before(*b)
}

// browseQueryPlan captures the rendered SQL fragments and bound args for a
// browse data query. It is produced by buildBrowsePlan and consumed both by
// browse() (to execute) and by tests (to inspect the emitted SQL without a
// database).
type browseQueryPlan struct {
	selectClause  string
	fromClause    string
	whereClause   string
	groupByClause string
	orderBy       string
	// args holds bound values for the FROM/WHERE/GROUP BY portion of the
	// plan. orderArgs is kept separate so countSQL — which omits ORDER BY —
	// can bind only the args its SQL actually references. Combining the two
	// would make countSQL pass extra bound values past the count query's
	// placeholder set, and pgx/Postgres reject that with "bind message
	// supplies N parameters, but prepared statement requires M". The
	// random+SnapshotAt sort path (buildOrderByPlan) is the canonical case:
	// it bakes a bound timestamp arg into the ORDER BY expression that the
	// count query has no use for.
	args        []any
	orderArgs   []any
	limit       int
	offset      int
	limitArgIdx int // 1-based bound-arg index for the LIMIT param
	// itemJoin joins a page's items back by ID for pages past the first (see
	// pagedSQL). It is empty for the first page and when the plan groups its
	// rows.
	itemJoin string
}

// countSQL renders a count-only query that returns the total number of rows
// matching the plan's FROM/WHERE/GROUP BY, ignoring LIMIT/OFFSET/ORDER BY.
// Used by exact-total callers so the data SELECT can remain a pure page query.
// Wraps the inner query in `SELECT COUNT(*) FROM (...) sub` so any GROUP BY in
// the inner query is preserved.
//
// Binds only p.args (FROM/WHERE/GROUP BY values). orderArgs are deliberately
// excluded — the count SQL has no ORDER BY clause to reference them, and
// passing extra bound values would fail with "bind message supplies N
// parameters, but prepared statement requires M".
func (p browseQueryPlan) countSQL() (string, []any) {
	args := append([]any{}, p.args...)
	sql := fmt.Sprintf(
		"SELECT COUNT(*) FROM (SELECT 1 FROM %s %s %s) sub",
		p.fromClause, p.whereClause, p.groupByClause,
	)
	return sql, args
}

// contentIDsSQL renders the id-only query over the plan's FROM and WHERE. It
// groups by the primary key alone, which removes the rows a library join
// repeats without carrying the item columns through the grouping and the sort.
func (p browseQueryPlan) contentIDsSQL(limit int) (string, []any) {
	args := append([]any{}, p.args...)
	sql := fmt.Sprintf(
		"SELECT mi.content_id FROM %s %s GROUP BY mi.content_id ORDER BY mi.created_at, mi.content_id LIMIT $%d",
		p.fromClause, p.whereClause, len(args)+1,
	)
	return sql, append(args, limit)
}

// after returns the plan for the rows that seek keeps, less the first skip of
// them. The plan must have no order args; args bind seek's placeholders.
func (p browseQueryPlan) after(seek string, args []any, skip int) browseQueryPlan {
	p.whereClause = andWhere(p.whereClause, seek)
	p.args = append(slices.Clone(p.args), args...)
	p.limitArgIdx += len(args)
	p.offset = skip
	return p
}

// pagedSQL renders the final paged SELECT and returns it together with the
// fully-bound arg list. The query always asks for one extra row so callers can
// detect whether more pages exist without coupling the sorted page fetch to an
// exact count.
//
// OFFSET reads and sorts every row it skips. Past the first page the query
// therefore picks the page's IDs first and reads the wide item columns only for
// those, so a client paging through a large library doesn't fetch and sort every
// earlier item in full on each request. A grouped plan keeps one step: its
// select list aggregates the joined rows.
func (p browseQueryPlan) pagedSQL(_ bool) (string, []any) {
	queryLimit := p.limit
	queryLimit++
	// Bind order: where/from args, then order-by args, then LIMIT, then OFFSET.
	// limitArgIdx is computed by buildBrowsePlan after consuming order args, so
	// it correctly points at LIMIT after the orderArgs are bound below.
	args := append([]any{}, p.args...)
	args = append(args, p.orderArgs...)
	args = append(args, queryLimit, p.offset)
	offsetArgIdx := p.limitArgIdx + 1

	pageSQL := func(selectList string) string {
		return fmt.Sprintf(
			"SELECT %s FROM %s %s %s %s LIMIT $%d OFFSET $%d",
			selectList, p.fromClause, p.whereClause, p.groupByClause, p.orderBy,
			p.limitArgIdx, offsetArgIdx,
		)
	}
	if p.itemJoin == "" {
		return pageSQL(p.selectClause), args
	}
	// ARRAY(subquery) keeps the subquery's order, and WITH ORDINALITY carries
	// it to the outer query without repeating the sort expressions.
	return fmt.Sprintf(
		"SELECT %s FROM unnest(ARRAY(%s)) WITH ORDINALITY AS page(content_id, position) JOIN %s ORDER BY page.position",
		p.selectClause, pageSQL("mi.content_id"), p.itemJoin,
	), args
}

// buildBrowsePlan assembles the WHERE clause, FROM clause, args, ORDER BY, and
// GROUP BY for a browse query. It performs no I/O. browse() uses it to run the
// actual query; tests use it to assert the emitted SQL. earlyEmpty == true
// means the filters are unsatisfiable (e.g. empty library allowlist) and the
// caller should return an empty result without executing.
func (r *BrowseRepository) buildBrowsePlan(filters BrowseFilters) (browseQueryPlan, bool, error) {
	// Normalize defaults.
	if filters.Limit <= 0 {
		filters.Limit = 20
	}
	maxLimit := filters.MaxLimit
	if maxLimit <= 0 {
		maxLimit = 100
	}
	if filters.Limit > maxLimit {
		filters.Limit = maxLimit
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}
	// scopeLibraryIDs restricts which library rows the browse joins. A browse
	// of one library that also carries the viewer's allowed libraries (as every
	// Jellyfin library browse does) is still a single-library browse: the
	// allowed list either contains that library and adds nothing, or leaves
	// nothing to return. Leaving it out keeps the single-library index walk
	// below. filters.LibraryIDs itself stays set: the file-level predicates
	// (audio and subtitle languages) still limit files to allowed libraries.
	scopeLibraryIDs := filters.LibraryIDs
	if filters.LibraryID > 0 && filters.LibraryIDs != nil {
		if !slices.Contains(filters.LibraryIDs, filters.LibraryID) {
			return browseQueryPlan{}, true, nil
		}
		scopeLibraryIDs = nil
	}
	if filters.Order == "" {
		filters.Order = "desc"
	}
	if filters.Sort == "" {
		filters.Sort = "created_at"
	}

	// Build WHERE clause and args.
	var conditions []string
	var args []any
	argIdx := 1

	// Type filter (supports comma-separated multi-type, e.g. "movie,series").
	var browseTypes []string
	if filters.Type != "" {
		browseTypes = splitTypes(filters.Type)
		if len(browseTypes) == 1 {
			conditions = append(conditions, fmt.Sprintf("mi.type = $%d", argIdx))
			args = append(args, browseTypes[0])
			argIdx++
		} else {
			conditions = append(conditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
			args = append(args, browseTypes)
			argIdx++
		}
	}

	if filters.ContentIDs != nil {
		if len(filters.ContentIDs) == 0 {
			return browseQueryPlan{}, true, nil
		}
		conditions = append(conditions, fmt.Sprintf("mi.content_id = ANY($%d)", argIdx))
		args = append(args, filters.ContentIDs)
		argIdx++
	}

	appendBrowseContentSource(filters, &conditions, &args, &argIdx)
	appendCompatBrowsePredicates(filters, &conditions, &args, &argIdx)

	// Genre filter (GIN array containment).
	if filters.Genre != "" {
		conditions = append(conditions, fmt.Sprintf("mi.genres @> ARRAY[$%d]::text[]", argIdx))
		args = append(args, filters.Genre)
		argIdx++
	}

	if prefix := strings.TrimSpace(filters.NamePrefix); prefix != "" {
		condition, arg := sortTitlePrefixCondition(prefix, argIdx)
		conditions = append(conditions, condition)
		args = append(args, arg)
		argIdx++
	}

	// Year range filters.
	if filters.YearMin > 0 {
		conditions = append(conditions, fmt.Sprintf("mi.year >= $%d", argIdx))
		args = append(args, filters.YearMin)
		argIdx++
	}
	if filters.YearMax > 0 {
		conditions = append(conditions, fmt.Sprintf("mi.year <= $%d", argIdx))
		args = append(args, filters.YearMax)
		argIdx++
	}

	// Content rating filter (multi-value).
	if len(filters.ContentRating) > 0 {
		conditions = append(conditions, fmt.Sprintf("mi.content_rating = ANY($%d)", argIdx))
		args = append(args, filters.ContentRating)
		argIdx++
	}

	// Status filter.
	if filters.Status != "" {
		conditions = append(conditions, fmt.Sprintf("mi.status = $%d", argIdx))
		args = append(args, filters.Status)
		argIdx++
	}

	// Backdrop presence filter (Jellyfin ImageTypes=Backdrop). Pushed down so
	// random/limited selections only ever pick items that actually have a
	// backdrop — filtering after the LIMIT would wrongly return empty pages.
	if filters.RequireBackdrop {
		conditions = append(conditions, "NULLIF(BTRIM(mi.backdrop_path), '') IS NOT NULL")
	}

	// Library access control: restrict to user's accessible libraries. A
	// library allowance is an EXISTS membership check (see below), not a join:
	// joining it fans a title in several allowed libraries out into rows that
	// a GROUP BY over every item column then has to sort back together. Only
	// the recently_added sort, which orders by the earliest first_seen_at
	// among the allowed libraries, joins and aggregates the membership rows.
	needsLibJoin := filters.LibraryID > 0 || filters.Sort == browseSortRecentlyAdded
	needsPersonJoin := filters.PersonID > 0
	// When filtering by exactly one library and no person join, each
	// content_id matches at most one mil row, so the GROUP BY usually added
	// to dedup the junction join is unnecessary. Skipping it lets ORDER BY
	// mil.first_seen_at exploit idx_item_libraries_folder_seen_content
	// directly — turning a full-library scan + heapsort into a top-N index
	// walk.
	singleLibraryNoDedup := filters.LibraryID > 0 && scopeLibraryIDs == nil && !needsPersonJoin

	if filters.PersonID > 0 {
		conditions = append(conditions, fmt.Sprintf("ip.person_id = $%d", argIdx))
		args = append(args, filters.PersonID)
		argIdx++
	}

	libraryArgIdx := argIdx // meaningful only when filters.LibraryID is set
	if filters.LibraryID > 0 {
		conditions = append(conditions, fmt.Sprintf("mil.media_folder_id = $%d", argIdx))
		args = append(args, filters.LibraryID)
		argIdx++
	}

	// allowedArgIdx is the placeholder of the allowed library IDs when the
	// allowance is an EXISTS check, so the select list can reuse it for the
	// item's added_at; 0 otherwise.
	allowedArgIdx := 0
	if scopeLibraryIDs != nil {
		if len(scopeLibraryIDs) == 0 {
			// User has empty library access — return no results.
			return browseQueryPlan{}, true, nil
		}
		if needsLibJoin {
			conditions = append(conditions, fmt.Sprintf("mil.media_folder_id = ANY($%d)", argIdx))
		} else {
			allowedArgIdx = argIdx
			conditions = append(conditions, fmt.Sprintf(
				"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = ANY($%d))", allowedArgIdx))
		}
		args = append(args, scopeLibraryIDs)
		argIdx++
	}

	// Without the membership join or an allowance an item must still belong to
	// some library; the allowance's EXISTS already requires that.
	if !needsLibJoin && allowedArgIdx == 0 {
		conditions = append(conditions, InSomeLibraryWhere("mi.content_id"))
	}
	// The conditions above keep the item itself to these libraries; a book also
	// needs an edition the viewer may see in one of them.
	viewer := AccessFilter{
		AllowedLibraryIDs: scopeLibraryIDs, DisabledLibraryIDs: filters.DisabledLibraryIDs,
		MaturityLimits: filters.MaturityLimits, ExcludedMediaTypes: filters.ExcludedMediaTypes, Viewer: filters.Viewer,
	}
	if filters.LibraryID > 0 {
		viewer.AllowedLibraryIDs = []int{filters.LibraryID}
	}
	ApplyItemAccess("mi", ItemRead{InLibrary: true, OnePerBook: true, ByKey: filters.namesItems(), Types: browseTypes}, viewer, &conditions, &args, &argIdx)

	// Manga chapters (type='ebook' rows linked into a manga series) are internal
	// sub-units and must never surface as standalone catalog items.
	conditions = append(conditions, MangaChapterExclusionWhere("mi"))

	if filters.SnapshotAt != nil {
		conditions = append(conditions, fmt.Sprintf("mi.created_at <= $%d", argIdx))
		args = append(args, *filters.SnapshotAt)
		argIdx++
	}

	// Build FROM clause with optional JOIN.
	fromClause := "media_items mi"
	if needsLibJoin {
		fromClause = "media_items mi JOIN media_item_libraries mil ON mi.content_id = mil.content_id"
	}
	books := newShownBooks(viewer, browseTypes, filters.namesItems(), &args, &argIdx)
	if needsPersonJoin {
		fromClause += " JOIN " + books.credits(true, bookCreditKinds...) + " ip ON ip.content_id = mi.content_id"
	}

	// Build WHERE string.
	whereClause := ""
	if len(conditions) > 0 {
		whereClause = books.text("WHERE " + strings.Join(conditions, " AND "))
	}
	fromClause += books.join()

	// Build ORDER BY clause. orderArgs are kept out of `args` so countSQL can
	// bind only its FROM/WHERE/GROUP BY values; pagedSQL binds them together.
	// argIdx still advances past them so limitArgIdx points at the right
	// LIMIT placeholder once orderArgs are bound positionally before LIMIT.
	orderBy, orderArgs := buildOrderByPlan(filters.Sort, filters.Order, filters.SnapshotAt, argIdx, singleLibraryNoDedup, browseFiltersAreMovieOnly(filters))
	argIdx += len(orderArgs)

	// Only run the manga count subqueries when the scope can contain manga
	// series; a non-manga type filter rules them out, so substitute NULL
	// placeholders and skip two correlated subqueries per row on the hot path.
	mangaCounts := mangaCountColumns("mi")
	if !browseScopeMayContainManga(filters) {
		mangaCounts = nullMangaCountColumns()
	}
	selectClause := browseItemColumns("mi") + ", " + mangaCounts
	groupByClause := ""
	switch {
	case singleLibraryNoDedup:
		// Single library, no person join: mil row is unique per content_id.
		// Project mil.first_seen_at directly so ORDER BY can use the index.
		selectClause += ", mil.first_seen_at"
	case needsLibJoin:
		// recently_added across libraries, or one library with a person join:
		// dedup with GROUP BY and expose the earliest first_seen_at as the
		// "added at" timestamp.
		selectClause += ", MIN(mil.first_seen_at)"
		groupByClause = "GROUP BY " + browseGroupByColumns("mi")
	case allowedArgIdx > 0:
		// Library allowance: "added at" is still the earliest first_seen_at
		// among the allowed libraries. Only the returned page evaluates it,
		// as no ORDER BY here reads it.
		selectClause += fmt.Sprintf(
			", (SELECT MIN(added.first_seen_at) FROM media_item_libraries added WHERE added.content_id = mi.content_id AND added.media_folder_id = ANY($%d))",
			allowedArgIdx,
		)
		if needsPersonJoin {
			groupByClause = "GROUP BY " + browseGroupByColumns("mi")
		}
	case needsPersonJoin:
		// Person join needs GROUP BY to deduplicate, but mil is not available.
		selectClause += ", mi.created_at"
		groupByClause = "GROUP BY " + browseGroupByColumns("mi")
	default:
		// No junction join — use created_at as the added_at fallback.
		selectClause += ", mi.created_at"
	}

	itemJoin := ""
	if filters.Offset > 0 && groupByClause == "" {
		itemJoin = "media_items mi ON mi.content_id = page.content_id"
		if singleLibraryNoDedup {
			// The select list reads the item's first_seen_at in this library.
			itemJoin += fmt.Sprintf(" JOIN media_item_libraries mil ON mil.content_id = mi.content_id AND mil.media_folder_id = $%d", libraryArgIdx)
		}
	}

	return browseQueryPlan{
		selectClause:  selectClause,
		fromClause:    fromClause,
		whereClause:   whereClause,
		groupByClause: groupByClause,
		orderBy:       orderBy,
		args:          args,
		orderArgs:     orderArgs,
		limit:         filters.Limit,
		offset:        filters.Offset,
		limitArgIdx:   argIdx,
		itemJoin:      itemJoin,
	}, false, nil
}

// RestrictToLibraryCollection limits a browse to the members of a stored
// library collection. The membership is joined in SQL rather than passed as a
// ContentIDs allowlist, so a large collection costs one page, not every ID.
func (f *BrowseFilters) RestrictToLibraryCollection(collectionID string) {
	f.contentSourceSQL = "SELECT media_item_id FROM library_collection_items WHERE collection_id = $1"
	f.contentSourceArgs = []any{collectionID}
}

// namesItems reports whether the filters start from a list of items, such as a
// collection's, a history's or a person's, rather than from a library.
func (f BrowseFilters) namesItems() bool {
	return f.ContentIDs != nil || f.contentSourceSQL != "" || f.PersonID > 0
}

func appendBrowseContentSource(filters BrowseFilters, conditions *[]string, args *[]any, argIdx *int) {
	if filters.contentSourceSQL == "" {
		return
	}
	*conditions = append(*conditions, "mi.content_id IN ("+rebindSQLPlaceholders(filters.contentSourceSQL, *argIdx-1)+")")
	*args = append(*args, filters.contentSourceArgs...)
	*argIdx += len(filters.contentSourceArgs)
}

// filterWhereClause builds the common WHERE clause and FROM clause used by the
// ListXxx distinct-value methods.  If the returned earlyEmpty flag is true the
// caller should return an empty result immediately (e.g. when LibraryIDs is an
// empty slice).
func filterWhereClause(filters BrowseFilters) (fromClause, whereClause string, args []any, earlyEmpty bool) {
	return filterWhereClauseForSource(filters, "media_items mi", "")
}

// facetViewer is the viewer's access in the libraries whose items
// filterWhereClauseForSource keeps to.
func (f BrowseFilters) facetViewer() AccessFilter {
	viewer := AccessFilter{
		AllowedLibraryIDs: f.LibraryIDs, DisabledLibraryIDs: f.DisabledLibraryIDs,
		MaturityLimits: f.MaturityLimits, ExcludedMediaTypes: f.ExcludedMediaTypes,
		MaxPlaybackQuality: f.MaxPlaybackQuality, Viewer: f.Viewer,
	}
	if f.LibraryID > 0 {
		viewer.AllowedLibraryIDs = []int{f.LibraryID}
	}
	return viewer
}

// returnsBooks reports whether books can be among the items that a facet reads.
func (f BrowseFilters) returnsBooks(mediaScope string) bool {
	types := splitTypes(f.Type)
	return !isEpisodeCatalogScope(mediaScope) && rowsJudgedAmong(types, f.facetViewer().withoutAbsentBooks(types)) != everyRow
}

func filterWhereClauseForSource(filters BrowseFilters, baseRelation string, mediaScope string) (fromClause, whereClause string, args []any, earlyEmpty bool) {
	items, earlyEmpty := facetItemsOf(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return "", "", nil, true
	}
	return items.from(), items.where, items.args, false
}

// facetItems are the items that a facet reads its values from. Read args last: books
// adds to them.
type facetItems struct {
	relation, where string
	args            []any
	// books is how the viewer is shown the books among them, nil for their own rows.
	books *shownBooks
}

// from is the FROM clause, for a query that has named the text it reads (books.column).
func (f *facetItems) from() string {
	return f.relation + f.books.join()
}

// series is the relation of the series of the items.
func (f *facetItems) series(filters BrowseFilters, mediaScope string) string {
	if f.books == nil {
		return bookSeriesSQL(mediaScope, filters.returnsBooks(mediaScope))
	}
	return f.books.series(false)
}

// facetItemsOf is filterWhereClauseForSource for a facet of what books take from their
// editions: text, credits or series.
func facetItemsOf(filters BrowseFilters, baseRelation string, mediaScope string) (items *facetItems, earlyEmpty bool) {
	var conditions []string
	var args []any
	argIdx := 1
	libraryContentExpr := catalogLibraryContentExprForScope(mediaScope, "mi")
	membershipTable, membershipKey := catalogLibraryMembershipTableAndKeyForScope(mediaScope)

	var types []string
	if filters.Type != "" {
		types = splitTypes(filters.Type)
		if len(types) == 1 {
			conditions = append(conditions, fmt.Sprintf("mi.type = $%d", argIdx))
			args = append(args, types[0])
			argIdx++
		} else {
			conditions = append(conditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
			args = append(args, types)
			argIdx++
		}
	}
	if prefix := strings.TrimSpace(filters.NamePrefix); prefix != "" {
		condition, arg := sortTitlePrefixCondition(prefix, argIdx)
		conditions = append(conditions, condition)
		args = append(args, arg)
		argIdx++
	}
	if filters.Status != "" {
		conditions = append(conditions, fmt.Sprintf("mi.status = $%d", argIdx))
		args = append(args, filters.Status)
		argIdx++
	}
	if filters.PersonID > 0 {
		conditions = append(conditions, fmt.Sprintf("ip.person_id = $%d", argIdx))
		args = append(args, filters.PersonID)
		argIdx++
	}
	var positiveLibraryConditions []string
	if filters.LibraryID > 0 {
		positiveLibraryConditions = append(positiveLibraryConditions, fmt.Sprintf("mil_scope_in.media_folder_id = $%d", argIdx))
		args = append(args, filters.LibraryID)
		argIdx++
	}
	if filters.ContentIDs != nil {
		if len(filters.ContentIDs) == 0 {
			return nil, true
		}
		conditions = append(conditions, fmt.Sprintf("mi.content_id = ANY($%d)", argIdx))
		args = append(args, filters.ContentIDs)
		argIdx++
	}
	appendBrowseContentSource(filters, &conditions, &args, &argIdx)
	appendCompatBrowsePredicates(filters, &conditions, &args, &argIdx)

	if filters.LibraryIDs != nil {
		if len(filters.LibraryIDs) == 0 {
			return nil, true
		}
		positiveLibraryConditions = append(positiveLibraryConditions, fmt.Sprintf("mil_scope_in.media_folder_id = ANY($%d)", argIdx))
		args = append(args, filters.LibraryIDs)
		argIdx++
	}
	if len(positiveLibraryConditions) > 0 {
		conditions = append(conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM %s mil_scope_in WHERE mil_scope_in.%s = %s AND %s)",
			membershipTable,
			membershipKey,
			libraryContentExpr,
			strings.Join(positiveLibraryConditions, " AND "),
		))
	}

	if isEpisodeCatalogScope(mediaScope) {
		switch {
		case len(positiveLibraryConditions) > 0:
		case len(filters.DisabledLibraryIDs) > 0:
			conditions = append(conditions, fmt.Sprintf(
				"EXISTS (SELECT 1 FROM %s mil_scope_any WHERE mil_scope_any.%s = %s)",
				membershipTable,
				membershipKey,
				libraryContentExpr,
			))
		case filters.historySource:
			// History facets must cover the same removed videos as the page.
			baseRelation = episodeHistoryBaseRelation
		}
		if len(filters.DisabledLibraryIDs) > 0 {
			conditions = append(conditions, fmt.Sprintf(
				"NOT EXISTS (SELECT 1 FROM %s mil_scope_out WHERE mil_scope_out.%s = %s AND mil_scope_out.media_folder_id = ANY($%d))",
				membershipTable,
				membershipKey,
				libraryContentExpr,
				argIdx,
			))
			args = append(args, filters.DisabledLibraryIDs)
			argIdx++
		}
		parentAccess := AccessFilter{DisabledLibraryIDs: filters.DisabledLibraryIDs}
		if filters.LibraryIDs != nil {
			parentAccess.AllowedLibraryIDs = filters.LibraryIDs
		} else if filters.LibraryID > 0 {
			parentAccess.AllowedLibraryIDs = []int{filters.LibraryID}
		}
		appendEpisodeParentLibraryAccessByEpisodeID(libraryContentExpr, parentAccess, &conditions, &args, &argIdx)
		applyEpisodeRelationAccessFilter("mi", AccessFilter{MaturityLimits: filters.MaturityLimits}, &conditions, &args, &argIdx)
	} else {
		// With libraries named, the condition above keeps the item itself to them; a
		// book also needs an edition the viewer may see in one of them.
		read := ItemRead{Listed: true, History: filters.historySource, InLibrary: len(positiveLibraryConditions) > 0, OnePerBook: true, ByKey: filters.namesItems(), Types: types}
		ApplyItemAccess("mi", read, filters.facetViewer(), &conditions, &args, &argIdx)
	}

	items = &facetItems{relation: baseRelation, args: args}
	if !isEpisodeCatalogScope(mediaScope) {
		items.books = newShownBooks(filters.facetViewer(), types, filters.namesItems(), &items.args, &argIdx)
	}
	if filters.PersonID > 0 {
		items.relation += " JOIN " + items.books.credits(true, bookCreditKinds...) + " ip ON ip.content_id = mi.content_id"
	}
	if len(conditions) > 0 {
		items.where = items.books.text("WHERE " + strings.Join(conditions, " AND "))
	}
	return items, false
}

// listDistinctArrayColumn returns sorted distinct non-empty values from an
// array column (genres, studios, networks, countries).
func (r *BrowseRepository) listDistinctArrayColumn(ctx context.Context, column string, filters BrowseFilters) ([]string, error) {
	return listDistinctArrayColumnWithSource(ctx, r.pool, column, filters, "media_items mi", "")
}

func listDistinctArrayColumnWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	column string,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	items, empty := facetItemsOf(filters, baseRelation, mediaScope)
	if empty {
		return []string{}, nil
	}

	query := fmt.Sprintf(`
		SELECT DISTINCT val
		FROM (
			SELECT UNNEST(%s) AS val
			FROM %s
			%s
		) vals
		WHERE val <> ''
		ORDER BY val ASC
		LIMIT %d
	`, items.books.column(column), items.from(), items.where, catalogFacetMaxValues)

	rows, err := pool.Query(ctx, query, database.PlanPerRunArgs(pool, items.args)...)
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", column, err)
	}
	defer rows.Close()

	values := make([]string, 0)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan %s: %w", column, err)
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		values = append(values, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", column, err)
	}

	slices.Sort(values)
	return values, nil
}

// listDistinctScalarColumn returns sorted distinct non-empty values from a
// scalar text column (e.g. content_rating).
func (r *BrowseRepository) listDistinctScalarColumn(ctx context.Context, column string, filters BrowseFilters) ([]string, error) {
	return listDistinctScalarColumnWithSource(ctx, r.pool, column, filters, "media_items mi", "")
}

func listDistinctScalarColumnWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	column string,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	fromClause, whereClause, args, empty := filterWhereClauseForSource(filters, baseRelation, mediaScope)
	if empty {
		return []string{}, nil
	}

	query := fmt.Sprintf(`
		SELECT DISTINCT mi.%s
		FROM %s
		%s
		  AND mi.%s <> ''
		ORDER BY mi.%s ASC
		LIMIT %d
	`, column, fromClause, whereClause, column, column, catalogFacetMaxValues)

	// When there are no WHERE conditions, the extra AND is invalid — prepend WHERE instead.
	if whereClause == "" {
		query = fmt.Sprintf(`
			SELECT DISTINCT mi.%s
			FROM %s
			WHERE mi.%s <> ''
			ORDER BY mi.%s ASC
			LIMIT %d
		`, column, fromClause, column, column, catalogFacetMaxValues)
	}

	rows, err := pool.Query(ctx, query, database.PlanPerRunArgs(pool, args)...)
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", column, err)
	}
	defer rows.Close()

	values := make([]string, 0)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan %s: %w", column, err)
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		values = append(values, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", column, err)
	}

	slices.Sort(values)
	return values, nil
}

// ListGenres returns the distinct genres matching the supplied browse filters.
func (r *BrowseRepository) ListGenres(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctArrayColumn(ctx, "genres", filters)
}

// ListStudios returns the distinct studios matching the supplied browse filters.
func (r *BrowseRepository) ListStudios(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctArrayColumn(ctx, "studios", filters)
}

// ListNetworks returns the distinct networks matching the supplied browse filters.
func (r *BrowseRepository) ListNetworks(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctArrayColumn(ctx, "networks", filters)
}

// ListCountries returns the distinct countries matching the supplied browse filters.
func (r *BrowseRepository) ListCountries(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctArrayColumn(ctx, "countries", filters)
}

// ListContentRatings returns the distinct content ratings matching the supplied browse filters.
func (r *BrowseRepository) ListContentRatings(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctScalarColumn(ctx, "content_rating", filters)
}

func (r *BrowseRepository) ListOriginalLanguages(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return listOriginalLanguages(ctx, r.pool, filters)
}

func (r *BrowseRepository) ListResolutions(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return listResolutionsWithSource(ctx, r.pool, r.technicalFacets, filters, "media_items mi", "")
}

const (
	// technicalFacetCacheTTL bounds how stale a scope's resolution and track
	// language lists can be. Building one reads every present file in the
	// scope, seconds for a library of a million episodes, and a list changes
	// only when a file brings a value no other file in the scope has or
	// takes away its last one. Each node keeps its own lists.
	technicalFacetCacheTTL = 5 * time.Minute
	// technicalFacetCacheBudget caps the values held across all cached
	// lists; one list holds a few dozen.
	technicalFacetCacheBudget = 100_000
	// technicalFacetFillLimit caps how many lists one node builds at once.
	technicalFacetFillLimit = 4
	// technicalFacetLoadTimeout bounds one list build. It matches the API
	// listener's write timeout, so the cache never fails a build that the
	// request itself would have waited for.
	technicalFacetLoadTimeout = 2 * time.Minute
)

// technicalFacetCache holds the resolution, audio language and subtitle
// language lists of catalog scopes; see queryCache. A list weighs its value
// count.
type technicalFacetCache = queryCache[[]string]

func newTechnicalFacetCache() *technicalFacetCache {
	return newQueryCache(technicalFacetCacheTTL, technicalFacetCacheBudget, technicalFacetFillLimit, technicalFacetLoadTimeout,
		func(values []string) int { return len(values) })
}

// cachedTechnicalFacet answers a technical facet query from cache, running
// load on a miss. Each caller gets its own copy of the cached list.
func cachedTechnicalFacet(ctx context.Context, cache *technicalFacetCache, query string, args []any, load func(context.Context) ([]string, error)) ([]string, error) {
	key, ok := queryCacheKey(query, args)
	if !ok {
		return load(ctx)
	}
	values, err := cache.get(ctx, key, load)
	return slices.Clone(values), err
}

func listResolutionsWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *technicalFacetCache,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	fromClause, whereClause, args, earlyEmpty := filterWhereClauseForSource(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return nil, nil
	}
	mediaFileJoin := catalogMediaFileJoinConditionForScope(mediaScope, "mf", "mi")

	// Highest resolution first, ranked as overlays rank a file (4320p, 2160p,
	// 1080p, 720p, 480p); labels that tie or have no rank follow text order.
	// GROUP BY replaces DISTINCT because PostgreSQL only orders a DISTINCT
	// result by expressions in its select list.
	query := fmt.Sprintf(`
		SELECT mf.resolution
		FROM %s
		JOIN media_files mf ON %s
		%s
		  AND mf.missing_since IS NULL
		  AND mf.resolution IS NOT NULL
		  AND BTRIM(mf.resolution) <> ''
		GROUP BY mf.resolution
		ORDER BY %s DESC, mf.resolution ASC
	`, fromClause, mediaFileJoin, browseFilterPrefix(whereClause), overlaySummaryResolutionRankSQL)
	return cachedTechnicalFacet(ctx, cache, query, args, func(ctx context.Context) ([]string, error) {
		return queryDistinctStrings(ctx, pool, query, args)
	})
}

func (r *BrowseRepository) ListAudioLanguages(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return r.listDistinctJSONBLanguageWithFilters(ctx, "audio_tracks", filters)
}

func (r *BrowseRepository) ListSubtitleLanguages(ctx context.Context, filters BrowseFilters) ([]string, error) {
	return listSubtitleLanguagesWithSource(ctx, r.pool, r.technicalFacets, filters, "media_items mi", "")
}

func listSubtitleLanguagesWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *technicalFacetCache,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	fromClause, whereClause, args, earlyEmpty := filterWhereClauseForSource(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return nil, nil
	}
	mediaFileJoin := catalogMediaFileJoinConditionForScope(mediaScope, "mf", "mi")
	fileAccess, args := facetFileAccessSQL(filters, args)

	// Embedded subtitles use the migration 104 generated text[]
	// `subtitle_language_codes`; external subs still need a JSONB unnest
	// because the generated column only covers subtitle_tracks
	// (audit 2026-05-01 §2.5b).
	//
	// Each arm applies its own DISTINCT before the UNION ALL so the merge
	// only sees the handful of distinct language codes per arm. A plain
	// UNION here forces one deduplication pass across every unnested track
	// row — millions of rows on a large catalog.
	query := fmt.Sprintf(`
		SELECT DISTINCT value
		FROM (
			SELECT DISTINCT lang AS value
			FROM %s
			JOIN media_files mf ON %s
			CROSS JOIN LATERAL UNNEST(mf.subtitle_language_codes) AS lang
			%s
			  AND mf.missing_since IS NULL%s

			UNION ALL

			SELECT DISTINCT LOWER(COALESCE(track->>'language', '')) AS value
			FROM %s
			JOIN media_files mf ON %s
			CROSS JOIN LATERAL jsonb_array_elements(COALESCE(mf.external_subtitles, '[]'::jsonb)) AS track
			%s
			  AND mf.missing_since IS NULL%s
		) languages
		WHERE value IS NOT NULL AND value <> ''
		ORDER BY value ASC
		LIMIT %d
	`, fromClause, mediaFileJoin, browseFilterPrefix(whereClause), fileAccess, fromClause, mediaFileJoin, browseFilterPrefix(whereClause), fileAccess, catalogFacetMaxValues)
	return cachedTechnicalFacet(ctx, cache, query, args, func(ctx context.Context) ([]string, error) {
		values, err := queryDistinctStrings(ctx, pool, query, args)
		if err != nil {
			return nil, err
		}
		return canonicalSubtitleFacetValues(values), nil
	})
}

// canonicalSubtitleFacetValues restores canonical BCP 47 casing to facet
// values. Both arms of the facet query lowercase (the generated column through
// canonical_language_code, the external arm explicitly) so that filter
// comparisons are case-insensitive; the API still returns the same spelling
// the items themselves carry, "zh-Hant" rather than "zh-hant". Values the
// canonicalizer cannot parse are returned as stored so a legacy tag never
// vanishes from the facet. Two stored spellings can share one canonical form
// (a not-yet-repaired "eng" beside "en"), so the result is deduplicated and
// re-sorted.
func canonicalSubtitleFacetValues(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if canonical := lang.CanonicalTag(value); canonical != "" {
			value = canonical
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	slices.Sort(out)
	return out
}

func (r *BrowseRepository) listDistinctJSONBLanguageWithFilters(ctx context.Context, column string, filters BrowseFilters) ([]string, error) {
	return listDistinctJSONBLanguageWithSource(ctx, r.pool, r.technicalFacets, column, filters, "media_items mi", "")
}

// listDistinctPeopleByKindWithSource returns distinct people.name values for a
// PersonKind across the scoped result set. Powers the Authors and Narrators
// facets — both share item_people, just keyed by `kind`. The from/where
// clauses from filterWhereClauseForSource gate by library / access / scope,
// so an audiobook-only library or audiobook media_scope drops video-only
// content automatically.
func listDistinctPeopleByKindWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	kind models.PersonKind,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	items, earlyEmpty := facetItemsOf(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return []string{}, nil
	}
	credits := items.books.credits(false, kind)
	args := append(items.args, int(kind))
	kindIdx := len(args)
	query := fmt.Sprintf(`
		SELECT DISTINCT p.name
		FROM %s
		JOIN %s ip ON ip.content_id = mi.content_id AND ip.kind = $%d
		JOIN people p ON p.id = ip.person_id
		%s
		  AND p.name IS NOT NULL
		  AND BTRIM(p.name) <> ''
		ORDER BY p.name ASC
		LIMIT %d
	`, items.from(), credits, kindIdx, browseFilterPrefix(items.where), catalogFacetMaxValues)
	return queryDistinctStrings(ctx, pool, query, args)
}

// listDistinctAudiobookSeriesWithSource returns distinct series_name values
// from the active book series table joined onto the scoped result set. Names are trimmed
// and case-folded for sort so the picker doesn't show duplicates that differ
// only by whitespace or casing; the literal trimmed series_name is still
// returned so existing rules continue to match.
//
// The DISTINCT happens in an inline subquery (rather than directly on the
// outer SELECT) so the outer ORDER BY can apply LOWER(...) without violating
// Postgres' "ORDER BY expressions must appear in select list" rule for
// SELECT DISTINCT.
func listDistinctAudiobookSeriesWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	items, earlyEmpty := facetItemsOf(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return []string{}, nil
	}
	query := fmt.Sprintf(`
		SELECT name FROM (
			SELECT DISTINCT BTRIM(s.series_name) AS name
			FROM %s
			JOIN %s s ON s.content_id = mi.content_id
			%s
			  AND s.series_name IS NOT NULL
			  AND BTRIM(s.series_name) <> ''
		) names
		ORDER BY LOWER(name) ASC
		LIMIT %d
	`, items.from(), items.series(filters, mediaScope), browseFilterPrefix(items.where), catalogFacetMaxValues)
	return queryDistinctStrings(ctx, pool, query, items.args)
}

// searchDistinctPeopleByKindWithSource is the typeahead equivalent of
// listDistinctPeopleByKindWithSource, for facet=author and facet=narrator:
// names whose lowercased form matches the LIKE pattern, ordered by
// LOWER(name), each with its title count. The pattern is lowercased in SQL.
func searchDistinctPeopleByKindWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	kind models.PersonKind,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
	pattern string,
	limit int,
) ([]FacetValue, bool, error) {
	if limit <= 0 {
		return []FacetValue{}, false, nil
	}
	items, empty := facetItemsOf(filters, baseRelation, mediaScope)
	if empty {
		return []FacetValue{}, false, nil
	}
	credits := items.books.credits(false, kind)
	args := append(items.args, int(kind))
	kindIdx := len(args)
	args = append(args, pattern)
	patternIdx := len(args)
	query := fmt.Sprintf(`
		SELECT name, n FROM (
			SELECT p.name AS name, count(DISTINCT mi.content_id) AS n
			FROM %s
			JOIN %s ip ON ip.content_id = mi.content_id AND ip.kind = $%d
			JOIN people p ON p.id = ip.person_id
			%s
			  AND p.name IS NOT NULL
			  AND BTRIM(p.name) <> ''
			  AND LOWER(p.name) LIKE LOWER($%d) ESCAPE '\'
			GROUP BY p.name
		) matches
		ORDER BY LOWER(name), name
		LIMIT %d
	`, items.from(), credits, kindIdx, browseFilterPrefix(items.where), patternIdx, limit+1)
	return searchFacetValues(ctx, pool, query, args, limit)
}

// searchDistinctAudiobookSeriesWithSource is the typeahead equivalent of
// listDistinctAudiobookSeriesWithSource, matching and ordering like
// searchDistinctPeopleByKindWithSource.
func searchDistinctAudiobookSeriesWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
	pattern string,
	limit int,
) ([]FacetValue, bool, error) {
	if limit <= 0 {
		return []FacetValue{}, false, nil
	}
	items, empty := facetItemsOf(filters, baseRelation, mediaScope)
	if empty {
		return []FacetValue{}, false, nil
	}
	series := items.series(filters, mediaScope)
	args := append(items.args, pattern)
	patternIdx := len(args)
	query := fmt.Sprintf(`
		SELECT name, n FROM (
			SELECT BTRIM(s.series_name) AS name, count(DISTINCT mi.content_id) AS n
			FROM %s
			JOIN %s s ON s.content_id = mi.content_id
			%s
			  AND s.series_name IS NOT NULL
			  AND BTRIM(s.series_name) <> ''
			  AND LOWER(BTRIM(s.series_name)) LIKE LOWER($%d) ESCAPE '\'
			GROUP BY 1
		) names
		ORDER BY LOWER(name), name
		LIMIT %d
	`, items.from(), series, browseFilterPrefix(items.where), patternIdx, limit+1)
	return searchFacetValues(ctx, pool, query, args, limit)
}

func listDistinctJSONBLanguageWithSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	cache *technicalFacetCache,
	column string,
	filters BrowseFilters,
	baseRelation string,
	mediaScope string,
) ([]string, error) {
	fromClause, whereClause, args, earlyEmpty := filterWhereClauseForSource(filters, baseRelation, mediaScope)
	if earlyEmpty {
		return nil, nil
	}
	mediaFileJoin := catalogMediaFileJoinConditionForScope(mediaScope, "mf", "mi")
	fileAccess, args := facetFileAccessSQL(filters, args)

	// Migration 104 added STORED text[] generated columns derived from the
	// JSONB tracks. Use them when available so this listing UNNESTs an
	// indexed array instead of parsing JSONB per row
	// (audit 2026-05-01 §2.5b).
	arrayColumn := generatedLanguageColumnFor(column)
	if arrayColumn != "" {
		languagesOf := func(fileJoins string) string {
			return fmt.Sprintf(`
			SELECT DISTINCT lang AS value
			FROM %s
			%s
			CROSS JOIN LATERAL UNNEST(mf.%s) AS lang
			%s
			  AND mf.missing_since IS NULL%s
			  AND lang IS NOT NULL
			  AND lang <> ''`, fromClause, fileJoins, arrayColumn, browseFilterPrefix(whereClause), fileAccess)
		}
		query := languagesOf("JOIN media_files mf ON " + mediaFileJoin)
		if column == "audio_tracks" && filters.returnsBooks(mediaScope) {
			// A book has the languages of its editions' files.
			argIdx := len(args) + 1
			viewer := filters.facetViewer().inFormatOf(splitTypes(filters.Type))
			editions := "(" + editionsSQL(viewer, &args, &argIdx) + ")"
			query += "\n\t\t\tUNION" + languagesOf("JOIN ("+filesOfEditionsSQL(editions, viewer, &args, &argIdx)+
				") mf ON mf.work_content_id = mi.content_id")
		}
		query += fmt.Sprintf(`
			ORDER BY value ASC
			LIMIT %d
		`, catalogFacetMaxValues)
		return cachedTechnicalFacet(ctx, cache, query, args, func(ctx context.Context) ([]string, error) {
			return queryDistinctStrings(ctx, pool, query, args)
		})
	}

	query := fmt.Sprintf(`
		SELECT DISTINCT LOWER(COALESCE(track->>'language', '')) AS value
		FROM %s
		JOIN media_files mf ON %s
		CROSS JOIN LATERAL jsonb_array_elements(COALESCE(mf.%s, '[]'::jsonb)) AS track
		%s
		  AND mf.missing_since IS NULL%s
		  AND COALESCE(track->>'language', '') <> ''
		ORDER BY value ASC
		LIMIT %d
	`, fromClause, mediaFileJoin, column, browseFilterPrefix(whereClause), fileAccess, catalogFacetMaxValues)
	return cachedTechnicalFacet(ctx, cache, query, args, func(ctx context.Context) ([]string, error) {
		return queryDistinctStrings(ctx, pool, query, args)
	})
}

// generatedLanguageColumnFor returns the migration-104 STORED text[] column
// that mirrors the given JSONB tracks column, or "" if none exists.
func generatedLanguageColumnFor(jsonbColumn string) string {
	switch jsonbColumn {
	case "audio_tracks":
		return "audio_language_codes"
	case "subtitle_tracks":
		return "subtitle_language_codes"
	default:
		return ""
	}
}

func browseFilterPrefix(whereClause string) string {
	if whereClause == "" {
		return "WHERE TRUE"
	}
	return whereClause
}

func queryDistinctStrings(ctx context.Context, pool *pgxpool.Pool, query string, args []any) ([]string, error) {
	rows, err := pool.Query(ctx, query, database.PlanPerRunArgs(pool, args)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	values := make([]string, 0)
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		if strings.TrimSpace(value) == "" {
			continue
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// browseItemColumns returns the item columns prefixed with the given alias.
// Keywords are left out: no browse caller reads them, and cards carry none.
// Localizing a card compares its target language with the language columns.
func browseItemColumns(alias string) string {
	cols := []string{
		"content_id", "type", "title", "sort_title", "original_title", "year", "genres",
		"content_rating", "runtime", "overview", "tagline",
		"default_metadata_language", childColumnOverviewLanguage, columnTaglineLanguage,
		"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
		"imdb_id", "tmdb_id", "tvdb_id",
		"poster_path", "poster_thumbhash", "backdrop_path", "backdrop_thumbhash", "logo_path",
		bannerPathColumn, thumbPathColumn, clearArtPathColumn, discPathColumn,
		"metadata_s3_path", "metadata_etag", "season_count",
		columnStudios, columnNetworks, columnCountries, columnOriginalLanguage, releaseDateTextColumn, columnFirstAirDate, columnLastAirDate,
		"show_status",
		episodeLabelsColumn,
		"matched_at", "episode_metadata_incomplete", "episode_metadata_last_checked_at", "locked_fields", "status", "created_at", "updated_at",
		advisoryAgeColumn, advisorySourceColumn,
	}
	prefixed := make([]string, len(cols))
	for i, col := range cols {
		if col == columnLastAirDate {
			prefixed[i] = effectiveLastAirDateExpr(alias)
			continue
		}
		if col == advisorySourceColumn {
			// Nullable in the table but a plain string on MediaItem, so it is
			// coalesced here the way item_repo coalesces its nullable string
			// columns. browseGroupByColumns groups by the bare column, which
			// this expression depends on and nothing else.
			prefixed[i] = "COALESCE(" + alias + "." + advisorySourceColumn + ", '') AS " + advisorySourceColumn
			continue
		}
		prefixed[i] = alias + "." + col
	}
	return strings.Join(prefixed, ", ")
}

// mangaCountColumns returns two index-backed correlated subqueries feeding the
// "X Volumes · X Chapters" poster chip: distinct volume tokens (many chapter
// rows can share one volume) and loose chapter rows without a volume token.
// Only manga rows need these lookups. The scan path already nils the counts
// for other types; the CASE avoids doing that discarded work in mixed scopes.
// The subqueries depend on alias.content_id (the media_items PK, which leads
// browseGroupByColumns), so they remain valid under the dedup GROUP BY without
// being listed there.
func mangaCountColumns(alias string) string {
	return "CASE WHEN " + alias + ".type = 'manga' THEN (SELECT count(*) FROM manga_chapters mc WHERE mc.series_content_id = " + alias + ".content_id AND (mc.volume IS NULL OR mc.volume = '')) END AS manga_chapter_count, " +
		"CASE WHEN " + alias + ".type = 'manga' THEN (SELECT count(DISTINCT mc.volume) FROM manga_chapters mc WHERE mc.series_content_id = " + alias + ".content_id AND mc.volume IS NOT NULL AND mc.volume <> '') END AS manga_volume_count"
}

// nullMangaCountColumns substitutes NULL placeholders for the manga count
// subqueries when the browse scope cannot contain manga series. Column names
// and order match mangaCountColumns so the scan path is unchanged.
func nullMangaCountColumns() string {
	return "NULL::bigint AS manga_chapter_count, NULL::bigint AS manga_volume_count"
}

// browseScopeMayContainManga reports whether a browse with these filters could
// return type='manga' rows. An empty type filter (all types) or one that
// includes "manga" keeps the counts; any other explicit type filter rules
// manga out, letting the caller skip the count subqueries.
func browseScopeMayContainManga(filters BrowseFilters) bool {
	if filters.Type == "" {
		return true
	}
	for _, t := range strings.Split(filters.Type, ",") {
		if strings.TrimSpace(t) == "manga" {
			return true
		}
	}
	return false
}

// MangaChapterExclusionWhere returns a WHERE predicate that hides manga CHAPTER
// items (type='ebook' rows linked into a type='manga' series via the
// manga_chapters table) from catalog listing surfaces — browse, section
// resolution, and search. Chapters are internal sub-units of a manga series and
// must never appear as standalone catalog items; only the series should.
//
// It is index-backed: manga_chapters.chapter_content_id is the table's primary
// key, so the anti-join is a cheap unique-index probe. The predicate is global
// and harmless for every other row: regular ebooks have no manga_chapters link,
// and non-ebook types never match either, so they all pass. It is redundant
// (but harmless) for type='manga' browse scopes, whose series rows are linked
// via series_content_id, not chapter_content_id.
//
// By-id fetch paths that legitimately resolve chapters — the ebook reader,
// continue-reading (ebook_reader_progress / watch-progress), and the series
// detail chapter list (mangaChaptersQuery) — use separate queries and must NOT
// call this.
func MangaChapterExclusionWhere(alias string) string {
	return "NOT EXISTS (SELECT 1 FROM manga_chapters mc WHERE mc.chapter_content_id = " + alias + ".content_id)"
}

// LinkedEditionExclusionWhere returns a WHERE predicate that hides an
// audiobook or ebook linked to a book (type='book') in book_editions, which
// lists show in its place. An edition not linked yet passes, so while the
// upgrade links an existing library every book appears exactly once. Reads that
// address an edition by its ID, and Audiobookshelf's, must not call it.
//
// It probes the primary key of book_editions, like MangaChapterExclusionWhere,
// and a movie or series has no row there.
func LinkedEditionExclusionWhere(alias string) string {
	return "NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.edition_content_id = " + alias + ".content_id)"
}

// browseGroupByColumns returns the columns needed for GROUP BY when joining
// with the junction table.
func browseGroupByColumns(alias string) string {
	cols := []string{
		"content_id", "type", "title", "sort_title", "original_title", "year", "genres",
		"content_rating", "runtime", "overview", "tagline",
		"default_metadata_language", childColumnOverviewLanguage, columnTaglineLanguage,
		"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
		"imdb_id", "tmdb_id", "tvdb_id",
		"poster_path", "poster_thumbhash", "backdrop_path", "backdrop_thumbhash", "logo_path",
		bannerPathColumn, thumbPathColumn, clearArtPathColumn, discPathColumn,
		"metadata_s3_path", "metadata_etag", "season_count",
		columnStudios, columnNetworks, columnCountries, columnOriginalLanguage, releaseDateTextColumn, columnFirstAirDate, columnLastAirDate,
		"show_status",
		episodeLabelsColumn,
		"matched_at", "episode_metadata_incomplete", "episode_metadata_last_checked_at", "locked_fields", "status", "created_at", "updated_at",
		advisoryAgeColumn, advisorySourceColumn,
	}
	prefixed := make([]string, len(cols))
	for i, col := range cols {
		prefixed[i] = alias + "." + col
	}
	return strings.Join(prefixed, ", ")
}

// likePrefixPattern returns prefix lowercased and LIKE-escaped (%, _, \) with
// a trailing % so it forms a prefix-anchored LIKE pattern. Thin wrapper over
// escapePrefixForLike so any future special-character fix applies to both
// the browse path and the query_executor preview path.
func likePrefixPattern(prefix string) string {
	return escapePrefixForLike(prefix) + "%"
}

// sortTitlePrefixCondition matches a name_prefix (alphabetical jump) against
// sortTitleKeyExpr, the key title sorting orders by, which falls back to title
// when sort_title is empty. Matching the raw title too would list "The Hobbit"
// (sort_title "Hobbit, The") under both T and H.
func sortTitlePrefixCondition(prefix string, argIdx int) (string, any) {
	return namePrefixCondition(sortTitleKeyExpr, prefix, argIdx)
}

// scanBrowseItems scans rows returned by the browse query, which include an
// extra added_at column appended after the standard item columns.
func scanBrowseItems(rows pgx.Rows) ([]*models.MediaItem, error) {
	var items []*models.MediaItem
	for rows.Next() {
		var item models.MediaItem
		err := rows.Scan(
			&item.ContentID,
			&item.Type,
			&item.Title,
			&item.SortTitle,
			&item.OriginalTitle,
			&item.Year,
			&item.Genres,
			&item.ContentRating,
			&item.Runtime,
			&item.Overview,
			&item.Tagline,
			&item.DefaultMetadataLanguage,
			&item.OverviewLanguage,
			&item.TaglineLanguage,
			&item.RatingIMDB,
			&item.RatingTMDB,
			&item.RatingRTCritic,
			&item.RatingRTAudience,
			&item.ImdbID,
			&item.TmdbID,
			&item.TvdbID,
			&item.PosterPath,
			&item.PosterThumbhash,
			&item.BackdropPath,
			&item.BackdropThumbhash,
			&item.LogoPath,
			&item.BannerPath,
			&item.ThumbPath,
			&item.ClearArtPath,
			&item.DiscPath,
			&item.MetadataS3Path,
			&item.MetadataEtag,
			&item.SeasonCount,
			&item.Studios,
			&item.Networks,
			&item.Countries,
			&item.OriginalLanguage,
			&item.ReleaseDate,
			&item.FirstAirDate,
			&item.LastAirDate,
			&item.ShowStatus,
			&item.EpisodeLabels,
			&item.MatchedAt,
			&item.EpisodeMetadataIncomplete,
			&item.EpisodeMetadataLastCheckedAt,
			&item.LockedFields,
			&item.Status,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.AdvisoryAge,
			&item.AdvisorySource,
			&item.MangaChapterCount,
			&item.MangaVolumeCount,
			&item.AddedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning browse item row: %w", err)
		}
		// The manga count subqueries return 0 for non-manga rows; drop them so
		// only manga cards carry the counts (movies/series stay clean).
		if item.Type != "manga" {
			item.MangaChapterCount = nil
			item.MangaVolumeCount = nil
		}
		items = append(items, &item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating browse item rows: %w", err)
	}
	return items, nil
}

// buildOrderBy constructs the ORDER BY clause from sort and order parameters.
func buildOrderBy(sort, order string) string {
	clause, _ := buildOrderByPlan(sort, order, nil, 0, false, false)
	return clause
}

func buildOrderByPlan(sort, order string, snapshot *time.Time, argIdx int, singleLibraryNoDedup bool, movieOnly bool) (string, []any) {
	direction := "DESC"
	if strings.EqualFold(order, "asc") {
		direction = "ASC"
	}

	nullsClause := ""
	if direction == "DESC" {
		nullsClause = " NULLS LAST"
	}

	// Every case includes mi.content_id as a final tiebreaker so that
	// OFFSET-based pagination is deterministic when many rows share the
	// same sort value (e.g. same IMDB rating or NULL).
	switch sort {
	case "random":
		if snapshot != nil && argIdx > 0 {
			return fmt.Sprintf("ORDER BY md5(mi.content_id || $%d::text) ASC, mi.content_id ASC", argIdx), []any{snapshot.UTC().Format(time.RFC3339Nano)}
		}
		return "ORDER BY RANDOM()", nil
	case "release_date":
		if movieOnly {
			return fmt.Sprintf("ORDER BY mi.release_date %s%s, mi.content_id ASC", direction, nullsClause), nil
		}
		return fmt.Sprintf(
			"ORDER BY %s %s%s, mi.content_id ASC",
			premiereDateKeyExpr,
			direction,
			nullsClause,
		), nil
	case "last_air_date":
		return fmt.Sprintf(
			"ORDER BY %s %s%s, mi.content_id ASC",
			latestAvailableAirDateSortExpr("mi"),
			direction,
			nullsClause,
		), nil
	case "latest_episode_added":
		// Latest Episodes (issue #202): denormalized newest-episode-file
		// arrival; NULLS LAST so movies and episode-less series trail.
		return fmt.Sprintf(
			"ORDER BY mi.latest_episode_added_at %s NULLS LAST, mi.content_id ASC",
			direction,
		), nil
	case "rating_imdb":
		return fmt.Sprintf("ORDER BY mi.rating_imdb %s%s, mi.content_id ASC", direction, nullsClause), nil
	case "rating_tmdb":
		return fmt.Sprintf("ORDER BY mi.rating_tmdb %s%s, mi.content_id ASC", direction, nullsClause), nil
	case BrowseSortRatingRTCritic:
		return fmt.Sprintf("ORDER BY mi.rating_rt_critic %s%s, mi.content_id ASC", direction, nullsClause), nil
	case "year":
		return fmt.Sprintf("ORDER BY mi.year %s, mi.content_id ASC", direction), nil
	case "title", "sort_title":
		return fmt.Sprintf(
			"ORDER BY LOWER(COALESCE(NULLIF(BTRIM(mi.sort_title), ''), mi.title)) %s, LOWER(mi.title) %s, mi.content_id ASC",
			direction,
			direction,
		), nil
	case browseSortRecentlyAdded:
		// Without GROUP BY (single-library filter), reference mil.first_seen_at
		// directly so the planner can drive the order from
		// idx_item_libraries_folder_seen_content instead of materializing
		// every library row to aggregate.
		if singleLibraryNoDedup {
			return fmt.Sprintf("ORDER BY mil.first_seen_at %s, mi.content_id ASC", direction), nil
		}
		return fmt.Sprintf("ORDER BY MIN(mil.first_seen_at) %s, mi.content_id ASC", direction), nil
	case "created_at":
		return fmt.Sprintf("ORDER BY mi.created_at %s, mi.content_id ASC", direction), nil
	default:
		return fmt.Sprintf("ORDER BY mi.created_at %s, mi.content_id ASC", direction), nil
	}
}

func browseFiltersAreMovieOnly(filters BrowseFilters) bool {
	types := splitTypes(filters.Type)
	return len(types) == 1 && types[0] == "movie"
}

// ParseContentRatings splits a comma-separated content rating string into
// a slice. Empty input returns nil.
func ParseContentRatings(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	ratings := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			ratings = append(ratings, trimmed)
		}
	}
	if len(ratings) == 0 {
		return nil
	}
	return ratings
}

// ParseIntParam parses a string as int, returning 0 if empty or invalid.
func ParseIntParam(s string) int {
	if s == "" {
		return 0
	}
	v, _ := strconv.Atoi(s)
	return v
}

// ParseInt64Param parses a string to int64, returning 0 if empty or invalid.
func ParseInt64Param(s string) int64 {
	if s == "" {
		return 0
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

// splitTypes splits a comma-separated type string into trimmed, non-empty parts.
func splitTypes(s string) []string {
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			result = append(result, t)
		}
	}
	return result
}

// sortTitleKeyExpr is the sort_title order key (see the sort_title ORDER BY).
const sortTitleKeyExpr = "LOWER(COALESCE(NULLIF(BTRIM(mi.sort_title), ''), mi.title))"

// premiereDateKeyExpr is the release_date order key; first_air_date is text, so
// both sides compare as ISO dates.
var premiereDateKeyExpr = ReleaseDateSortSQL("mi")

func appendCompatBrowsePredicates(filters BrowseFilters, conditions *[]string, args *[]any, argIdx *int) {
	add := func(sql string, value any) {
		*conditions = append(*conditions, fmt.Sprintf(sql, *argIdx))
		*args = append(*args, value)
		*argIdx++
	}
	if len(filters.Genres) > 0 {
		add("mi.genres && $%d::text[]", filters.Genres)
	}
	if len(filters.Years) > 0 {
		add("mi.year = ANY($%d::int[])", filters.Years)
	}
	if filters.SearchTerm != "" {
		add("mi.title ILIKE $%d ESCAPE '\\'", "%"+strings.TrimSuffix(likePrefixPattern(filters.SearchTerm), "%")+"%")
	}
	if value := strings.TrimSpace(filters.NameLessThan); value != "" {
		add(sortTitleKeyExpr+" < LOWER($%d)", value)
	}
	if value := strings.TrimSpace(filters.NameStartsWithOrGreater); value != "" {
		add(sortTitleKeyExpr+" >= LOWER($%d)", value)
	}
	if len(filters.ExcludeContentIDs) > 0 {
		// A subquery is hashed under a generic plan too. <> ALL($n) is not, and
		// a long list, such as a profile's favorites, then takes seconds.
		add("mi.content_id NOT IN (SELECT unnest($%d::text[]))", filters.ExcludeContentIDs)
	}
	if len(filters.Studios) > 0 {
		add("mi.studios && $%d::text[]", filters.Studios)
	}
	if len(filters.OfficialRatings) > 0 {
		add("mi.content_rating = ANY($%d::text[])", filters.OfficialRatings)
	}
	if filters.MinCommunityRating > 0 {
		add("mi.rating_imdb >= $%d", filters.MinCommunityRating)
	}
	if filters.MinCriticRating > 0 {
		// The score is a whole percentage; compare as float so a fractional
		// minimum (Jellyfin sends a double) binds.
		add("mi.rating_rt_critic >= $%d::float8", filters.MinCriticRating)
	}
	if filters.MinPremiereDate != "" {
		add(premiereDateKeyExpr+" >= $%d", filters.MinPremiereDate)
	}
	if filters.MaxPremiereDate != "" {
		add(premiereDateKeyExpr+" <= $%d", filters.MaxPremiereDate)
	}
	audioCodes := languageFilterCodes(filters.AudioLanguages)
	subtitleCodes := languageFilterCodes(filters.SubtitleLanguages)
	if len(audioCodes) > 0 || len(subtitleCodes) > 0 {
		bind := func(value any) int {
			*args = append(*args, value)
			*argIdx++
			return *argIdx - 1
		}
		// Only files the viewer may play count, matching the versions the
		// detail path lists.
		fileScope := playableFileExists
		for _, condition := range mediaFileAccessConditions("mf", compatMediaFileAccess(filters), bind) {
			fileScope += " AND " + condition
		}
		mediaFileJoin := catalogMediaFileJoinConditionForScope(filters.Type, "mf", "mi")
		if len(audioCodes) > 0 {
			*conditions = append(*conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM media_files mf WHERE %s AND %s AND mf.audio_language_codes && $%d::text[])`, mediaFileJoin, fileScope, bind(audioCodes)))
		}
		if len(subtitleCodes) > 0 {
			*conditions = append(*conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM media_files mf WHERE %s AND %s AND (mf.subtitle_language_codes && $%[3]d::text[] OR EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(mf.external_subtitles, '[]'::jsonb)) AS track WHERE LOWER(COALESCE(track->>'language', '')) = ANY($%[3]d::text[]))))`, mediaFileJoin, fileScope, bind(subtitleCodes)))
		}
	}
	if !filters.IsFavorite && filters.IsPlayed == nil && !filters.IsResumable {
		return
	}
	if filters.UserID <= 0 || filters.ProfileID == "" {
		*conditions = append(*conditions, "FALSE")
		return
	}
	userArg, profileArg := *argIdx, *argIdx+1
	if filters.IsFavorite || filters.IsResumable {
		*args = append(*args, filters.UserID, filters.ProfileID)
		*argIdx += 2
	}
	if filters.IsFavorite {
		*conditions = append(*conditions, fmt.Sprintf("EXISTS (SELECT 1 FROM user_favorites uf WHERE uf.user_id = $%d AND uf.profile_id = $%d AND uf.media_item_id = mi.content_id)", userArg, profileArg))
	}
	if filters.IsPlayed != nil {
		builder := NewQueryBuilder("mi").WithUserScope(filters.UserID, filters.ProfileID)
		builder.argIdx = *argIdx
		builder.mediaScope = filters.Type
		predicate := builder.userStateCompletionClause()
		*args = append(*args, builder.args...)
		*argIdx = builder.argIdx
		if !*filters.IsPlayed {
			predicate = "NOT (" + predicate + ")"
		}
		*conditions = append(*conditions, predicate)
	}
	if filters.IsResumable {
		*conditions = append(*conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM user_watch_progress uwp WHERE uwp.user_id = $%d AND uwp.profile_id = $%d AND uwp.media_item_id = mi.content_id AND uwp.position_seconds > 0 AND NOT uwp.completed AND NOT EXISTS (SELECT 1 FROM user_history_hidden_items hhi WHERE hhi.user_id = uwp.user_id AND hhi.profile_id = uwp.profile_id AND hhi.media_item_id = uwp.media_item_id AND uwp.updated_at <= hhi.hidden_before))`, userArg, profileArg))
	}
}

// compatMediaFileAccess is the file-level part of the viewer's access carried
// on BrowseFilters.
func compatMediaFileAccess(filters BrowseFilters) AccessFilter {
	return AccessFilter{
		AllowedLibraryIDs:  filters.LibraryIDs,
		DisabledLibraryIDs: filters.DisabledLibraryIDs,
		MaxPlaybackQuality: filters.MaxPlaybackQuality,
	}
}

// facetFileAccessSQL returns " AND ..." conditions restricting a facet
// query's media_files alias mf to files the viewer may play, or "" when the
// filters do not ask for it. Placeholders continue after args.
func facetFileAccessSQL(filters BrowseFilters, args []any) (string, []any) {
	if !filters.ScopeFacetFilesToAccess {
		return "", args
	}
	conditions, args := MediaFileAccessSQL("mf", compatMediaFileAccess(filters), args)
	if len(conditions) == 0 {
		return "", args
	}
	return " AND " + strings.Join(conditions, " AND "), args
}

// languageFilterCodes lowercases requested track languages into the stored
// form of media_files.audio_language_codes / subtitle_language_codes. Both the
// canonical tag ("eng" -> "en") and the raw code are kept, because the stored
// columns canonicalize only a fixed ISO 639-2 table and keep other codes as
// written.
func languageFilterCodes(values []string) []string {
	out := make([]string, 0, len(values)*2)
	seen := make(map[string]struct{}, len(values)*2)
	addCode := func(code string) {
		code = strings.ToLower(strings.TrimSpace(code))
		if code == "" {
			return
		}
		if _, dup := seen[code]; dup {
			return
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	// External subtitle tags keep the spelling of their filename ("spa",
	// "ger"), while facets offer the canonical code, so match every alias.
	for _, value := range values {
		for _, alias := range lang.CodeAliases(value) {
			addCode(alias)
		}
		addCode(value)
	}
	return out
}

// ListYears returns release years from the same viewer-scoped facet relation.
func (r *BrowseRepository) ListYears(ctx context.Context, filters BrowseFilters) ([]int, error) {
	items, empty := facetItemsOf(filters, "media_items mi", "")
	if empty {
		return []int{}, nil
	}
	query := "SELECT DISTINCT mi.year FROM " + items.from() + " " + andWhere(items.where, "mi.year > 0") + " ORDER BY mi.year DESC"
	if items.books != nil {
		// Tested last: the planner takes it to leave few books.
		year := items.books.column("year")
		query = "SELECT year FROM (SELECT DISTINCT " + year + " AS year FROM " + items.from() + " " + items.where + " OFFSET 0) years WHERE year > 0 ORDER BY year DESC"
	}
	rows, err := r.pool.Query(ctx, query+fmt.Sprintf(" LIMIT %d", catalogFacetMaxValues), database.PlanPerRunArgs(r.pool, items.args)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	years := []int{}
	for rows.Next() {
		var year int
		if err := rows.Scan(&year); err != nil {
			return nil, err
		}
		years = append(years, year)
	}
	return years, rows.Err()
}

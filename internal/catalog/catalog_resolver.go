package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var ErrInvalidCatalogRequest = errors.New("invalid catalog request")
var ErrCatalogSourceNotFound = errors.New("catalog source not found")

type CatalogResult struct {
	ResultWindowLimit int
	SessionExpiresAt  *time.Time
	CursorScope       *QueryCursor
	Items             []*models.MediaItem
	Total             int
	HasMore           bool
	TotalExact        bool
	SnapshotAt        time.Time // pagination fence timestamp
	Next              *QueryCursor
	// SectionCardProgress is set when browsing a Continue Watching or Next Up
	// row, by content ID.
	SectionCardProgress map[string]SectionCardProgress
	// Provider, Mode, SemanticUsed, FallbackReason and IndexPendingEvents are
	// per-query search diagnostics. They are only populated on the direct-search
	// path (where a CatalogSearchProvider actually ran); browse / preview /
	// grouped paths leave them zero-valued so the handler omits
	// search_diagnostics.
	Provider           string
	Mode               string
	SemanticUsed       bool
	FallbackReason     string
	IndexPendingEvents int
	// EffectiveSort is the order collection and personal-list sources actually
	// resolved in after applying the request's own sort and any saved/default
	// sort precedence. An empty Field means source order. Clients use it to show
	// which sort is active when the request carried none.
	EffectiveSort QuerySort
	// EffectiveSortResolved distinguishes source order from an unresolved sort.
	EffectiveSortResolved bool
}

type CatalogFiltersResult struct {
	Genres            []string
	Studios           []string
	Networks          []string
	Countries         []string
	OriginalLanguages []string
	ContentRatings    []string
	Resolutions       []string
	AudioLanguages    []string
	SubtitleLanguages []string
	// Authors, Narrators and Series are book-native facets. Authors and
	// Narrators use item_people; Series uses the active book series table.
	// Video-only scopes return these empty.
	Authors   []string
	Narrators []string
	Series    []string
}

type CatalogFilterOptions struct {
	IncludeTechnical bool
}

// facetFetcher is the seam used by ListFiltersWithOptions to load each facet
// (genres, studios, networks, …). The production implementation queries the
// pgx pool; tests substitute a stub that records concurrent invocations.
type facetFetcher interface {
	DistinctArrayColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	DistinctScalarColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	Resolutions(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	JSONBLanguages(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	SubtitleLanguages(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	// PeopleByKind returns distinct people names for the given PersonKind
	// across the scoped result set. Used for Authors / Narrators facets.
	PeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	// AudiobookSeries returns distinct series_name values from the active
	// book series table joined onto the scoped result set.
	AudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error)
	// SearchColumnValues answers a typeahead over an array-column facet
	// (genres, studios, networks, countries) or a scalar one
	// (content_rating, original_language). See facetSearchMode for how
	// values match and order; hasMore is true when more values matched
	// than the search limit.
	SearchColumnValues(ctx context.Context, column facetColumn, filters BrowseFilters, baseRelation string, mediaScope string, search facetSearch) ([]FacetValue, bool, error)
	// SearchPeopleByKind is the typeahead equivalent of PeopleByKind:
	// names whose lowercased form matches the LIKE pattern, A-Z.
	SearchPeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string, pattern string, limit int) ([]FacetValue, bool, error)
	// SearchAudiobookSeries is the typeahead equivalent of AudiobookSeries,
	// matching like SearchPeopleByKind.
	SearchAudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string, pattern string, limit int) ([]FacetValue, bool, error)
}

// pgxFacetFetcher is the production facetFetcher. It dispatches each method to
// the existing package-level helpers using the supplied pool. values caches
// column facet value lists for typeahead and technical the resolution and
// track language lists; a nil cache disables caching.
type pgxFacetFetcher struct {
	pool      *pgxpool.Pool
	values    *facetValueCache
	technical *technicalFacetCache
}

func (f *pgxFacetFetcher) DistinctArrayColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listDistinctArrayColumnWithSource(ctx, f.pool, column, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) DistinctScalarColumn(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listDistinctScalarColumnWithSource(ctx, f.pool, column, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) Resolutions(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listResolutionsWithSource(ctx, f.pool, f.technical, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) JSONBLanguages(ctx context.Context, column string, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listDistinctJSONBLanguageWithSource(ctx, f.pool, f.technical, column, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) SubtitleLanguages(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listSubtitleLanguagesWithSource(ctx, f.pool, f.technical, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) PeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listDistinctPeopleByKindWithSource(ctx, f.pool, kind, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) AudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string) ([]string, error) {
	return listDistinctAudiobookSeriesWithSource(ctx, f.pool, filters, baseRelation, mediaScope)
}

func (f *pgxFacetFetcher) SearchColumnValues(ctx context.Context, column facetColumn, filters BrowseFilters, baseRelation string, mediaScope string, search facetSearch) ([]FacetValue, bool, error) {
	return searchColumnFacet(ctx, f.pool, f.values, column, filters, baseRelation, mediaScope, search)
}

func (f *pgxFacetFetcher) SearchPeopleByKind(ctx context.Context, kind models.PersonKind, filters BrowseFilters, baseRelation string, mediaScope string, pattern string, limit int) ([]FacetValue, bool, error) {
	return searchDistinctPeopleByKindWithSource(ctx, f.pool, kind, filters, baseRelation, mediaScope, pattern, limit)
}

func (f *pgxFacetFetcher) SearchAudiobookSeries(ctx context.Context, filters BrowseFilters, baseRelation string, mediaScope string, pattern string, limit int) ([]FacetValue, bool, error) {
	return searchDistinctAudiobookSeriesWithSource(ctx, f.pool, filters, baseRelation, mediaScope, pattern, limit)
}

// previewExecutor is the seam consumed by previewQuerySource so tests can
// substitute a stub that records call counts without touching the database.
// The production implementation is *QueryExecutor.
type previewExecutor interface {
	PreviewPage(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, offset int, includeTotal bool) ([]*models.MediaItem, int, bool, error)
}

type CatalogResolver struct {
	browseRepo      *BrowseRepository
	itemRepo        *ItemRepository
	episodeRepo     *EpisodeRepository
	searchProvider  CatalogSearchProvider
	storeProvider   userstore.UserStoreProvider
	sectionResolver SectionResolver
	facets          facetFetcher
	// previewExecutorForScope, when non-nil, is used by previewQuerySource
	// instead of the default queryExecutorForScope. Tests inject a stub here
	// to observe how many times the executor is asked for a result page.
	previewExecutorForScope func(scope string, snapshot *time.Time) previewExecutor
	watchlistPromoter       WatchlistPromoter
	// collectionOwners limits another profile's shared personal collection
	// to its owner's access. Without it such a collection cannot be read.
	collectionOwners PersonalCollectionAccess
	// seekAnchors serves window jumps into a browse snapshot; see
	// seekAnchorCache.
	seekAnchors *seekAnchorCache
	// letterIndexes serves the A-Z bar; see letterIndexCache.
	letterIndexes *letterIndexCache
	// ratingPolicy tells which optional ratings clients are shown, so a saved,
	// default or own sort by a hidden one is skipped. Nil shows only IMDb and TMDB.
	ratingPolicy *ratingsources.Policy
}

// WatchlistPromoter moves a profile's watchlist entries for titles the
// library does not have yet onto the library watchlist once it has them, so a
// watchlist read shows arrivals. *watchlist.Titles implements it; a failure
// is its to log, and the read goes on.
type WatchlistPromoter interface {
	PromoteWatchlist(ctx context.Context, access AccessFilter)
}

// WithWatchlistPromoter makes watchlist-source reads promote first.
func (r *CatalogResolver) WithWatchlistPromoter(p WatchlistPromoter) *CatalogResolver {
	if r == nil {
		return nil
	}
	r.watchlistPromoter = p
	return r
}

func NewCatalogResolver(browseRepo *BrowseRepository, itemRepo *ItemRepository) *CatalogResolver {
	r := &CatalogResolver{
		browseRepo:     browseRepo,
		itemRepo:       itemRepo,
		searchProvider: NewPostgresSearchProvider(itemRepo),
		seekAnchors:    newSeekAnchorCache(),
		letterIndexes:  newLetterIndexCache(),
	}
	if browseRepo != nil {
		r.facets = browseRepo.facetFetcher()
	}
	return r
}

func (r *CatalogResolver) WithUserStoreProvider(provider userstore.UserStoreProvider) *CatalogResolver {
	if r == nil {
		return nil
	}
	r.storeProvider = provider
	return r
}

// SectionDefinition is a row after the acting profile's overrides are applied.
type SectionDefinition struct {
	SectionType string
	Title       string
	ItemLimit   int
	Config      json.RawMessage
	// FetchItems answers a row the catalog cannot express as a query
	// (recommendations, trending, Continue Watching, ...) by building the
	// row itself with up to limit items. The list starts with the items the
	// row shows and is already scoped to the acting profile. Nil when the
	// resolver cannot build rows.
	FetchItems func(ctx context.Context, limit int) (SectionRowItems, error)
}

// SectionRowItems is a row-backed section as its fetcher built it.
type SectionRowItems struct {
	Items []*models.MediaItem
	// Progress is set on Continue Watching and Next Up rows, by content ID.
	Progress map[string]SectionCardProgress
}

// SectionCardProgress is what a client needs to remove a card from its
// Continue Watching or Next Up row.
type SectionCardProgress struct {
	ProgressUpdatedAt *string
	ItemSource        string
}

// SectionResolver shares the page's visibility and configuration with catalog
// paging, including rows that exist only in the profile's settings.
type SectionResolver interface {
	ResolveCatalogSection(context.Context, CatalogRequest) (SectionDefinition, error)
}

// SectionBrowseItemCap is the most items Explore all lists for a row-backed
// section. Those rows are built whole on every page request, and several of
// their engines stop well short of it anyway (recommendations at 60).
const SectionBrowseItemCap = 200

func (r *CatalogResolver) WithSectionResolver(resolver SectionResolver) *CatalogResolver {
	if r != nil {
		r.sectionResolver = resolver
	}
	return r
}

// WithPersonalCollectionAccess installs the owner access user_collection
// reads apply to another profile's shared collection.
func (r *CatalogResolver) WithPersonalCollectionAccess(owners PersonalCollectionAccess) *CatalogResolver {
	if r == nil {
		return nil
	}
	r.collectionOwners = owners
	return r
}

// userCollectionAccess is the filter a user_collection read of collection
// uses: the viewer's, limited to the owner's access when another profile
// owns it.
func (r *CatalogResolver) userCollectionAccess(ctx context.Context, viewer AccessFilter, collection *userstore.Collection) (AccessFilter, error) {
	return PersonalCollectionFilter(ctx, r.collectionOwners, viewer, viewer.UserID, viewer.ProfileID, collection.CreatorProfileID)
}

func (r *CatalogResolver) WithEpisodeRepository(repo *EpisodeRepository) *CatalogResolver {
	if r == nil {
		return nil
	}
	r.episodeRepo = repo
	return r
}

func (r *CatalogResolver) WithSearchProvider(provider CatalogSearchProvider) *CatalogResolver {
	if r == nil {
		return nil
	}
	if provider != nil {
		r.searchProvider = provider
	}
	return r
}

func (r *CatalogResolver) queryExecutorForScope(scope string, snapshot *time.Time) *QueryExecutor {
	return newScopeQueryExecutor(r.itemRepo.pool, scope, snapshot)
}

// newScopeQueryExecutor returns an executor over scope's base relation:
// media_items, or the episode catalog for the episode scope.
func newScopeQueryExecutor(pool *pgxpool.Pool, scope string, snapshot *time.Time) *QueryExecutor {
	return &QueryExecutor{
		Pool:            pool,
		Scope:           scope,
		BaseRelationSQL: catalogBaseRelationForScope(scope),
		SnapshotAt:      snapshot,
	}
}

func (r *CatalogResolver) Resolve(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if r == nil || r.browseRepo == nil || r.itemRepo == nil {
		return nil, fmt.Errorf("catalog resolver requires browse and item repositories")
	}
	switch req.Source {
	case CatalogSourceQuery:
		if err := validateCatalogQueryRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		return r.resolveQuerySource(ctx, req, access)
	case CatalogSourceSection:
		if err := validateCatalogSectionRequest(req); err != nil {
			return nil, err
		}
		return r.resolveSectionSource(ctx, req, access)
	case CatalogSourceLibraryCollection:
		if err := validateCatalogCollectionRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		return r.resolveLibraryCollectionSource(ctx, req, access)
	case CatalogSourceUserCollection:
		if err := validateCatalogCollectionRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		return r.resolveUserCollectionSource(ctx, req, access)
	case CatalogSourceFavorites, CatalogSourceWatchlist, CatalogSourceHistory:
		if err := validateCatalogPersonalRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		return r.resolvePersonalSource(ctx, req, access)
	case CatalogSourcePerson:
		if err := validateCatalogPersonRequest(req); err != nil {
			return nil, err
		}
		return r.resolvePersonSource(ctx, req, access)
	default:
		return nil, fmt.Errorf("%w: unsupported catalog source %q", ErrInvalidCatalogRequest, req.Source)
	}
}

func (r *CatalogResolver) resolveQuerySource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if strings.TrimSpace(req.SearchQuery) == "" {
		return r.previewQuerySource(ctx, req, access)
	}
	if req.CursorPaging {
		if err := r.requireQueryStore(ctx, req.Query, access); err != nil {
			return nil, err
		}
		return r.resolveDirectSearchSource(ctx, req, access)
	}

	if useDirectSearchPath(req) {
		return r.resolveDirectSearchSource(ctx, req, access)
	}

	items, err := r.fetchAllSearchCandidates(ctx, req, access)
	if err != nil {
		return nil, err
	}

	if NormalizeQuerySort(req.Query.Sort).Field == "relevance" {
		items = filterCatalogSearchItems(items, req.SearchQuery)
		items = filterCatalogNamePrefix(items, req.NamePrefix)
		items = filterCatalogItems(items, req.Query)
		total := len(items)
		paged := paginateCatalogItems(items, req.Offset, req.Limit)
		return &CatalogResult{
			Items:      paged,
			Total:      total,
			HasMore:    req.Offset+len(paged) < total,
			TotalExact: true,
		}, nil
	}
	return r.resolveCandidateItemsWithQuery(ctx, req, access, items, true)
}

func (r *CatalogResolver) resolveDirectSearchSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	searchAccess, itemTypes, earlyEmpty := catalogSearchAccess(req, access)
	if earlyEmpty {
		return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
	}
	searchAccess.NamePrefix = req.NamePrefix

	provider := r.searchProvider
	if provider == nil {
		provider = NewPostgresSearchProvider(r.itemRepo)
	}
	definition := req.Query
	if req.SearchMediaScope != "" {
		// The item types already restrict every candidate. The definition's
		// scope also gates the episode branch, so narrowing it to the browse
		// scope would drop the episodes the search scope asked for.
		definition.MediaScope = ""
	}
	result, err := provider.Search(ctx, CatalogSearchRequest{
		Definition:   definition,
		CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork,
		Continuation:   catalogSearchContinuation(req.After),
		Seek:           req.Seek,
		Query:          req.SearchQuery,
		ItemTypes:      itemTypes,
		Limit:          req.Limit,
		Offset:         req.Offset,
		Access:         searchAccess,
		SkipTotal:      req.SkipTotal,
		SessionAccount: req.SearchSessionAccount,
	})
	if err != nil {
		return nil, fmt.Errorf("searching catalog items: %w", err)
	}

	return &CatalogResult{
		Next:               wrapCatalogSearchCursor(result.Next),
		CursorScope:        wrapCatalogSearchCursor(result.CursorScope),
		ResultWindowLimit:  result.ResultWindowLimit,
		SessionExpiresAt:   result.SessionExpiresAt,
		Items:              result.Items,
		Total:              result.Total,
		HasMore:            result.HasMore,
		TotalExact:         result.TotalExact,
		Provider:           result.Provider,
		Mode:               result.Mode,
		SemanticUsed:       result.SemanticUsed,
		FallbackReason:     result.FallbackReason,
		IndexPendingEvents: result.IndexPendingEvents,
	}, nil
}

func (r *CatalogResolver) previewQuerySource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	snapshot := time.Now()
	if req.SnapshotAt != nil {
		snapshot = *req.SnapshotAt
	}
	newExecutor := func() *QueryExecutor {
		if req.rowSource != nil {
			return req.rowSource.Executor(r.itemRepo.pool, &snapshot)
		}
		return r.queryExecutorForScope(req.Query.MediaScope, &snapshot)
	}
	var executor previewExecutor
	if r.previewExecutorForScope != nil && req.rowSource == nil {
		executor = r.previewExecutorForScope(req.Query.MediaScope, &snapshot)
	} else {
		executor = newExecutor()
	}

	// Push NamePrefix into the SQL WHERE clause so the database can use
	// idx_media_items_sort_key instead of returning every match for an
	// in-memory filter pass.
	access.NamePrefix = req.NamePrefix

	if req.CursorPaging {
		if err := r.requireQueryStore(ctx, req.Query, access); err != nil {
			return nil, err
		}
		pager := newExecutor()
		pager.GroupByWork = req.GroupByWork
		if req.SnapshotAt != nil {
			// The client pins this snapshot for the whole browse, so its
			// later jumps reuse the anchors.
			pager.SeekAnchors = r.seekAnchors
		}
		if req.Seek != nil {
			after, err := pager.SeekCursor(ctx, req.Query, access, *req.Seek)
			if errors.Is(err, pgx.ErrNoRows) {
				return &CatalogResult{Items: []*models.MediaItem{}, SnapshotAt: snapshot}, nil
			}
			if err != nil {
				return nil, err
			}
			req.After = after
		}
		page, err := pager.PreviewCursorPage(ctx, req.Query, access, req.Limit, req.After, !req.SkipTotal)
		if err != nil {
			return nil, err
		}
		return &CatalogResult{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact, HasMore: page.HasMore, Next: page.Next, SnapshotAt: snapshot}, nil
	}
	items, total, hasMore, err := executor.PreviewPage(ctx, req.Query, access, req.Limit, req.Offset, !req.SkipTotal)
	if err != nil {
		return nil, err
	}
	return &CatalogResult{
		Items:      items,
		Total:      total,
		HasMore:    hasMore,
		TotalExact: !req.SkipTotal,
		SnapshotAt: snapshot,
	}, nil
}

func (r *CatalogResolver) resolveSectionSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	section, err := r.loadCatalogSection(ctx, req)
	if err != nil {
		return nil, err
	}

	switch section.SectionType {
	case "collection":
		// User collection takes precedence when set.
		if userCollID := strings.TrimSpace(section.UserCollectionID); userCollID != "" {
			return r.resolveUserCollectionSource(ctx, CatalogRequest{
				Source:       CatalogSourceUserCollection,
				CollectionID: userCollID,
				Limit:        req.Limit,
				Offset:       req.Offset,
				CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
				ResolvedSort:   req.ResolvedSort,
				SkipTotal:      req.SkipTotal,
				UseSourceOrder: true,
			}, access)
		}
		collectionID := strings.TrimSpace(section.CollectionID)
		if collectionID == "" {
			return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
		}
		return r.resolveLibraryCollectionSource(ctx, CatalogRequest{
			Source:       CatalogSourceLibraryCollection,
			CollectionID: collectionID,
			Limit:        req.Limit,
			Offset:       req.Offset,
			CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
			ResolvedSort:   req.ResolvedSort,
			SkipTotal:      req.SkipTotal,
			UseSourceOrder: true,
		}, access)
	case "favorites", "watchlist":
		source := CatalogSourceFavorites
		if section.SectionType == "watchlist" {
			source = CatalogSourceWatchlist
		}
		// Personal list sections may carry optional type/library filters and a
		// sort; apply them as an overlay query so the "see all" page matches
		// the rail. Without a configured sort the stored list order is kept.
		sectionFilters := ParseSectionConfigScope(section.Config)
		query := QueryDefinition{
			MediaScope: sectionFilters.MediaScope,
			LibraryIDs: append([]int(nil), sectionFilters.LibraryIDs...),
		}.Normalize()
		if section.Scope == "library" && section.LibraryID != nil {
			query.LibraryIDs = []int{*section.LibraryID}
		}
		useSourceOrder := true
		if qs, ok := NormalizePersonalListSort(parseCatalogSectionSort(section.Config)); ok {
			query.Sort = qs
			// added_at (date added to the list) is applied by
			// loadPersonalSourceIDs, which keeps the source order path;
			// metadata sorts go through the query executor instead.
			useSourceOrder = qs.Field == "added_at"
		}
		return r.resolvePersonalSource(ctx, CatalogRequest{
			Source:       source,
			Query:        query,
			Limit:        req.Limit,
			Offset:       req.Offset,
			CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
			ResolvedSort:   req.ResolvedSort,
			SkipTotal:      req.SkipTotal,
			UseSourceOrder: useSourceOrder,
			// A section's watchlist row promotes as the profile's own
			// watchlist read does, unless the caller opted out.
			SkipWatchlistPromotion: req.SkipWatchlistPromotion,
		}, access)
	case "recently_added":
		if result, handled, err := r.resolveRecentTVSectionSource(ctx, req, access, section); handled || err != nil {
			return result, err
		}
		return r.resolveSectionBrowseSource(ctx, req, access, section, "added_at", "desc")
	case "recently_released":
		return r.resolveSectionBrowseSource(ctx, req, access, section, "release_date", "desc")
	case "random":
		return r.resolveSectionBrowseSource(ctx, req, access, section, "random", "desc")
	case "genre", "custom_filter":
		def, err := ParseSectionQueryDefinition(section.Config)
		if err != nil {
			return nil, fmt.Errorf("%w: parsing section query definition: %w", ErrInvalidCatalogRequest, err)
		}
		if section.Scope == "library" && section.LibraryID != nil {
			def.LibraryIDs = []int{*section.LibraryID}
		}
		// The rail lists this row through the same plan, so a sort by a hidden
		// rating orders both by date added. Like the rail, a row on the
		// viewer's own state (watched, favorited, ...) reads it for the
		// requesting profile; any other row reads no user scope.
		rowAccess := access
		if !def.IsPersonalized() {
			rowAccess = stripCatalogUserScope(access)
		}
		// The plan may move the row's rules into a membership subquery, so the
		// store check reads the row's own query.
		if err := r.requireQueryStore(ctx, def, rowAccess); err != nil {
			return nil, err
		}
		plan, err := planCustomRowQuery(r.ratingSelection(ctx, def.Sort), def, rowAccess)
		if err != nil {
			return nil, err
		}
		rowReq := CatalogRequest{
			Source:       CatalogSourceQuery,
			Query:        plan.Def,
			Limit:        req.Limit,
			Offset:       req.Offset,
			CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
			SkipTotal: req.SkipTotal,
		}
		if plan.HasSource() {
			rowReq.rowSource = &plan
		}
		return r.resolveQuerySource(ctx, rowReq, rowAccess)
	default:
		return resolveRowBackedSectionSource(ctx, req, section)
	}
}

// resolveRowBackedSectionSource pages a row built by its section fetcher. The
// frozen v1 catalog keeps answering these rows with no items.
func resolveRowBackedSectionSource(ctx context.Context, req CatalogRequest, section catalogPageSection) (*CatalogResult, error) {
	if !req.CursorPaging || section.FetchItems == nil {
		return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
	}
	snapshot := time.Now().UTC()
	if req.SnapshotAt != nil {
		snapshot = req.SnapshotAt.UTC()
	}
	row, err := section.FetchItems(ctx, SectionBrowseItemCap)
	if err != nil {
		return nil, err
	}
	paged := paginateCatalogItems(row.Items, req.Offset, req.Limit)
	return &CatalogResult{
		Items:   paged,
		Total:   len(row.Items),
		HasMore: req.Offset+len(paged) < len(row.Items),
		// A row cut at the cap may hold more than it lists.
		TotalExact:          len(row.Items) < SectionBrowseItemCap,
		SnapshotAt:          snapshot,
		SectionCardProgress: row.Progress,
	}, nil
}

func (r *CatalogResolver) resolveRecentTVSectionSource(
	ctx context.Context,
	req CatalogRequest,
	access AccessFilter,
	section catalogPageSection,
) (*CatalogResult, bool, error) {
	filters := ParseSectionConfigScope(section.Config)
	requested := append([]int(nil), filters.LibraryIDs...)
	if section.Scope == "library" && section.LibraryID != nil {
		requested = []int{*section.LibraryID}
	}
	effectiveLibraryIDs, tvScoped, err := ResolveRecentTVLibraryIDs(
		ctx,
		r.itemRepo.pool,
		requested,
		filters.MediaScope,
		access,
	)
	if err != nil || !tvScoped {
		return nil, tvScoped, err
	}

	snapshot := time.Now().UTC()
	if req.SnapshotAt != nil {
		snapshot = req.SnapshotAt.UTC()
	}
	targets, total, hasMore, err := NewRecentTVRepository(r.itemRepo.pool).List(ctx, RecentTVQuery{
		UniqueTargets: true,
		LibraryIDs:    effectiveLibraryIDs,
		Access:        access,
		NamePrefix:    req.NamePrefix,
		SnapshotAt:    &snapshot,
		Limit:         req.Limit,
		Offset:        req.Offset,
		SkipTotal:     req.SkipTotal,
		CursorPaging:  req.CursorPaging, After: req.After, Seek: req.Seek,
	})
	if err != nil {
		return nil, true, err
	}

	seriesIDs := make([]string, 0, len(targets))
	episodeRows := make([]episodeCatalogEntryPageRow, 0, len(targets))
	for _, target := range targets {
		if target.Type == recentTVTypeEpisode {
			episodeRows = append(episodeRows, episodeCatalogEntryPageRow{
				episodeID: target.ContentID,
				addedAt:   target.AddedAt,
			})
		} else {
			seriesIDs = append(seriesIDs, target.ContentID)
		}
	}
	seriesItems, err := r.itemRepo.GetByIDsWithAccess(ctx, seriesIDs, access)
	if err != nil {
		return nil, true, err
	}
	episodeItems, err := r.queryExecutorForScope(recentTVTypeEpisode, &snapshot).hydrateEpisodeCatalogEntryPage(ctx, episodeRows)
	if err != nil {
		return nil, true, err
	}

	itemByKey := make(map[string]*models.MediaItem, len(seriesItems)+len(episodeItems))
	for _, item := range append(seriesItems, episodeItems...) {
		itemByKey[item.Type+"\x00"+item.ContentID] = item
	}
	ordered := make([]*models.MediaItem, 0, len(targets))
	for _, target := range targets {
		item := itemByKey[target.Type+"\x00"+target.ContentID]
		if item == nil {
			continue
		}
		itemCopy := *item
		t := target.AddedAt
		itemCopy.AddedAt = &t
		itemCopy.PlayContentID = target.PlayContentID
		ordered = append(ordered, &itemCopy)
	}
	var next *QueryCursor
	if req.CursorPaging && hasMore && len(targets) > 0 {
		consumed := 0
		if req.After != nil {
			consumed = req.After.Consumed
		}
		if req.Seek != nil {
			consumed = *req.Seek
		}
		next = recentTVCursor(targets[len(targets)-1], consumed+len(targets))
	}
	return &CatalogResult{
		Items:      ordered,
		Total:      total,
		HasMore:    hasMore,
		Next:       next,
		TotalExact: !req.SkipTotal,
		SnapshotAt: snapshot,
	}, true, nil
}

func (r *CatalogResolver) resolveSectionBrowseSource(ctx context.Context, req CatalogRequest, access AccessFilter, section catalogPageSection, sort, order string) (*CatalogResult, error) {
	snapshot := time.Now()
	if req.SnapshotAt != nil {
		snapshot = *req.SnapshotAt
	}

	sectionFilters := ParseSectionConfigScope(section.Config)
	query := QueryDefinition{
		MediaScope: sectionFilters.MediaScope,
		LibraryIDs: append([]int(nil), sectionFilters.LibraryIDs...),
		Sort: QuerySort{
			Field: sort,
			Order: order,
		},
	}.Normalize()
	if section.Scope == "library" && section.LibraryID != nil {
		query.LibraryIDs = []int{*section.LibraryID}
	}

	browseReq := CatalogRequest{
		Source:       CatalogSourceQuery,
		Query:        query,
		Limit:        req.Limit,
		Offset:       req.Offset,
		CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
		NamePrefix: req.NamePrefix,
		SnapshotAt: &snapshot,
		SkipTotal:  req.SkipTotal,
	}
	browseAccess := stripCatalogUserScope(access)
	if req.CursorPaging {
		return r.resolveSectionOrderCursor(ctx, browseReq, browseAccess, snapshot, sort, order)
	}
	filters, earlyEmpty, err := catalogBrowseFilters(browseReq, browseAccess)
	if err != nil {
		return nil, err
	}
	if earlyEmpty {
		return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
	}
	filters.Sort = sort
	filters.Order = order
	filters.Limit = req.Limit
	filters.Offset = req.Offset
	filters.SnapshotAt = &snapshot

	result, err := r.browseRepo.BrowsePage(ctx, filters, !req.SkipTotal)
	if err != nil {
		return nil, fmt.Errorf("browsing section source: %w", err)
	}
	return &CatalogResult{
		Items:      result.Items,
		Total:      result.Total,
		HasMore:    result.HasMore,
		TotalExact: !req.SkipTotal,
		SnapshotAt: snapshot,
	}, nil
}

func (r *CatalogResolver) resolveLibraryCollectionSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	collectionRepo := NewLibraryCollectionRepository(r.itemRepo.pool)
	if req.CursorPaging {
		return r.resolveLibraryCollectionCursor(ctx, req, access, collectionRepo)
	}
	collection, err := collectionRepo.GetByID(ctx, req.CollectionID)
	if err != nil || !CanAccessLibraryCollection(collection, access) {
		return nil, ErrCatalogSourceNotFound
	}

	return r.resolveCollectionWithEffectiveSort(
		ctx, req, access, userstore.CollectionKindLibrary, collection.ID, collection.SortConfig,
		collectionOwnSort(collection.CollectionType, collection.QueryDefinition),
		func(req CatalogRequest) (*CatalogResult, error) {
			return r.resolveLibraryCollectionItems(ctx, req, access, collection, collectionRepo)
		},
	)
}

func (r *CatalogResolver) resolveLibraryCollectionItems(
	ctx context.Context,
	req CatalogRequest,
	access AccessFilter,
	collection *models.LibraryCollection,
	collectionRepo *LibraryCollectionRepository,
) (*CatalogResult, error) {
	membership, err := r.catalogLibraryCollectionMembership(ctx, collection, access)
	if err != nil {
		return nil, err
	}
	if display := r.libraryCollectionDisplay(ctx, collection, access); display != "" {
		return r.resolveLibraryCollectionViewerItems(ctx, req, access, collection, membership, collectionRepo, display)
	}
	if membership.Live {
		return r.resolveLiveLibraryCollectionSource(ctx, req, access, membership)
	}

	collectionItems, err := collectionRepo.ListItems(ctx, collection.ID)
	if err != nil {
		return nil, err
	}
	contentIDs := make([]string, 0, len(collectionItems))
	for _, item := range collectionItems {
		contentIDs = append(contentIDs, item.MediaItemID)
	}
	return r.resolveExactOrderedItems(ctx, contentIDs, req, access)
}

// resolveLibraryCollectionViewerItems is resolveLibraryCollectionItems for a
// viewer that display (libraryCollectionDisplay) hides some members from. It
// lists the members that viewer still sees in the order the collection lists
// them without display.
func (r *CatalogResolver) resolveLibraryCollectionViewerItems(ctx context.Context, req CatalogRequest, access AccessFilter, collection *models.LibraryCollection, membership LibraryCollectionMembership, collectionRepo *LibraryCollectionRepository, display string) (*CatalogResult, error) {
	if membership.Live && req.UseSourceOrder {
		// The request kept the source order, so without display the members
		// come in the query's own sort, not the creator default.
		membership.Sort, membership.FallbackSort = membership.Query.Sort, false
	}
	items, err := r.libraryCollectionViewerItems(ctx, req, access, collection, membership, collectionRepo, display)
	if err != nil {
		return nil, err
	}
	if !membership.Live {
		return r.resolveExactOrderedMediaItems(ctx, items, req, access)
	}
	if !catalogRequestHasOverlay(req) {
		// Without display a request with no sort, filter or search lists the
		// query itself: its own sort, with date added read from its
		// libraries. Order the members the same way.
		req.Query.Sort, req.Query.LibraryIDs = membership.Query.Sort, membership.Query.LibraryIDs
		req.UseSourceOrder = false
	}
	if strings.TrimSpace(req.Query.MediaScope) == "" {
		// Order and page the members in the collection's own scope, so an
		// episode collection's members are read as episodes.
		req.Query.MediaScope = membership.Query.MediaScope
	}
	return r.resolveExactOrderedMediaItems(ctx, items, req, access)
}

// libraryCollectionViewerItems lists every member of a server collection the
// viewer in access opens, less those display (libraryCollectionDisplay) hides
// from that viewer, in the collection's own order.
func (r *CatalogResolver) libraryCollectionViewerItems(ctx context.Context, req CatalogRequest, access AccessFilter, collection *models.LibraryCollection, membership LibraryCollectionMembership, collectionRepo *LibraryCollectionRepository, display string) ([]*models.MediaItem, error) {
	if membership.OutOfScope {
		return []*models.MediaItem{}, nil
	}
	if membership.Live && display == "" {
		return r.resolveCollectionQueryBaseItems(ctx, membership.Query, stripCatalogUserScope(access))
	}
	if membership.Live {
		// One query in the collection's own scope, as the cursor page and the
		// Home row read it: a filter run over the loaded items afterwards would
		// look for episode members in media_items and drop every one.
		items, _, err := previewLiveLibraryCollection(ctx, r.itemRepo.pool, membership, access, display, liveCollectionMemberLimit(membership.Query), false)
		return items, err
	}
	collectionItems, err := collectionRepo.ListItems(ctx, collection.ID)
	if err != nil {
		return nil, err
	}
	contentIDs := make([]string, 0, len(collectionItems))
	for _, item := range collectionItems {
		contentIDs = append(contentIDs, item.MediaItemID)
	}
	items, err := r.fetchAccessibleItemsByID(ctx, contentIDs, catalogBaseCollectionRequest(req), access)
	if err != nil {
		return nil, err
	}
	return FilterCollectionItemsByDisplayQuery(ctx, r.itemRepo.pool, items, display, access)
}

// liveCollectionMemberLimit is how many of def's matches a read of every
// member loads: its own limit, or DefaultSmartCollectionItemLimit.
func liveCollectionMemberLimit(def QueryDefinition) int {
	if def.Limit != nil && *def.Limit > 0 {
		return *def.Limit
	}
	return DefaultSmartCollectionItemLimit
}

func (r *CatalogResolver) resolveLiveLibraryCollectionSource(ctx context.Context, req CatalogRequest, access AccessFilter, membership LibraryCollectionMembership) (*CatalogResult, error) {
	if membership.OutOfScope {
		return &CatalogResult{Items: []*models.MediaItem{}, TotalExact: true}, nil
	}
	def := membership.Query
	if catalogRequestHasOverlay(req) {
		items, err := r.resolveCollectionQueryBaseItems(ctx, def, stripCatalogUserScope(access))
		if err != nil {
			return nil, err
		}
		return r.resolveExactOrderedMediaItems(ctx, items, req, access)
	}
	return r.resolveQuerySource(ctx, CatalogRequest{
		Source:       CatalogSourceQuery,
		Query:        def,
		Limit:        req.Limit,
		Offset:       req.Offset,
		CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
		SkipTotal: req.SkipTotal,
	}, stripCatalogUserScope(access))
}

func (r *CatalogResolver) resolveUserCollectionSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if req.CursorPaging {
		return r.resolveUserCollectionCursor(ctx, req, access)
	}
	store, err := r.catalogStoreForAccess(ctx, access)
	if err != nil {
		return nil, err
	}

	collection, err := store.GetCollection(ctx, req.CollectionID)
	if err != nil || !ProfileCanAccessCollection(collection, access.ProfileID) {
		return nil, ErrCatalogSourceNotFound
	}
	access, err = r.userCollectionAccess(ctx, access, collection)
	if err != nil {
		return nil, err
	}

	return r.resolveCollectionWithEffectiveSort(
		ctx, req, access, userstore.CollectionKindUser, collection.ID, []byte(collection.SortConfig),
		collectionOwnSort(collection.CollectionType, []byte(collection.QueryDefinition)),
		func(req CatalogRequest) (*CatalogResult, error) {
			return r.resolveUserCollectionItems(ctx, req, access, store, collection)
		},
	)
}

// resolveCollectionWithEffectiveSort applies the shared collection-sort
// precedence, delegates item resolution, and stamps the resolved order on the
// response. Keeping this sequence in one place prevents the library and
// personal collection paths from drifting.
func (r *CatalogResolver) resolveCollectionWithEffectiveSort(
	ctx context.Context,
	req CatalogRequest,
	access AccessFilter,
	kind, collectionID string,
	sortConfig []byte,
	ownSort QuerySort,
	resolve func(CatalogRequest) (*CatalogResult, error),
) (*CatalogResult, error) {
	// A sort in the request is the viewer's live choice and always wins; only
	// when there is none do the saved override and the collection's configured
	// default come into play. A frozen sort from an earlier page of this request
	// wins over both — see CatalogRequest.ResolvedSort.
	switch {
	case req.ResolvedSort != nil:
		req.Query.Sort = *req.ResolvedSort
		req.UseSourceOrder = req.Query.Sort.Field == ""
	case req.UseSourceOrder:
		if qs, ok := r.EffectiveCollectionSort(ctx, access, kind, collectionID, sortConfig, ownSort); ok {
			req.Query.Sort = qs
			req.UseSourceOrder = false
		}
	}

	result, err := resolve(req)
	if err != nil {
		return nil, err
	}
	result.EffectiveSort = req.Query.Sort
	result.EffectiveSortResolved = true
	return result, nil
}

func (r *CatalogResolver) resolveUserCollectionItems(
	ctx context.Context,
	req CatalogRequest,
	access AccessFilter,
	store userstore.UserStore,
	collection *userstore.Collection,
) (*CatalogResult, error) {
	if IsLiveQueryType(collection.CollectionType) {
		def, err := parseCatalogCollectionQueryDefinition([]byte(collection.QueryDefinition))
		if err != nil {
			return nil, fmt.Errorf("%w: parsing user collection query_definition: %w", ErrInvalidCatalogRequest, err)
		}
		def = ApplySmartCollectionItemLimit(def)
		if catalogRequestHasOverlay(req) || strings.TrimSpace(collection.DisplayQueryDefinition) != "" {
			items, err := r.resolveCollectionQueryBaseItems(ctx, def, access)
			if err != nil {
				return nil, err
			}
			items, err = FilterCollectionItemsByDisplayQuery(ctx, r.itemRepo.pool, items, collection.DisplayQueryDefinition, access)
			if err != nil {
				return nil, err
			}
			return r.resolveExactOrderedMediaItems(ctx, items, req, access)
		}
		return r.resolveQuerySource(ctx, CatalogRequest{
			Source:       CatalogSourceQuery,
			Query:        def,
			Limit:        req.Limit,
			Offset:       req.Offset,
			CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
			SkipTotal: req.SkipTotal,
		}, access)
	}

	items, err := store.ListCollectionItems(ctx, collection.ID)
	if err != nil {
		return nil, err
	}
	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		contentIDs = append(contentIDs, item.MediaItemID)
	}
	mediaItems, err := r.fetchAccessibleItemsByID(ctx, contentIDs, catalogBaseCollectionRequest(req), access)
	if err != nil {
		return nil, err
	}
	mediaItems, err = FilterCollectionItemsByDisplayQuery(ctx, r.itemRepo.pool, mediaItems, collection.DisplayQueryDefinition, access)
	if err != nil {
		return nil, err
	}
	return r.resolveExactOrderedMediaItems(ctx, mediaItems, req, access)
}

func (r *CatalogResolver) resolvePersonalSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if req.Source == CatalogSourceWatchlist && r.watchlistPromoter != nil && !req.SkipWatchlistPromotion {
		r.watchlistPromoter.PromoteWatchlist(ctx, access)
	}
	if req.CursorPaging {
		return r.resolvePersonalCursor(ctx, req, access)
	}
	if req.Source == CatalogSourceHistory {
		return r.resolveHistoryQueryPage(ctx, req, access)
	}

	if req.Source == CatalogSourceFavorites || req.Source == CatalogSourceWatchlist {
		req = r.resolvePersonalSourceEffectiveSort(ctx, req, access)
	}

	store, err := r.catalogStoreForAccess(ctx, access)
	if err != nil {
		return nil, err
	}

	contentIDs, err := r.loadPersonalSourceIDs(ctx, store, req, access)
	if err != nil {
		return nil, err
	}
	result, err := r.resolveExactOrderedItems(ctx, contentIDs, req, access)
	if err != nil {
		return nil, err
	}
	if req.Source == CatalogSourceFavorites || req.Source == CatalogSourceWatchlist {
		result.EffectiveSort = req.Query.Sort
		result.EffectiveSortResolved = true
	}
	return result, nil
}

// resolvePersonalSourceEffectiveSort applies personal-list precedence:
// explicit request sort, then the profile's saved preference when clients are
// shown the rating it sorts by, then source order. An added_at preference
// stays on the exact source-order path because loadPersonalSourceIDs orders it
// using the list entry timestamps.
func (r *CatalogResolver) resolvePersonalSourceEffectiveSort(ctx context.Context, req CatalogRequest, access AccessFilter) CatalogRequest {
	// A frozen sort was already resolved for an earlier page of this request;
	// re-reading the preference here could order later pages differently.
	if req.ResolvedSort != nil {
		req.Query.Sort = *req.ResolvedSort
		req.UseSourceOrder = req.Query.Sort.Field == "" || req.Query.Sort.Field == "added_at"
		return req
	}
	if !req.UseSourceOrder || strings.TrimSpace(req.Query.Sort.Field) != "" {
		return req
	}
	kind := string(req.Source)
	pref := r.collectionSortOverride(ctx, access, kind, userstore.PersonalSortPreferenceCollectionID)
	if pref == nil || strings.TrimSpace(pref.SortField) == "" {
		return req
	}
	qs, ok := NormalizePersonalSourceSort(pref.SortField, pref.SortOrder)
	if !ok {
		return req
	}
	// A saved sort by a rating clients are not shown is skipped: the list
	// keeps its own order, as it does for a sort that no longer validates.
	if !SortShown(r.ratingSelection(ctx, qs), qs) {
		return req
	}
	req.Query.Sort = qs
	req.UseSourceOrder = qs.Field == "added_at"
	return req
}

func (r *CatalogResolver) resolvePersonSource(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if req.CursorPaging {
		return r.resolvePersonCursor(ctx, req, access)
	}
	filters, earlyEmpty, err := catalogBrowseFilters(req, access)
	if err != nil {
		return nil, err
	}
	if earlyEmpty {
		return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
	}
	filters.PersonID = req.PersonID

	items, err := r.fetchAllBrowseCandidatesByFilters(ctx, filters)
	if err != nil {
		return nil, err
	}
	return r.resolveCandidateItemsWithQuery(ctx, req, access, items, true)
}

func (r *CatalogResolver) resolveExactOrderedItems(ctx context.Context, contentIDs []string, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	fetchReq := req
	if req.Source == CatalogSourceLibraryCollection || req.Source == CatalogSourceUserCollection {
		fetchReq = catalogBaseCollectionRequest(req)
	}
	items, err := r.fetchAccessibleItemsByID(ctx, contentIDs, fetchReq, access)
	if err != nil {
		return nil, err
	}
	return r.resolveExactOrderedMediaItems(ctx, items, req, access)
}

func (r *CatalogResolver) resolveExactOrderedMediaItems(ctx context.Context, items []*models.MediaItem, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	req = normalizeExactCollectionOverlayRequest(req, items)
	items = filterCatalogSearchItems(items, req.SearchQuery)
	items = filterCatalogNamePrefix(items, req.NamePrefix)
	if req.UseSourceOrder {
		var err error
		items, err = r.filterExactSourceItemsByQuery(ctx, items, req.Query, access)
		if err != nil {
			return nil, err
		}
		total := len(items)
		paged := paginateCatalogItems(items, req.Offset, req.Limit)
		return &CatalogResult{
			Items:      paged,
			Total:      total,
			HasMore:    req.Offset+len(paged) < total,
			TotalExact: true,
		}, nil
	}
	return r.resolveCandidateItemsWithQuery(ctx, req, access, items, false)
}

func normalizeExactCollectionOverlayRequest(req CatalogRequest, items []*models.MediaItem) CatalogRequest {
	if req.Source != CatalogSourceLibraryCollection && req.Source != CatalogSourceUserCollection {
		return req
	}
	if !isEpisodeCatalogScope(req.Query.MediaScope) {
		return req
	}
	for _, item := range items {
		if item != nil && item.Type == "episode" {
			return req
		}
	}
	req.Query.MediaScope = ""
	return req
}

func (r *CatalogResolver) resolveCollectionQueryBaseItems(ctx context.Context, def QueryDefinition, access AccessFilter) ([]*models.MediaItem, error) {
	executor := r.queryExecutorForScope(def.MediaScope, nil)
	items, _, err := executor.Preview(ctx, def, access, liveCollectionMemberLimit(def))
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (r *CatalogResolver) filterExactSourceItemsByQuery(ctx context.Context, items []*models.MediaItem, def QueryDefinition, access AccessFilter) ([]*models.MediaItem, error) {
	if !catalogQueryHasFilter(def) || len(items) == 0 {
		return items, nil
	}

	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && strings.TrimSpace(item.ContentID) != "" {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return []*models.MediaItem{}, nil
	}

	filterDef := def
	filterDef.Sort = QuerySort{}
	filterDef.Limit = nil
	queryAccess := access
	queryAccess.AllowedContentIDs = ids
	executor := r.queryExecutorForScope(filterDef.MediaScope, nil)
	matched, _, err := executor.Preview(ctx, filterDef, queryAccess, len(ids))
	if err != nil {
		return nil, err
	}

	matchedIDs := make(map[string]struct{}, len(matched))
	for _, item := range matched {
		if item != nil {
			matchedIDs[item.ContentID] = struct{}{}
		}
	}

	filtered := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		if _, ok := matchedIDs[item.ContentID]; ok {
			filtered = append(filtered, item)
		}
	}
	if def.Limit != nil && *def.Limit > 0 && len(filtered) > *def.Limit {
		filtered = filtered[:*def.Limit]
	}
	return filtered, nil
}

func (r *CatalogResolver) resolveCandidateItemsWithQuery(
	ctx context.Context,
	req CatalogRequest,
	access AccessFilter,
	items []*models.MediaItem,
	applyNamePrefixAfterQuery bool,
) (*CatalogResult, error) {
	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || strings.TrimSpace(item.ContentID) == "" {
			continue
		}
		contentIDs = append(contentIDs, item.ContentID)
	}
	if len(contentIDs) == 0 {
		return &CatalogResult{Items: []*models.MediaItem{}, Total: 0, HasMore: false, TotalExact: true}, nil
	}

	queryAccess := access
	queryAccess.AllowedContentIDs = contentIDs

	executor := r.queryExecutorForScope(req.Query.MediaScope, req.SnapshotAt)
	executor.GroupByWork = req.GroupByWork
	if req.CursorPaging {
		if err := r.requireQueryStore(ctx, req.Query, access); err != nil {
			return nil, err
		}
		queryAccess.NamePrefix = req.NamePrefix
		if req.Seek != nil {
			after, err := executor.SeekCursor(ctx, req.Query, queryAccess, *req.Seek)
			if errors.Is(err, pgx.ErrNoRows) {
				return &CatalogResult{Items: []*models.MediaItem{}}, nil
			}
			if err != nil {
				return nil, err
			}
			req.After = after
		}
		page, err := executor.PreviewCursorPage(ctx, req.Query, queryAccess, req.Limit, req.After, !req.SkipTotal)
		if err != nil {
			return nil, err
		}
		return &CatalogResult{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact, HasMore: page.HasMore, Next: page.Next}, nil
	}
	if applyNamePrefixAfterQuery && strings.TrimSpace(req.NamePrefix) != "" {
		sorted, _, err := executor.Preview(ctx, req.Query, queryAccess, len(contentIDs))
		if err != nil {
			return nil, err
		}
		sorted = filterCatalogNamePrefix(sorted, req.NamePrefix)
		total := len(sorted)
		paged := paginateCatalogItems(sorted, req.Offset, req.Limit)
		return &CatalogResult{
			Items:      paged,
			Total:      total,
			HasMore:    req.Offset+len(paged) < total,
			TotalExact: true,
		}, nil
	}

	limit := req.Limit
	if req.Offset > 0 {
		limit = req.Offset + req.Limit
	}
	sorted, total, err := executor.Preview(ctx, req.Query, queryAccess, limit)
	if err != nil {
		return nil, err
	}
	paged := paginateCatalogItems(sorted, req.Offset, req.Limit)
	return &CatalogResult{
		Items:      paged,
		Total:      total,
		HasMore:    req.Offset+len(paged) < total,
		TotalExact: true,
	}, nil
}

func (r *CatalogResolver) fetchAllBrowseCandidatesByFilters(ctx context.Context, filters BrowseFilters) ([]*models.MediaItem, error) {
	allItems := make([]*models.MediaItem, 0)
	page := filters
	page.Limit = 100
	page.Offset = 0
	page.Sort = "created_at"
	page.Order = "desc"

	for {
		result, err := r.browseRepo.Browse(ctx, page)
		if err != nil {
			return nil, fmt.Errorf("browsing catalog items: %w", err)
		}
		allItems = append(allItems, result.Items...)
		if len(allItems) >= result.Total || len(result.Items) == 0 {
			break
		}
		page.Offset += page.Limit
	}

	return allItems, nil
}

func (r *CatalogResolver) ListFilters(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogFiltersResult, error) {
	return r.ListFiltersWithOptions(ctx, req, access, CatalogFilterOptions{IncludeTechnical: true})
}

func (r *CatalogResolver) ListFiltersWithOptions(ctx context.Context, req CatalogRequest, access AccessFilter, options CatalogFilterOptions) (*CatalogFiltersResult, error) {
	if r == nil || r.browseRepo == nil {
		return nil, fmt.Errorf("catalog resolver requires a browse repository")
	}
	req = withCacheableHistorySnapshot(req)
	var (
		filters    BrowseFilters
		earlyEmpty bool
		err        error
	)
	switch req.Source {
	case CatalogSourceQuery:
		if err := validateCatalogQueryRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return nil, err
		}
	case CatalogSourceFavorites, CatalogSourceWatchlist, CatalogSourceHistory:
		if err := validateCatalogPersonalRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		if access.UserID <= 0 || strings.TrimSpace(access.ProfileID) == "" {
			return nil, fmt.Errorf("%w: source %q requires active user scope", ErrInvalidCatalogRequest, "personal")
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return nil, err
		}
		if req.Source == CatalogSourceHistory {
			scopeHistoryFacetFilters(&filters, req, access)
		} else {
			store, err := r.catalogStoreForAccess(ctx, access)
			if err != nil {
				return nil, err
			}
			filters.ContentIDs, err = r.loadPersonalSourceIDs(ctx, store, req, access)
			if err != nil {
				return nil, err
			}
		}
	case CatalogSourcePerson:
		if err := validateCatalogPersonRequest(req); err != nil {
			return nil, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return nil, err
		}
		filters.PersonID = req.PersonID
	case CatalogSourceLibraryCollection, CatalogSourceUserCollection:
		if err := validateCatalogCollectionRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return nil, err
		}
		contentIDs, err := r.loadCollectionSourceIDs(ctx, req, access)
		if err != nil {
			return nil, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return nil, err
		}
		filters.ContentIDs = contentIDs
	default:
		return nil, fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	if earlyEmpty {
		return &CatalogFiltersResult{}, nil
	}

	if isEpisodeCatalogScope(req.Query.MediaScope) {
		return r.listFiltersForSource(ctx, filters, options, episodeCatalogBaseRelation, req.Query.MediaScope)
	}

	return r.listFiltersForSource(ctx, filters, options, "media_items mi", req.Query.MediaScope)
}

// withCacheableHistorySnapshot pins a history request without a snapshot to
// the next whole minute. The snapshot is part of the cached facet lists' keys
// (facet values, technical facets), so a per-request "now" would never hit;
// the next whole minute still covers every event watched so far.
func withCacheableHistorySnapshot(req CatalogRequest) CatalogRequest {
	if req.Source == CatalogSourceHistory && req.SnapshotAt == nil {
		req.SnapshotAt = new(time.Now().UTC().Truncate(time.Minute).Add(time.Minute))
	}
	return req
}

// CatalogFacetSearchResult is the typed return for SearchFacet.
type CatalogFacetSearchResult struct {
	// Matches are the values that start with q, case-insensitively, A-Z;
	// none for an empty q. HasMore is true when more matched than the
	// limit.
	Matches []string
	HasMore bool
	// Values are the ranked answer, each with its title count in scope.
	// For column facets (genre, studio, network, country,
	// original_language, content_rating) a value matches when it or any
	// word in it starts with q; whole-value matches rank first, then more
	// titles, then A-Z, and an empty q returns the most common values.
	// People and series facets answer the same names as Matches.
	// ValuesHasMore is true when more values matched than the limit.
	Values        []FacetValue
	ValuesHasMore bool
}

// catalogFacetSearchMaxLimit caps how many matches a single typeahead
// query can request. 50 is enough for a dropdown without overwhelming
// the page; clients that need more pages should narrow the prefix.
const catalogFacetSearchMaxLimit = 50

// clampFacetSearchLimit applies the typeahead's default and cap.
func clampFacetSearchLimit(limit int) int {
	if limit <= 0 {
		return 20
	}
	return min(limit, catalogFacetSearchMaxLimit)
}

// SearchFacet powers the v2 catalog facet typeahead. The request scope
// (libraries / access / media scope) mirrors ListFiltersWithOptions; the
// additional facet + q + limit arguments come from the URL. Column facets
// are searched in the scope's cached value list, so they can lag catalog
// changes by facetValueCacheTTL.
func (r *CatalogResolver) SearchFacet(ctx context.Context, req CatalogRequest, access AccessFilter, facet string, q string, limit int) (*CatalogFacetSearchResult, error) {
	if r == nil || r.browseRepo == nil {
		return nil, fmt.Errorf("catalog resolver requires a browse repository")
	}
	q = strings.TrimSpace(q)
	limit = clampFacetSearchLimit(limit)
	result := &CatalogFacetSearchResult{Matches: []string{}, Values: []FacetValue{}}
	column, isColumn := facetColumns[facet]
	if q == "" && !isColumn {
		return result, nil
	}
	req = withCacheableHistorySnapshot(req)
	scope, err := r.facetSearchScope(ctx, req, access)
	if err != nil {
		return nil, err
	}
	if scope.empty {
		return result, nil
	}
	facets := r.facets
	if facets == nil {
		facets = r.browseRepo.facetFetcher()
	}

	if !isColumn {
		values, hasMore, err := searchNamedFacet(ctx, facets, facet, scope.filters, scope.baseRelation, scope.mediaScope, likePrefixPattern(q), limit)
		if err != nil {
			return nil, err
		}
		result.Values, result.ValuesHasMore = nonNilFacetValues(values), hasMore
		result.Matches, result.HasMore = facetValueNames(values), hasMore
		return result, nil
	}
	search := func(mode facetSearchMode) ([]FacetValue, bool, error) {
		values, hasMore, err := facets.SearchColumnValues(ctx, column, scope.filters, scope.baseRelation, scope.mediaScope, facetSearch{Q: q, Limit: limit, Mode: mode})
		return nonNilFacetValues(values), hasMore, err
	}
	if q != "" {
		matches, hasMore, err := search(facetSearchPrefix)
		if err != nil {
			return nil, err
		}
		result.Matches, result.HasMore = facetValueNames(matches), hasMore
	}
	if result.Values, result.ValuesHasMore, err = search(facetSearchRanked); err != nil {
		return nil, err
	}
	return result, nil
}

// facetScope is where a facet typeahead searches.
type facetScope struct {
	filters      BrowseFilters
	baseRelation string
	mediaScope   string
	// empty is true when the scope can hold no titles.
	empty bool
}

// facetSearchScope validates a typeahead's catalog request and resolves
// the titles it searches.
func (r *CatalogResolver) facetSearchScope(ctx context.Context, req CatalogRequest, access AccessFilter) (facetScope, error) {
	var (
		filters    BrowseFilters
		earlyEmpty bool
		err        error
	)
	switch req.Source {
	case CatalogSourceQuery:
		if err := validateCatalogQueryRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return facetScope{}, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return facetScope{}, err
		}
	case CatalogSourceFavorites, CatalogSourceWatchlist, CatalogSourceHistory:
		if err := validateCatalogPersonalRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return facetScope{}, err
		}
		if access.UserID <= 0 || strings.TrimSpace(access.ProfileID) == "" {
			return facetScope{}, fmt.Errorf("%w: source %q requires active user scope", ErrInvalidCatalogRequest, "personal")
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return facetScope{}, err
		}
		if req.Source == CatalogSourceHistory {
			scopeHistoryFacetFilters(&filters, req, access)
		} else {
			store, err := r.catalogStoreForAccess(ctx, access)
			if err != nil {
				return facetScope{}, err
			}
			filters.ContentIDs, err = r.loadPersonalSourceIDs(ctx, store, req, access)
			if err != nil {
				return facetScope{}, err
			}
		}
	case CatalogSourcePerson:
		if err := validateCatalogPersonRequest(req); err != nil {
			return facetScope{}, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return facetScope{}, err
		}
		filters.PersonID = req.PersonID
	case CatalogSourceLibraryCollection, CatalogSourceUserCollection:
		if err := validateCatalogCollectionRequest(req, strings.TrimSpace(access.ProfileID) != ""); err != nil {
			return facetScope{}, err
		}
		contentIDs, err := r.loadCollectionSourceIDs(ctx, req, access)
		if err != nil {
			return facetScope{}, err
		}
		filters, earlyEmpty, err = catalogBrowseFilters(req, access)
		if err != nil {
			return facetScope{}, err
		}
		filters.ContentIDs = contentIDs
	default:
		return facetScope{}, fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	return facetScope{filters: filters, baseRelation: catalogBaseRelationForScope(req.Query.MediaScope), mediaScope: req.Query.MediaScope, empty: earlyEmpty}, nil
}

// facetValueNames returns the values without their counts, never nil.
func facetValueNames(values []FacetValue) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = v.Value
	}
	return out
}

func nonNilFacetValues(values []FacetValue) []FacetValue {
	if values == nil {
		return []FacetValue{}
	}
	return values
}

// The column facet names and the media_items columns they read.
const (
	facetGenre            = "genre"
	facetStudio           = "studio"
	facetNetwork          = "network"
	facetCountry          = "country"
	facetOriginalLanguage = "original_language"
	facetContentRating    = "content_rating"

	columnGenres           = "genres"
	columnStudios          = "studios"
	columnNetworks         = "networks"
	columnCountries        = "countries"
	columnKeywords         = "keywords"
	columnOriginalLanguage = "original_language"
	columnContentRating    = "content_rating"
)

// facetColumns maps the column facet names to the media_items column each
// reads.
var facetColumns = map[string]facetColumn{
	facetGenre:            {name: columnGenres, array: true},
	facetStudio:           {name: columnStudios, array: true},
	facetNetwork:          {name: columnNetworks, array: true},
	facetCountry:          {name: columnCountries, array: true},
	facetOriginalLanguage: {name: columnOriginalLanguage},
	facetContentRating:    {name: columnContentRating},
}

// searchNamedFacet routes the people and series facet names to their
// facetFetcher method. With facetColumns, the supported names mirror what
// /catalog/filters returns; anything else is rejected as an invalid
// request so callers learn about typos at the API boundary. pattern is a
// LIKE pattern matched against the lowercased name.
func searchNamedFacet(ctx context.Context, facets facetFetcher, facet string, filters BrowseFilters, baseRelation string, mediaScope string, pattern string, limit int) ([]FacetValue, bool, error) {
	switch facet {
	case "author":
		return facets.SearchPeopleByKind(ctx, models.PersonKindAuthor, filters, baseRelation, mediaScope, pattern, limit)
	case "narrator":
		if mediaScope == "ebook" {
			return nil, false, fmt.Errorf("%w: narrator facet is not available for ebook scope", ErrInvalidCatalogRequest)
		}
		return facets.SearchPeopleByKind(ctx, models.PersonKindNarrator, filters, baseRelation, mediaScope, pattern, limit)
	case "series":
		return facets.SearchAudiobookSeries(ctx, filters, baseRelation, mediaScope, pattern, limit)
	default:
		return nil, false, fmt.Errorf("%w: unknown facet %q", ErrInvalidCatalogRequest, facet)
	}
}

// catalogFacetConcurrency caps how many facet queries run in parallel for a
// single ListFiltersWithOptions invocation. With nine independent facet
// lookups and a default pgx pool of ten connections, capping at six leaves
// headroom for other concurrent work and avoids saturating the pool.
const catalogFacetConcurrency = 6

// catalogFacetMaxValues caps how many distinct values each facet query
// returns. Above ~1000 entries a typeahead UI is the only sensible way to
// present a dropdown — and the audiobook library on this server has
// >88k distinct authors / >92k narrators / >161k series, which produced
// an 11.7 MB /api/v1/catalog/filters response before this cap landed.
// The SearchableSelect dropdown stays responsive at 1000 client-side
// entries; beyond that, the filter response should switch to a server-
// side typeahead surface (out of scope for the cap-only fix).
const catalogFacetMaxValues = 1000

func (r *CatalogResolver) listFiltersForSource(
	ctx context.Context,
	filters BrowseFilters,
	options CatalogFilterOptions,
	baseRelation string,
	mediaScope string,
) (*CatalogFiltersResult, error) {
	facets := r.facets
	if facets == nil {
		facets = r.browseRepo.facetFetcher()
	}

	var (
		genres            []string
		studios           []string
		networks          []string
		countries         []string
		originalLanguages []string
		contentRatings    []string
		resolutions       []string
		audioLanguages    []string
		subtitleLanguages []string
		authors           []string
		narrators         []string
		series            []string
	)

	eg, gctx := errgroup.WithContext(ctx)
	sem := make(chan struct{}, catalogFacetConcurrency)
	withLimit := func(fn func() error) func() error {
		return func() error {
			select {
			case sem <- struct{}{}:
			case <-gctx.Done():
				return gctx.Err()
			}
			defer func() { <-sem }()
			return fn()
		}
	}

	eg.Go(withLimit(func() error {
		out, err := facets.DistinctArrayColumn(gctx, "genres", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog genres: %w", err)
		}
		genres = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.DistinctArrayColumn(gctx, "studios", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog studios: %w", err)
		}
		studios = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.DistinctArrayColumn(gctx, "networks", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog networks: %w", err)
		}
		networks = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.DistinctArrayColumn(gctx, "countries", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog countries: %w", err)
		}
		countries = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.DistinctScalarColumn(gctx, "original_language", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog original languages: %w", err)
		}
		originalLanguages = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.DistinctScalarColumn(gctx, "content_rating", filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog content ratings: %w", err)
		}
		contentRatings = out
		return nil
	}))
	eg.Go(withLimit(func() error {
		out, err := facets.PeopleByKind(gctx, models.PersonKindAuthor, filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog authors: %w", err)
		}
		authors = out
		return nil
	}))
	if mediaScope != "ebook" {
		eg.Go(withLimit(func() error {
			out, err := facets.PeopleByKind(gctx, models.PersonKindNarrator, filters, baseRelation, mediaScope)
			if err != nil {
				return fmt.Errorf("listing catalog narrators: %w", err)
			}
			narrators = out
			return nil
		}))
	}
	eg.Go(withLimit(func() error {
		out, err := facets.AudiobookSeries(gctx, filters, baseRelation, mediaScope)
		if err != nil {
			return fmt.Errorf("listing catalog audiobook series: %w", err)
		}
		series = out
		return nil
	}))

	if options.IncludeTechnical {
		eg.Go(withLimit(func() error {
			out, err := facets.Resolutions(gctx, filters, baseRelation, mediaScope)
			if err != nil {
				return fmt.Errorf("listing catalog resolutions: %w", err)
			}
			resolutions = out
			return nil
		}))
		eg.Go(withLimit(func() error {
			out, err := facets.JSONBLanguages(gctx, "audio_tracks", filters, baseRelation, mediaScope)
			if err != nil {
				return fmt.Errorf("listing catalog audio languages: %w", err)
			}
			audioLanguages = out
			return nil
		}))
		eg.Go(withLimit(func() error {
			out, err := facets.SubtitleLanguages(gctx, filters, baseRelation, mediaScope)
			if err != nil {
				return fmt.Errorf("listing catalog subtitle languages: %w", err)
			}
			subtitleLanguages = out
			return nil
		}))
	}

	if err := eg.Wait(); err != nil {
		return nil, err
	}

	result := &CatalogFiltersResult{
		Genres:            genres,
		Studios:           studios,
		Networks:          networks,
		Countries:         countries,
		OriginalLanguages: originalLanguages,
		ContentRatings:    contentRatings,
		Authors:           authors,
		Narrators:         narrators,
		Series:            series,
	}
	if options.IncludeTechnical {
		result.Resolutions = resolutions
		result.AudioLanguages = audioLanguages
		result.SubtitleLanguages = subtitleLanguages
	}
	return result, nil
}

func validateCatalogQueryRequest(req CatalogRequest, allowPersonalizedSorts bool) error {
	if req.Source != CatalogSourceQuery {
		return fmt.Errorf("%w: source %q is not supported yet", ErrInvalidCatalogRequest, req.Source)
	}
	return validateCatalogOverlayQuery(
		req,
		catalogQueryRuleFields,
		QuerySortFieldSet(allowPersonalizedSorts),
		true,
	)
}

func validateCatalogPersonalRequest(req CatalogRequest, allowPersonalizedSorts bool) error {
	switch req.Source {
	case CatalogSourceFavorites, CatalogSourceWatchlist, CatalogSourceHistory:
	default:
		return fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	sortFields := catalogQuerySortFields()
	if req.Source == CatalogSourceHistory && allowPersonalizedSorts {
		sortFields[historyDateViewedSort] = true
	}
	return validateCatalogOverlayQuery(req, catalogPersonalRuleFields, sortFields, false)
}

func validateCatalogPersonRequest(req CatalogRequest) error {
	if req.Source != CatalogSourcePerson {
		return fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	if req.PersonID <= 0 {
		return fmt.Errorf("%w: person_id is required", ErrInvalidCatalogRequest)
	}
	return validateCatalogOverlayQuery(req, catalogQueryRuleFields, catalogQuerySortFields(), false)
}

func validateCatalogSectionRequest(req CatalogRequest) error {
	if req.Source != CatalogSourceSection {
		return fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	if strings.TrimSpace(req.SectionID) == "" {
		return fmt.Errorf("%w: section_id is required", ErrInvalidCatalogRequest)
	}
	if req.Scope != "home" && req.Scope != "library" {
		return fmt.Errorf("%w: scope must be 'home' or 'library'", ErrInvalidCatalogRequest)
	}
	if req.Scope == "library" && req.LibraryID <= 0 {
		return fmt.Errorf("%w: library_id is required for library sections", ErrInvalidCatalogRequest)
	}
	return nil
}

func validateCatalogExactCollectionRequest(req CatalogRequest) error {
	switch req.Source {
	case CatalogSourceLibraryCollection, CatalogSourceUserCollection:
	default:
		return fmt.Errorf("%w: source %q is not supported", ErrInvalidCatalogRequest, req.Source)
	}
	if strings.TrimSpace(req.CollectionID) == "" {
		return fmt.Errorf("%w: collection_id is required", ErrInvalidCatalogRequest)
	}
	return nil
}

func validateCatalogCollectionRequest(req CatalogRequest, allowPersonalizedSorts bool) error {
	if err := validateCatalogExactCollectionRequest(req); err != nil {
		return err
	}
	return validateCatalogOverlayQuery(req, catalogPersonalRuleFields, QuerySortFieldSet(allowPersonalizedSorts), false)
}

func catalogRequestHasOverlay(req CatalogRequest) bool {
	return strings.TrimSpace(req.SearchQuery) != "" ||
		strings.TrimSpace(req.NamePrefix) != "" ||
		catalogQueryHasFilter(req.Query) ||
		strings.TrimSpace(req.Query.Sort.Field) != ""
}

func catalogQueryHasFilter(def QueryDefinition) bool {
	return strings.TrimSpace(def.MediaScope) != "" ||
		len(def.LibraryIDs) > 0 ||
		len(def.Groups) > 0 ||
		def.Limit != nil
}

func validateCatalogOverlayQuery(req CatalogRequest, ruleFields, sortFields map[string]bool, allowRelevance bool) error {
	def := req.Query
	if !IsValidMediaScope(def.MediaScope) {
		return fmt.Errorf("%w: media_scope must be 'movie', 'series', 'episode', 'audiobook', 'ebook', 'manga', or 'video'", ErrInvalidCatalogRequest)
	}
	if def.Match != "" && def.Match != "all" && def.Match != "any" {
		return fmt.Errorf("%w: match must be 'all' or 'any'", ErrInvalidCatalogRequest)
	}

	for _, id := range def.LibraryIDs {
		if id <= 0 {
			return fmt.Errorf("%w: library_ids must contain positive IDs", ErrInvalidCatalogRequest)
		}
	}

	for i, group := range def.Groups {
		if group.Match != "" && group.Match != "all" && group.Match != "any" {
			return fmt.Errorf("%w: groups[%d].match must be 'all' or 'any'", ErrInvalidCatalogRequest, i)
		}
		for j, rule := range group.Rules {
			if !ruleFields[rule.Field] {
				return fmt.Errorf("%w: groups[%d].rules[%d].field %q is not supported", ErrInvalidCatalogRequest, i, j, rule.Field)
			}
			fieldDef, ok := queryFieldDefs[rule.Field]
			if !ok || !fieldDef.allows(rule.Op) {
				return fmt.Errorf("%w: groups[%d].rules[%d] is invalid", ErrInvalidCatalogRequest, i, j)
			}
			if err := validateRuleValue(rule); err != nil {
				return fmt.Errorf("%w: groups[%d].rules[%d]: %w", ErrInvalidCatalogRequest, i, j, err)
			}
		}
	}

	if def.Sort.Field == "" {
		return nil
	}
	if def.Sort.Order != "" && def.Sort.Order != "asc" && def.Sort.Order != "desc" {
		return fmt.Errorf("%w: sort.order must be 'asc' or 'desc'", ErrInvalidCatalogRequest)
	}
	if def.Sort.Field == "relevance" {
		if !allowRelevance {
			return fmt.Errorf("%w: relevance sort is only supported for query source", ErrInvalidCatalogRequest)
		}
		if strings.TrimSpace(req.SearchQuery) == "" {
			return fmt.Errorf("%w: relevance sort requires q", ErrInvalidCatalogRequest)
		}
		return nil
	}
	if !sortFields[def.Sort.Field] {
		return fmt.Errorf("%w: sort.field %q is not supported", ErrInvalidCatalogRequest, def.Sort.Field)
	}

	return nil
}

var catalogQueryRuleFields = map[string]bool{
	"type":              true,
	"genre":             true,
	"year":              true,
	"rating_imdb":       true,
	"studio":            true,
	"network":           true,
	"country":           true,
	ruleFieldKeyword:    true,
	"original_language": true,
	"content_rating":    true,
	"added_at":          true,
	"release_date":      true,
	"status":            true,
	"actor":             true,
	"director":          true,
	"writer":            true,
	"producer":          true,
	"author":            true,
	"narrator":          true,
	"series":            true,
	"watched":           true,
	"favorited":         true,
	"in_watchlist":      true,
	"in_progress":       true,
	"last_watched":      true,
	"resolution":        true,
	"hdr":               true,
	"dolby_vision":      true,
	"bitrate":           true,
	"audio_language":    true,
	"subtitle_language": true,

	querySortTitle:              true,
	ruleFieldShowTitle:          true,
	ruleFieldDecade:             true,
	querySortRuntime:            true,
	querySortRatingTMDb:         true,
	querySortRatingRTCritic:     true,
	querySortRatingRTAudience:   true,
	querySortLatestEpisodeAdded: true,
	querySortLastAirDate:        true,
}

var catalogPersonalRuleFields = map[string]bool{
	"type":              true,
	"genre":             true,
	"year":              true,
	"rating_imdb":       true,
	"studio":            true,
	"network":           true,
	"country":           true,
	ruleFieldKeyword:    true,
	"original_language": true,
	"content_rating":    true,
	"added_at":          true,
	"release_date":      true,
	"status":            true,
	"actor":             true,
	"director":          true,
	"writer":            true,
	"producer":          true,
	"author":            true,
	"narrator":          true,
	"series":            true,
	"watched":           true,
	"favorited":         true,
	"in_watchlist":      true,
	"in_progress":       true,
	"last_watched":      true,
	"resolution":        true,
	"hdr":               true,
	"dolby_vision":      true,
	"bitrate":           true,
	"audio_language":    true,
	"subtitle_language": true,

	querySortTitle:              true,
	ruleFieldShowTitle:          true,
	ruleFieldDecade:             true,
	querySortRuntime:            true,
	querySortRatingTMDb:         true,
	querySortRatingRTCritic:     true,
	querySortRatingRTAudience:   true,
	querySortLatestEpisodeAdded: true,
	querySortLastAirDate:        true,
}

func catalogQuerySortFields() map[string]bool {
	return QuerySortFieldSet(false)
}

func requiresAdvancedQueryExecution(def QueryDefinition) bool {
	if def.Sort.Field == "bitrate" {
		return true
	}
	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			switch rule.Field {
			case "actor", "director", "writer", "producer", "author", "narrator", "series", "watched", "favorited", "in_watchlist", "in_progress", "last_watched", "resolution", "hdr", "dolby_vision", "bitrate", "audio_language", "subtitle_language":
				return true
			}
		}
	}
	return false
}

func useDirectSearchPath(req CatalogRequest) bool {
	if req.Source != CatalogSourceQuery {
		return false
	}
	if strings.TrimSpace(req.SearchQuery) == "" || strings.TrimSpace(req.NamePrefix) != "" {
		return false
	}
	if len(req.Query.Groups) > 0 || requiresAdvancedQueryExecution(req.Query) {
		return false
	}
	return req.Query.Sort.Field == "relevance" && req.Query.Sort.Order == "desc"
}

type catalogPageSection struct {
	ID               string
	Scope            string
	LibraryID        *int
	SectionType      string
	Title            string
	ItemLimit        int
	Config           json.RawMessage
	CollectionID     string // library collection ID
	UserCollectionID string // personal user collection ID
	// FetchItems builds a row-backed section; see SectionDefinition.
	FetchItems func(ctx context.Context, limit int) (SectionRowItems, error)
}

func defaultCatalogLibrarySection(libraryID int, sectionID string) (catalogPageSection, bool) {
	sections := []catalogPageSection{
		{
			ID:          "default-continue-watching",
			Scope:       "library",
			LibraryID:   &libraryID,
			SectionType: "continue_watching",
			Title:       "Continue Watching",
			ItemLimit:   20,
			Config:      json.RawMessage(`{}`),
		},
		{
			ID:          "default-recently-added",
			Scope:       "library",
			LibraryID:   &libraryID,
			SectionType: "recently_added",
			Title:       "Recently Added",
			ItemLimit:   20,
			Config:      json.RawMessage(`{}`),
		},
		{
			ID:          "default-recently-released",
			Scope:       "library",
			LibraryID:   &libraryID,
			SectionType: "recently_released",
			Title:       "Recently Released",
			ItemLimit:   20,
			Config:      json.RawMessage(`{}`),
		},
	}

	for _, section := range sections {
		if section.ID == sectionID {
			return section, true
		}
	}

	return catalogPageSection{}, false
}

func (r *CatalogResolver) loadCatalogSection(ctx context.Context, req CatalogRequest) (catalogPageSection, error) {
	var section catalogPageSection
	if r.sectionResolver != nil {
		definition, err := r.sectionResolver.ResolveCatalogSection(ctx, req)
		if err != nil {
			return section, err
		}
		section = catalogPageSection{ID: req.SectionID, Scope: req.Scope,
			SectionType: definition.SectionType, Title: definition.Title,
			ItemLimit: definition.ItemLimit, Config: definition.Config, FetchItems: definition.FetchItems}
		if req.Scope == "library" {
			section.LibraryID = new(req.LibraryID)
		}
	} else {
		var err error
		section, err = r.loadStoredCatalogSection(ctx, req)
		if err != nil {
			return section, err
		}
	}
	var collectionCfg struct {
		LibraryCollectionID string `json:"library_collection_id"`
		UserCollectionID    string `json:"user_collection_id"`
	}
	if len(section.Config) > 0 {
		_ = json.Unmarshal(section.Config, &collectionCfg)
	}
	section.CollectionID = collectionCfg.LibraryCollectionID
	section.UserCollectionID = collectionCfg.UserCollectionID
	return section, nil
}

func (r *CatalogResolver) loadStoredCatalogSection(ctx context.Context, req CatalogRequest) (catalogPageSection, error) {
	var section catalogPageSection
	query := `
		SELECT id, scope, library_id, section_type, title, item_limit, config
		FROM page_sections
		WHERE id = $1 AND scope = $2 AND enabled = true
	`
	args := []any{req.SectionID, req.Scope}
	if req.Scope == "library" {
		query += " AND library_id = $3"
		args = append(args, req.LibraryID)
	} else {
		query += " AND library_id IS NULL"
	}

	err := r.itemRepo.pool.QueryRow(ctx, query, args...).Scan(
		&section.ID,
		&section.Scope,
		&section.LibraryID,
		&section.SectionType,
		&section.Title,
		&section.ItemLimit,
		&section.Config,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if req.Scope == "library" {
				if fallback, ok := defaultCatalogLibrarySection(req.LibraryID, req.SectionID); ok {
					return fallback, nil
				}
			}
			return catalogPageSection{}, ErrCatalogSourceNotFound
		}
		return catalogPageSection{}, err
	}

	return section, nil
}

// parseCatalogSectionSort extracts the optional flat sort/order keys from a
// watchlist/favorites section config.
func parseCatalogSectionSort(config json.RawMessage) (string, string) {
	var cfg struct {
		Sort  string `json:"sort"`
		Order string `json:"order"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &cfg)
	}
	return cfg.Sort, cfg.Order
}

func normalizeCatalogSectionLibraryIDs(single *int, multiple []int) []int {
	seen := map[int]struct{}{}
	result := make([]int, 0, len(multiple)+1)
	for _, id := range multiple {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	if single != nil && *single > 0 {
		if _, ok := seen[*single]; !ok {
			result = append(result, *single)
		}
	}
	return result
}

// ParseCatalogCollectionQueryDefinition decodes a server smart collection's
// stored query_definition JSON, translating legacy section filter payloads
// (filter_type, filter_library_id, filter_library_ids) into a normalized,
// validated QueryDefinition.
func ParseCatalogCollectionQueryDefinition(config json.RawMessage) (QueryDefinition, error) {
	return parseCatalogCollectionQueryDefinition(config)
}

func parseCatalogCollectionQueryDefinition(config json.RawMessage) (QueryDefinition, error) {
	if len(bytesTrimSpace(config)) == 0 || string(bytesTrimSpace(config)) == "{}" || string(bytesTrimSpace(config)) == "null" {
		return QueryDefinition{}.Normalize(), nil
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(config, &probe); err != nil {
		return QueryDefinition{}, err
	}
	if _, ok := probe["filter_type"]; ok {
		return NormalizeLegacySectionFilter(config)
	}
	if _, ok := probe["filter_library_id"]; ok {
		return NormalizeLegacySectionFilter(config)
	}
	if _, ok := probe["filter_library_ids"]; ok {
		return NormalizeLegacySectionFilter(config)
	}

	var def QueryDefinition
	if err := json.Unmarshal(config, &def); err != nil {
		return QueryDefinition{}, err
	}
	def = def.Normalize()
	if err := def.Validate(); err != nil {
		return QueryDefinition{}, err
	}
	return def, nil
}

func bytesTrimSpace(raw []byte) []byte {
	return []byte(strings.TrimSpace(string(raw)))
}

// catalogLibraryCollectionMembership resolves how the catalog lists a library
// collection's members for the viewer, within the libraries access allows.
func (r *CatalogResolver) catalogLibraryCollectionMembership(ctx context.Context, collection *models.LibraryCollection, access AccessFilter) (LibraryCollectionMembership, error) {
	membership, err := ResolveLibraryCollectionMembership(collection, access, LibraryCollectionRatingSelection(ctx, r.ratingPolicy, collection))
	if err != nil {
		return LibraryCollectionMembership{}, fmt.Errorf("%w: library collection query_definition: %w", ErrInvalidCatalogRequest, err)
	}
	return membership, nil
}

func stripCatalogUserScope(access AccessFilter) AccessFilter {
	access.UserID = 0
	access.ProfileID = ""
	return access
}

func (r *CatalogResolver) catalogStoreForAccess(ctx context.Context, access AccessFilter) (userstore.UserStore, error) {
	if r.storeProvider == nil || access.UserID <= 0 || strings.TrimSpace(access.ProfileID) == "" {
		return nil, fmt.Errorf("%w: source %q requires active user scope", ErrInvalidCatalogRequest, "personal")
	}
	store, err := r.storeProvider.ForUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, ErrCatalogSourceNotFound
	}
	return store, nil
}

// ProfileCanAccessCollection reports whether profileID may view a personal
// collection (userstore.Collection.VisibleTo). It is the canonical check for
// both browse and preference endpoints.
func ProfileCanAccessCollection(collection *userstore.Collection, profileID string) bool {
	return collection.VisibleTo(strings.TrimSpace(profileID))
}

// PersonalListEntry pairs a list member with the timestamp it was added to
// the list (watchlist/favorites), as stored by the user store.
type PersonalListEntry struct {
	ID      string
	AddedAt string
}

// OrderPersonalListIDs returns the entry IDs, reordered by list added_at when
// that sort is requested; any other (or no) sort keeps the stored list order.
// AddedAt strings from one store share a format, so lexicographic comparison
// preserves chronology; entries with no timestamp sort last.
func OrderPersonalListIDs(entries []PersonalListEntry, qs QuerySort) []string {
	if qs.Field == "added_at" {
		asc := qs.Order == "asc"
		slices.SortStableFunc(entries, func(a, b PersonalListEntry) int {
			if (a.AddedAt == "") != (b.AddedAt == "") {
				if a.AddedAt != "" {
					return -1
				}
				return 1
			}
			cmp := strings.Compare(a.AddedAt, b.AddedAt)
			if !asc {
				cmp = -cmp
			}
			return cmp
		})
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

// watchlistVisibility builds the fully-watched-series display filter, falling
// back to a pool-backed episode repository when none was injected (mirroring
// the history path below).
func (r *CatalogResolver) watchlistVisibility() *WatchlistVisibility {
	episodes := r.episodeRepo
	if episodes == nil && r.itemRepo != nil {
		episodes = NewEpisodeRepository(r.itemRepo.pool)
	}
	return NewWatchlistVisibilityFromRepos(r.itemRepo, episodes)
}

func (r *CatalogResolver) loadPersonalSourceIDs(ctx context.Context, store userstore.UserStore, req CatalogRequest, access AccessFilter) ([]string, error) {
	profileID := access.ProfileID
	switch req.Source {
	case CatalogSourceFavorites:
		entries, err := store.ListFavorites(ctx, profileID, 10000, 0)
		if err != nil {
			return nil, err
		}
		listed := make([]PersonalListEntry, 0, len(entries))
		for _, entry := range entries {
			listed = append(listed, PersonalListEntry{ID: entry.MediaItemID, AddedAt: entry.AddedAt})
		}
		return OrderPersonalListIDs(listed, req.Query.Sort), nil
	case CatalogSourceWatchlist:
		entries, err := store.ListWatchlist(ctx, profileID, 10000, 0)
		if err != nil {
			return nil, err
		}
		entryIDs := make([]string, 0, len(entries))
		for _, entry := range entries {
			entryIDs = append(entryIDs, entry.MediaItemID)
		}
		hidden, err := r.watchlistVisibility().HiddenSeriesIDs(ctx, store, profileID, entryIDs)
		if err != nil {
			return nil, fmt.Errorf("filtering watched watchlist series: %w", err)
		}
		listed := make([]PersonalListEntry, 0, len(entries))
		for _, entry := range entries {
			if _, ok := hidden[entry.MediaItemID]; ok {
				continue
			}
			listed = append(listed, PersonalListEntry{ID: entry.MediaItemID, AddedAt: entry.AddedAt})
		}
		return OrderPersonalListIDs(listed, req.Query.Sort), nil
	default:
		return nil, fmt.Errorf("%w: source %q is not a personal source", ErrInvalidCatalogRequest, req.Source)
	}
}

func (r *CatalogResolver) loadCollectionSourceIDs(ctx context.Context, req CatalogRequest, access AccessFilter) ([]string, error) {
	items, err := r.loadCollectionSourceBaseItems(ctx, req, access)
	if err != nil {
		return nil, err
	}
	return contentIDsFromMediaItems(items), nil
}

// CollectionMembers returns a library or personal collection's title and
// the members the viewer may see: the same access-filtered items the catalog
// lists for source=library_collection or source=user_collection. A missing
// collection, or one the viewer cannot reach, is ErrCatalogSourceNotFound.
func (r *CatalogResolver) CollectionMembers(ctx context.Context, source CatalogSource, collectionID string, access AccessFilter) (string, []*models.MediaItem, error) {
	if source == CatalogSourceLibraryCollection {
		// The library-collection catalog route checks the viewer's libraries
		// before listing; loadCollectionSource checks only visibility.
		collection, err := NewLibraryCollectionRepository(r.itemRepo.pool).GetByID(ctx, collectionID)
		if err != nil || !CanAccessLibraryCollection(collection, access) {
			return "", nil, ErrCatalogSourceNotFound
		}
	}
	return r.loadCollectionSource(ctx, CatalogRequest{Source: source, CollectionID: collectionID}, access)
}

func (r *CatalogResolver) loadCollectionSourceBaseItems(ctx context.Context, req CatalogRequest, access AccessFilter) ([]*models.MediaItem, error) {
	_, items, err := r.loadCollectionSource(ctx, req, access)
	return items, err
}

func (r *CatalogResolver) loadCollectionSource(ctx context.Context, req CatalogRequest, access AccessFilter) (string, []*models.MediaItem, error) {
	switch req.Source {
	case CatalogSourceLibraryCollection:
		collectionRepo := NewLibraryCollectionRepository(r.itemRepo.pool)
		collection, err := collectionRepo.GetByID(ctx, req.CollectionID)
		if err != nil || collection.Visibility != LibraryCollectionVisibilityVisible {
			return "", nil, ErrCatalogSourceNotFound
		}
		membership, err := r.catalogLibraryCollectionMembership(ctx, collection, access)
		if err != nil {
			return "", nil, err
		}
		items, err := r.libraryCollectionViewerItems(ctx, req, access, collection, membership, collectionRepo, r.libraryCollectionDisplay(ctx, collection, access))
		if err != nil {
			return "", nil, err
		}
		return collection.Title, items, nil
	case CatalogSourceUserCollection:
		store, err := r.catalogStoreForAccess(ctx, access)
		if err != nil {
			return "", nil, err
		}
		collection, err := store.GetCollection(ctx, req.CollectionID)
		if err != nil || !ProfileCanAccessCollection(collection, access.ProfileID) {
			return "", nil, ErrCatalogSourceNotFound
		}
		access, err = r.userCollectionAccess(ctx, access, collection)
		if err != nil {
			return "", nil, err
		}
		var items []*models.MediaItem
		if IsLiveQueryType(collection.CollectionType) {
			def, err := parseCatalogCollectionQueryDefinition([]byte(collection.QueryDefinition))
			if err != nil {
				return "", nil, fmt.Errorf("%w: parsing user collection query_definition: %w", ErrInvalidCatalogRequest, err)
			}
			items, err = r.resolveCollectionQueryBaseItems(ctx, ApplySmartCollectionItemLimit(def), access)
			if err != nil {
				return "", nil, err
			}
		} else {
			collectionItems, err := store.ListCollectionItems(ctx, collection.ID)
			if err != nil {
				return "", nil, err
			}
			contentIDs := make([]string, 0, len(collectionItems))
			for _, item := range collectionItems {
				contentIDs = append(contentIDs, item.MediaItemID)
			}
			items, err = r.fetchAccessibleItemsByID(ctx, contentIDs, catalogBaseCollectionRequest(req), access)
			if err != nil {
				return "", nil, err
			}
		}
		items, err = FilterCollectionItemsByDisplayQuery(ctx, r.itemRepo.pool, items, collection.DisplayQueryDefinition, access)
		return collection.Name, items, err
	default:
		return "", nil, fmt.Errorf("%w: source %q is not a collection source", ErrInvalidCatalogRequest, req.Source)
	}
}

func catalogBaseCollectionRequest(req CatalogRequest) CatalogRequest {
	return CatalogRequest{
		Source:       req.Source,
		CollectionID: req.CollectionID,
		Limit:        req.Limit,
		Offset:       req.Offset,
		CursorPaging: req.CursorPaging, GroupByWork: req.GroupByWork, After: req.After, Seek: req.Seek,
		SkipTotal:      req.SkipTotal,
		UseSourceOrder: true,
	}
}

func contentIDsFromMediaItems(items []*models.MediaItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || strings.TrimSpace(item.ContentID) == "" {
			continue
		}
		ids = append(ids, item.ContentID)
	}
	return ids
}

func (r *CatalogResolver) fetchAccessibleItemsByID(ctx context.Context, contentIDs []string, req CatalogRequest, access AccessFilter) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}

	if isEpisodeCatalogScope(req.Query.MediaScope) {
		return EpisodesByID(ctx, r.itemRepo.pool, contentIDs, req.Query, access)
	}

	filters, earlyEmpty, err := catalogBrowseFilters(req, access)
	if err != nil {
		return nil, err
	}
	if earlyEmpty {
		return []*models.MediaItem{}, nil
	}
	filters.ContentIDs = contentIDs

	items, err := r.fetchAllBrowseCandidatesByFilters(ctx, filters)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		byID[item.ContentID] = item
	}

	ordered := make([]*models.MediaItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		item, ok := byID[contentID]
		if !ok {
			continue
		}
		ordered = append(ordered, item)
	}
	return ordered, nil
}

// EpisodesByID returns the episodes among contentIDs that def's filters and
// access admit, in contentIDs order. Episodes are not in media_items, so the
// episode query executor reads them with contentIDs as the allowed-content
// set; def's sort and limit are dropped because callers impose their own
// order. A watchlist or favorites page scoped to episodes and its row both
// decide their entries here.
func EpisodesByID(ctx context.Context, pool *pgxpool.Pool, contentIDs []string, def QueryDefinition, access AccessFilter) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}
	filterDef := def
	filterDef.Sort = QuerySort{}
	filterDef.Limit = nil

	queryAccess := access
	if access.AllowedContentIDs != nil {
		queryAccess.AllowedContentIDs = intersectContentIDs(contentIDs, access.AllowedContentIDs)
	} else {
		queryAccess.AllowedContentIDs = contentIDs
	}

	executor := newScopeQueryExecutor(pool, filterDef.MediaScope, nil)
	items, _, err := executor.Preview(ctx, filterDef, queryAccess, len(contentIDs))
	if err != nil {
		return nil, err
	}

	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		if item != nil {
			byID[item.ContentID] = item
		}
	}

	ordered := make([]*models.MediaItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		if item, ok := byID[contentID]; ok {
			ordered = append(ordered, item)
		}
	}
	return ordered, nil
}

func intersectContentIDs(ids []string, allowed []string) []string {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, id := range allowed {
		allowedSet[id] = struct{}{}
	}
	intersection := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := allowedSet[id]; ok {
			intersection = append(intersection, id)
		}
	}
	return intersection
}

func (r *CatalogResolver) fetchAllBrowseCandidates(ctx context.Context, req CatalogRequest, access AccessFilter) ([]*models.MediaItem, error) {
	filters, earlyEmpty, err := catalogBrowseFilters(req, access)
	if err != nil {
		return nil, err
	}
	if earlyEmpty {
		return []*models.MediaItem{}, nil
	}

	allItems := make([]*models.MediaItem, 0)
	page := filters
	page.Limit = 100
	page.Offset = 0
	page.Sort = "created_at"
	page.Order = "desc"

	for {
		result, err := r.browseRepo.Browse(ctx, page)
		if err != nil {
			return nil, fmt.Errorf("browsing catalog items: %w", err)
		}
		allItems = append(allItems, result.Items...)
		if len(allItems) >= result.Total || len(result.Items) == 0 {
			break
		}
		page.Offset += page.Limit
	}

	return allItems, nil
}

func (r *CatalogResolver) fetchAllSearchCandidates(ctx context.Context, req CatalogRequest, access AccessFilter) ([]*models.MediaItem, error) {
	searchAccess, itemTypes, earlyEmpty := catalogSearchAccess(req, access)
	if earlyEmpty {
		return []*models.MediaItem{}, nil
	}

	_, total, err := r.itemRepo.Search(ctx, req.SearchQuery, itemTypes, 1, 0, searchAccess)
	if err != nil {
		return nil, fmt.Errorf("counting catalog search results: %w", err)
	}
	if total == 0 {
		return []*models.MediaItem{}, nil
	}

	items := make([]*models.MediaItem, 0, total)
	for offset := 0; offset < total; offset += 100 {
		limit := min(100, total-offset)
		page, _, err := r.itemRepo.Search(ctx, req.SearchQuery, itemTypes, limit, offset, searchAccess)
		if err != nil {
			return nil, fmt.Errorf("searching catalog items: %w", err)
		}
		items = append(items, page...)
	}

	return items, nil
}

// catalogSearchAccess narrows the viewer's access to the request's libraries
// for a search, and returns the item types to search. The bool reports that
// no requested library is accessible, so the search can return empty.
func catalogSearchAccess(req CatalogRequest, access AccessFilter) (AccessFilter, []string, bool) {
	allowedLibraryIDs, earlyEmpty := access.LibraryScope(req.Query.LibraryIDs)
	if earlyEmpty {
		return AccessFilter{}, nil, true
	}

	// The viewer's user and profile carry through so personalized sorts and
	// rules (plays, date viewed, watched) resolve against that profile's
	// history, as the request was validated for in Resolve.
	searchAccess := AccessFilter{
		AllowedLibraryIDs:  allowedLibraryIDs,
		DisabledLibraryIDs: slices.Clone(access.DisabledLibraryIDs),
		MaturityLimits:     access.MaturityLimits,
		UserID:             access.UserID,
		ProfileID:          access.ProfileID,
	}

	scope := req.Query.MediaScope
	if req.SearchMediaScope != "" {
		scope = req.SearchMediaScope
	}
	return searchAccess, MediaScopeItemTypes(scope), false
}

func catalogBrowseFilters(req CatalogRequest, access AccessFilter) (BrowseFilters, bool, error) {
	allowedLibraryIDs, earlyEmpty := access.LibraryScope(req.Query.LibraryIDs)
	if earlyEmpty {
		return BrowseFilters{}, true, nil
	}

	filters := BrowseFilters{
		// BrowseFilters.Type accepts a comma-separated type list, so group
		// scopes like "video" expand here rather than leaking downstream.
		Type:               strings.Join(MediaScopeItemTypes(req.Query.MediaScope), ","),
		NamePrefix:         req.NamePrefix,
		DisabledLibraryIDs: slices.Clone(access.DisabledLibraryIDs),
		// The ceiling string and the unrated-content policy are one boundary:
		// carrying the string without the flag silently ignores
		// access.unrated_content on every browse, facet and filter read.
		MaturityLimits: access.MaturityLimits,
	}
	applyCatalogBrowseOverlayRules(&filters, req.Query)

	if len(allowedLibraryIDs) == 1 {
		filters.LibraryID = allowedLibraryIDs[0]
	} else if len(allowedLibraryIDs) > 1 {
		filters.LibraryIDs = allowedLibraryIDs
	} else if access.AllowedLibraryIDs != nil && len(req.Query.LibraryIDs) == 0 {
		filters.LibraryIDs = []int{}
	}

	return filters, false, nil
}

func applyCatalogBrowseOverlayRules(filters *BrowseFilters, def QueryDefinition) {
	if filters == nil {
		return
	}

	for _, group := range def.Groups {
		for _, rule := range group.Rules {
			switch rule.Field {
			case "genre":
				if filters.Genre == "" && rule.Op == "contains" {
					if value, ok := catalogStringValue(rule.Value); ok {
						filters.Genre = value
					}
				}
			case "status":
				if filters.Status == "" && rule.Op == "is" {
					if value, ok := catalogStringValue(rule.Value); ok {
						filters.Status = value
					}
				}
			case "content_rating":
				if rule.Op == "is" {
					if value, ok := catalogStringValue(rule.Value); ok && value != "" {
						filters.ContentRating = append(filters.ContentRating, value)
					}
				}
			case "year":
				switch rule.Op {
				case "between":
					if values := catalogIntValues(rule.Value); len(values) >= 2 {
						if filters.YearMin == 0 || values[0] > filters.YearMin {
							filters.YearMin = values[0]
						}
						if filters.YearMax == 0 || values[1] < filters.YearMax {
							filters.YearMax = values[1]
						}
					}
				case "gte", "gt", "is":
					if value, ok := catalogIntValue(rule.Value); ok {
						if rule.Op == "gt" {
							value++
						}
						if filters.YearMin == 0 || value > filters.YearMin {
							filters.YearMin = value
						}
						if rule.Op == "is" && (filters.YearMax == 0 || value < filters.YearMax) {
							filters.YearMax = value
						}
					}
				case "lte", "lt":
					if value, ok := catalogIntValue(rule.Value); ok {
						if rule.Op == "lt" {
							value--
						}
						if filters.YearMax == 0 || value < filters.YearMax {
							filters.YearMax = value
						}
					}
				}
			}
		}
	}

	if len(filters.ContentRating) > 1 {
		filters.ContentRating = slices.Compact(filters.ContentRating)
	}
}

func filterCatalogItems(items []*models.MediaItem, def QueryDefinition) []*models.MediaItem {
	filtered := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		if !MediaScopeMatchesItemType(def.MediaScope, item.Type) {
			continue
		}
		if catalogDefinitionMatchesItem(item, def) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func filterCatalogSearchItems(items []*models.MediaItem, raw string) []*models.MediaItem {
	query := strings.TrimSpace(raw)
	if query == "" {
		return items
	}

	parsed := parseSearchQuery(query)
	needle := normalizeTitleForComparison(firstNonEmptySearchValue(parsed.Text, query))
	tokens := strings.Fields(needle)
	if len(tokens) == 0 {
		return items
	}

	filtered := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		haystack := normalizeTitleForComparison(strings.Join([]string{
			item.Title,
			item.SortTitle,
			item.OriginalTitle,
			item.Overview,
		}, " "))
		matched := true
		for _, token := range tokens {
			if !strings.Contains(haystack, token) {
				matched = false
				break
			}
		}
		if matched {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 && len(items) > 0 && eligibleForFuzzy(parsed) {
		// The strict per-token substring filter erases the repo layer's
		// typo-tolerant (trigram) matches: a misspelled token is never a
		// substring of the titles it fuzzy-matched, so a typo query that
		// found results via the fuzzy fallback would be filtered to zero here
		// while the plain search box shows matches. When a fuzzy-eligible
		// query would be emptied entirely, trust the repo's relevance
		// ordering instead.
		return items
	}
	return filtered
}

// filterCatalogNamePrefix is the in-memory form of sortTitlePrefixCondition:
// it matches the sort title, falling back to title when sort_title is empty,
// so offset and cursor pages agree on which letter an item belongs to. A
// prefix of LetterOther keeps the titles the letter index files under it.
func filterCatalogNamePrefix(items []*models.MediaItem, raw string) []*models.MediaItem {
	prefix := strings.ToLower(strings.TrimSpace(raw))
	if prefix == "" {
		return items
	}
	matches := func(key string) bool { return strings.HasPrefix(strings.ToLower(key), prefix) }
	if prefix == LetterOther {
		matches = func(key string) bool { return letterOf(key) == LetterOther }
	}

	filtered := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		// Trim spaces only, as SQL BTRIM does in sortTitleKeyExpr.
		key := strings.Trim(item.SortTitle, " ")
		if key == "" {
			key = item.Title
		}
		if matches(key) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func catalogStringValue(value any) (string, bool) {
	str, ok := value.(string)
	if !ok {
		return "", false
	}
	str = strings.TrimSpace(str)
	return str, str != ""
}

func catalogIntValue(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float32:
		return int(v), true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

func catalogIntValues(value any) []int {
	values, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]int, 0, len(values))
	for _, entry := range values {
		if normalized, ok := catalogIntValue(entry); ok {
			result = append(result, normalized)
		}
	}
	return result
}

func catalogDefinitionMatchesItem(item *models.MediaItem, def QueryDefinition) bool {
	matchMode := def.Match
	if matchMode == "" {
		matchMode = "all"
	}

	matches := 0
	for _, group := range def.Groups {
		if catalogGroupMatchesItem(item, group) {
			matches++
			if matchMode == "any" {
				return true
			}
		} else if matchMode == "all" {
			return false
		}
	}

	if matchMode == "any" {
		return matches > 0
	}
	return true
}

func catalogGroupMatchesItem(item *models.MediaItem, group QueryGroup) bool {
	matchMode := group.Match
	if matchMode == "" {
		matchMode = "all"
	}

	matches := 0
	for _, rule := range group.Rules {
		if catalogRuleMatchesItem(item, rule) {
			matches++
			if matchMode == "any" {
				return true
			}
		} else if matchMode == "all" {
			return false
		}
	}

	if matchMode == "any" {
		return matches > 0
	}
	return true
}

func catalogRuleMatchesItem(item *models.MediaItem, rule QueryRule) bool {
	switch rule.Field {
	case "type":
		return compareCatalogString(item.Type, rule.Op, rule.Value)
	case "genre":
		return compareCatalogStringSlice(item.Genres, rule.Op, rule.Value)
	case "studio":
		return compareCatalogStringSlice(item.Studios, rule.Op, rule.Value)
	case "network":
		return compareCatalogStringSlice(item.Networks, rule.Op, rule.Value)
	case "country":
		return compareCatalogStringSlice(item.Countries, rule.Op, rule.Value)
	case ruleFieldKeyword:
		return compareCatalogStringSlice(item.Keywords, rule.Op, rule.Value)
	case "original_language":
		return compareCatalogString(item.OriginalLanguage, rule.Op, rule.Value)
	case "content_rating":
		return compareCatalogString(item.ContentRating, rule.Op, rule.Value)
	case "status":
		return compareCatalogString(item.Status, rule.Op, rule.Value)
	case "year":
		return compareCatalogNumeric(float64(item.Year), rule.Op, rule.Value)
	case "rating_imdb":
		if item.RatingIMDB == nil {
			return false
		}
		return compareCatalogNumeric(*item.RatingIMDB, rule.Op, rule.Value)
	case querySortTitle:
		return compareCatalogText(item.Title, rule.Op, rule.Value)
	case ruleFieldDecade:
		start, ok := decadeStart(rule.Value)
		if !ok {
			return false
		}
		inDecade := item.Year >= start && item.Year <= start+9
		if rule.Op == "is" {
			return inDecade
		}
		return !inDecade
	case querySortRuntime:
		if item.Runtime <= 0 {
			return false
		}
		return compareCatalogNumeric(float64(item.Runtime), rule.Op, rule.Value)
	case querySortRatingTMDb:
		if item.RatingTMDB == nil {
			return false
		}
		return compareCatalogNumeric(*item.RatingTMDB, rule.Op, rule.Value)
	case querySortRatingRTCritic:
		if item.RatingRTCritic == nil {
			return false
		}
		return compareCatalogNumeric(float64(*item.RatingRTCritic), rule.Op, rule.Value)
	case querySortRatingRTAudience:
		if item.RatingRTAudience == nil {
			return false
		}
		return compareCatalogNumeric(float64(*item.RatingRTAudience), rule.Op, rule.Value)
	case "added_at":
		addedAt := item.CreatedAt
		if item.AddedAt != nil {
			addedAt = *item.AddedAt
		}
		return compareCatalogTime(addedAt, rule.Op, rule.Value)
	case "release_date":
		releaseDate := catalogItemReleaseDate(item)
		if releaseDate == "" {
			return false
		}
		return compareCatalogStringDate(releaseDate, rule.Op, rule.Value)
	default:
		return false
	}
}

func compareCatalogString(actual, op string, value any) bool {
	expected := strings.TrimSpace(strings.ToLower(fmt.Sprint(value)))
	actual = strings.TrimSpace(strings.ToLower(actual))

	switch op {
	case "is":
		return actual == expected
	case "is_not":
		return actual != expected
	default:
		return false
	}
}

func compareCatalogStringSlice(actual []string, op string, value any) bool {
	expected := strings.TrimSpace(strings.ToLower(fmt.Sprint(value)))
	found := false
	for _, entry := range actual {
		if strings.TrimSpace(strings.ToLower(entry)) == expected {
			found = true
			break
		}
	}

	switch op {
	case "contains", "is":
		return found
	case "is_not":
		return !found
	default:
		return false
	}
}

func compareCatalogNumeric(actual float64, op string, value any) bool {
	switch op {
	case "is":
		expected, ok := catalogFloat(value)
		return ok && actual == expected
	case "is_not":
		expected, ok := catalogFloat(value)
		return ok && actual != expected
	case "gt":
		expected, ok := catalogFloat(value)
		return ok && actual > expected
	case "gte":
		expected, ok := catalogFloat(value)
		return ok && actual >= expected
	case "lt":
		expected, ok := catalogFloat(value)
		return ok && actual < expected
	case "lte":
		expected, ok := catalogFloat(value)
		return ok && actual <= expected
	case "between":
		values, ok := catalogFloatRange(value)
		return ok && actual >= values[0] && actual <= values[1]
	default:
		return false
	}
}

func compareCatalogStringDate(actual, op string, value any) bool {
	actualTime, err := time.Parse("2006-01-02", actual)
	if err != nil {
		return false
	}
	if op == ruleOpNotInLast {
		cutoff, ok := catalogSpanCutoff(value, time.Now().UTC())
		return ok && actualTime.Before(catalogDateOnly(cutoff))
	}

	switch op {
	case "gt", "gte", "lt", "lte", "between", "is", "is_not", "in_last":
	default:
		return false
	}

	if op == "in_last" {
		duration, ok := catalogStringValue(value)
		if !ok {
			return false
		}
		spec, err := parseDurationSpec(duration)
		if err != nil {
			return false
		}
		cutoff := catalogDateOnly(spec.cutoffTime(time.Now().UTC()))
		return !actualTime.Before(cutoff)
	}

	if op == "between" {
		values, ok := catalogStringRange(value)
		if !ok {
			return false
		}
		start, err := time.Parse("2006-01-02", values[0])
		if err != nil {
			return false
		}
		end, err := time.Parse("2006-01-02", values[1])
		if err != nil {
			return false
		}
		return !actualTime.Before(start) && !actualTime.After(end)
	}

	expected := strings.TrimSpace(fmt.Sprint(value))
	expectedTime, err := time.Parse("2006-01-02", expected)
	if err != nil {
		return false
	}

	switch op {
	case "is":
		return actualTime.Equal(expectedTime)
	case "is_not":
		return !actualTime.Equal(expectedTime)
	case "gt":
		return actualTime.After(expectedTime)
	case "gte":
		return actualTime.After(expectedTime) || actualTime.Equal(expectedTime)
	case "lt":
		return actualTime.Before(expectedTime)
	case "lte":
		return actualTime.Before(expectedTime) || actualTime.Equal(expectedTime)
	default:
		return false
	}
}

func compareCatalogTime(actual time.Time, op string, value any) bool {
	if actual.IsZero() {
		return false
	}
	if op == ruleOpNotInLast {
		cutoff, ok := catalogSpanCutoff(value, time.Now())
		return ok && actual.Before(cutoff)
	}

	switch op {
	case "gt", "gte", "lt", "lte", "between", "in_last":
	default:
		return false
	}

	if op == "in_last" {
		duration, ok := catalogStringValue(value)
		if !ok {
			return false
		}
		spec, err := parseDurationSpec(duration)
		if err != nil {
			return false
		}
		return !actual.Before(spec.cutoffTime(time.Now()))
	}

	if op == "between" {
		values, ok := catalogStringRange(value)
		if !ok {
			return false
		}
		start, ok := catalogTimeValue(values[0])
		if !ok {
			return false
		}
		end, ok := catalogTimeValue(values[1])
		if !ok {
			return false
		}
		return !actual.Before(start) && !actual.After(end)
	}

	expected, ok := catalogTimeValue(value)
	if !ok {
		return false
	}

	switch op {
	case "gt":
		return actual.After(expected)
	case "gte":
		return actual.After(expected) || actual.Equal(expected)
	case "lt":
		return actual.Before(expected)
	case "lte":
		return actual.Before(expected) || actual.Equal(expected)
	default:
		return false
	}
}

func catalogTimeValue(value any) (time.Time, bool) {
	switch v := value.(type) {
	case time.Time:
		return v, !v.IsZero()
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return time.Time{}, false
		}
		if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			return parsed, true
		}
		if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
			return parsed, true
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

func catalogDateOnly(value time.Time) time.Time {
	utc := value.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
}

func catalogFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func catalogFloatRange(value any) ([2]float64, bool) {
	switch v := value.(type) {
	case []any:
		if len(v) != 2 {
			return [2]float64{}, false
		}
		start, ok := catalogFloat(v[0])
		if !ok {
			return [2]float64{}, false
		}
		end, ok := catalogFloat(v[1])
		if !ok {
			return [2]float64{}, false
		}
		return [2]float64{start, end}, true
	default:
		return [2]float64{}, false
	}
}

func catalogStringRange(value any) ([2]string, bool) {
	switch v := value.(type) {
	case []any:
		if len(v) != 2 {
			return [2]string{}, false
		}
		return [2]string{fmt.Sprint(v[0]), fmt.Sprint(v[1])}, true
	default:
		return [2]string{}, false
	}
}

// catalogSpanCutoff reads a not_in_last span ("30d") as the moment it starts,
// counted back from now.
func catalogSpanCutoff(value any, now time.Time) (time.Time, bool) {
	duration, ok := catalogStringValue(value)
	if !ok {
		return time.Time{}, false
	}
	spec, err := parseDurationSpec(duration)
	if err != nil {
		return time.Time{}, false
	}
	return spec.cutoffTime(now), true
}

// compareCatalogText mirrors the title rule in SQL: a case-insensitive match
// of the whole value or part of it.
func compareCatalogText(actual, op string, value any) bool {
	expectedText, ok := value.(string)
	if !ok {
		return false
	}
	expected := strings.ToLower(strings.TrimSpace(expectedText))
	actual = strings.ToLower(strings.TrimSpace(actual))

	switch op {
	case "is":
		return actual == expected
	case "is_not":
		return actual != expected
	case "contains":
		return strings.Contains(actual, expected)
	case ruleOpNotContains:
		return !strings.Contains(actual, expected)
	case ruleOpBeginsWith:
		return strings.HasPrefix(actual, expected)
	case ruleOpEndsWith:
		return strings.HasSuffix(actual, expected)
	default:
		return false
	}
}

func catalogItemReleaseDate(item *models.MediaItem) string {
	if item.ReleaseDate != nil && strings.TrimSpace(*item.ReleaseDate) != "" {
		return strings.TrimSpace(*item.ReleaseDate)
	}
	if item.FirstAirDate != nil {
		return strings.TrimSpace(*item.FirstAirDate)
	}
	return ""
}

func sortCatalogItems(items []*models.MediaItem, sortConfig QuerySort) {
	slices.SortStableFunc(items, func(a, b *models.MediaItem) int {
		if a == nil && b == nil {
			return 0
		}
		if a == nil {
			return 1
		}
		if b == nil {
			return -1
		}

		direction := 1
		if sortConfig.Order == "desc" {
			direction = -1
		}

		switch sortConfig.Field {
		case "title":
			left := strings.ToLower(firstNonEmptySearchValue(a.SortTitle, a.Title))
			right := strings.ToLower(firstNonEmptySearchValue(b.SortTitle, b.Title))
			if left == right {
				left = strings.ToLower(a.Title)
				right = strings.ToLower(b.Title)
			}
			if cmp := strings.Compare(left, right); cmp != 0 {
				return cmp * direction
			}
		case "year":
			if a.Year != b.Year {
				if a.Year < b.Year {
					return -1 * direction
				}
				return 1 * direction
			}
		case "rating_imdb":
			left := -1.0
			right := -1.0
			if a.RatingIMDB != nil {
				left = *a.RatingIMDB
			}
			if b.RatingIMDB != nil {
				right = *b.RatingIMDB
			}
			if left != right {
				if left < right {
					return -1 * direction
				}
				return 1 * direction
			}
		case "release_date":
			left := catalogItemReleaseDate(a)
			right := catalogItemReleaseDate(b)
			if left != right {
				return strings.Compare(left, right) * direction
			}
		case "last_air_date":
			var left, right string
			if a.LastAirDate != nil {
				left = strings.TrimSpace(*a.LastAirDate)
			}
			if b.LastAirDate != nil {
				right = strings.TrimSpace(*b.LastAirDate)
			}
			if left == "" && right != "" {
				return 1
			}
			if left != "" && right == "" {
				return -1
			}
			if left != right {
				return strings.Compare(left, right) * direction
			}
		case "added_at":
			left := a.CreatedAt
			right := b.CreatedAt
			if a.AddedAt != nil {
				left = *a.AddedAt
			}
			if b.AddedAt != nil {
				right = *b.AddedAt
			}
			if !left.Equal(right) {
				if left.Before(right) {
					return -1 * direction
				}
				return 1 * direction
			}
		}

		return strings.Compare(a.ContentID, b.ContentID)
	})
}

func paginateCatalogItems(items []*models.MediaItem, offset, limit int) []*models.MediaItem {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []*models.MediaItem{}
	}
	if limit <= 0 {
		limit = 20
	}

	end := min(len(items), offset+limit)
	return append([]*models.MediaItem(nil), items[offset:end]...)
}

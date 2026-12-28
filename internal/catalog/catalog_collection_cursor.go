package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var ErrCatalogCursorChanged = errors.New("catalog source changed during pagination")

// CollectionCursor fences only the selected collection's definition and
// membership. It does not invalidate a live tuple when unrelated catalog data
// or viewer progress changes.
type CollectionCursor struct {
	ID       string                            `json:"id"`
	Revision int64                             `json:"revision"`
	Position *userstore.CollectionItemPosition `json:"position,omitempty"`
}

type collectionPageReader func(context.Context, string, userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error)
type collectionRevisionReader func(context.Context, string) (int64, error)

func collectionFence(ctx context.Context, req CatalogRequest, revision collectionRevisionReader) (int64, error) {
	current, err := revision(ctx, req.CollectionID)
	if err != nil {
		if errors.Is(err, ErrLibraryCollectionNotFound) || errors.Is(err, userstore.ErrCollectionNotFound) {
			if req.After != nil {
				return 0, ErrCatalogCursorChanged
			}
			return 0, ErrCatalogSourceNotFound
		}
		return 0, err
	}
	if req.After != nil {
		c := req.After.Collection
		if c == nil || c.ID != req.CollectionID || c.Revision != current {
			return 0, ErrCatalogCursorChanged
		}
	}
	return current, nil
}

// The two revision reads deliberately bracket all parent/access, query and
// hydration reads. Source mutations advance a monotonic revision in their own
// transaction. Thus a mutation visible anywhere inside this interval must be
// visible to the final primary-database read, and its page is discarded. A
// mutation committed after this check is detected by the next continuation.
// This is optimistic validation, not a claim of a retained snapshot. Both reads
// must use the authoritative primary (never a lagging read replica).
func finishCollectionCursor(ctx context.Context, req CatalogRequest, revision int64, read collectionRevisionReader, result *CatalogResult, err error) (*CatalogResult, error) {
	if err != nil {
		if errors.Is(err, userstore.ErrCollectionChanged) {
			return nil, ErrCatalogCursorChanged
		}
		return nil, err
	}
	current, err := read(ctx, req.CollectionID)
	if err != nil {
		if errors.Is(err, ErrLibraryCollectionNotFound) || errors.Is(err, userstore.ErrCollectionNotFound) {
			return nil, ErrCatalogCursorChanged
		}
		return nil, err
	}
	if current != revision {
		return nil, ErrCatalogCursorChanged
	}
	result.CursorScope = &QueryCursor{Collection: &CollectionCursor{ID: req.CollectionID, Revision: revision}}
	if result.Next != nil {
		if result.Next.Collection == nil {
			result.Next.Collection = &CollectionCursor{}
		}
		result.Next.Collection.ID = req.CollectionID
		result.Next.Collection.Revision = revision
	}
	return result, nil
}

func (r *CatalogResolver) resolveLibraryCollectionCursor(ctx context.Context, req CatalogRequest, access AccessFilter, repo *LibraryCollectionRepository) (*CatalogResult, error) {
	revision, err := collectionFence(ctx, req, repo.CollectionRevision)
	if err != nil {
		return nil, err
	}
	collection, err := repo.GetByID(ctx, req.CollectionID)
	if err != nil || !CanAccessLibraryCollection(collection, access) {
		return nil, ErrCatalogSourceNotFound
	}
	result, err := r.resolveCollectionWithEffectiveSort(ctx, req, access, userstore.CollectionKindLibrary, collection.ID, collection.SortConfig, collectionOwnSort(collection.CollectionType, collection.QueryDefinition), func(effective CatalogRequest) (*CatalogResult, error) {
		membership, err := r.catalogLibraryCollectionMembership(ctx, collection, access)
		if err != nil {
			return nil, err
		}
		if membership.OutOfScope {
			return &CatalogResult{Items: []*models.MediaItem{}, TotalExact: true}, nil
		}
		display := r.libraryCollectionDisplay(ctx, collection, access)
		if membership.Live {
			if len(effective.Query.LibraryIDs) == 0 && r.isHiddenOwnFallback(ctx, collection, effective.Query.Sort) {
				// The fallback keeps the libraries the query names, so date
				// added reads the date each title entered them, as the query's
				// own listing does. A sort someone chose reads the catalog dates.
				effective.Query.LibraryIDs = membership.Query.LibraryIDs
			}
			return r.resolveSmartCollectionCursorWithDisplay(ctx, effective, access, membership.Query, display)
		}
		return r.resolveLibraryMembershipQueryCursor(ctx, effective, access, display)
	})
	return finishCollectionCursor(ctx, req, revision, repo.CollectionRevision, result, err)
}

func (r *CatalogResolver) resolveUserCollectionCursor(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	store, err := r.catalogStoreForAccess(ctx, access)
	if err != nil {
		return nil, err
	}
	pager, ok := store.(userstore.CollectionItemsPager)
	if !ok {
		return nil, userstore.ErrCollectionPagingUnsupported
	}
	revision, err := collectionFence(ctx, req, pager.CollectionRevision)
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
	result, err := r.resolveCollectionWithEffectiveSort(ctx, req, access, userstore.CollectionKindUser, collection.ID, []byte(collection.SortConfig), collectionOwnSort(collection.CollectionType, []byte(collection.QueryDefinition)), func(effective CatalogRequest) (*CatalogResult, error) {
		sqlState := userstore.HasCatalogSQLState(store)
		if !sqlState {
			if effective.GroupByWork {
				return nil, ErrCatalogStorageUnsupported
			}
			var display QueryDefinition
			if collection.DisplayQueryDefinition != "" {
				if err := json.Unmarshal([]byte(collection.DisplayQueryDefinition), &display); err != nil {
					return nil, err
				}
			}
			if effective.Query.IsPersonalized() || display.IsPersonalized() {
				return nil, fmt.Errorf("%w: selected user store does not support personalized catalog SQL", ErrCatalogStorageUnsupported)
			}
		}
		if IsLiveQueryType(collection.CollectionType) {
			def, err := parseCatalogCollectionQueryDefinition([]byte(collection.QueryDefinition))
			if err != nil {
				return nil, err
			}
			if !sqlState && def.IsPersonalized() {
				return nil, fmt.Errorf("%w: selected user store does not support personalized catalog SQL", ErrCatalogStorageUnsupported)
			}
			return r.resolveSmartCollectionCursorWithDisplay(ctx, effective, access, def, collection.DisplayQueryDefinition)
		}
		if sqlState {
			return r.resolvePersonalMembershipQueryCursor(ctx, effective, access, collection.DisplayQueryDefinition)
		}
		return r.resolveManualCollectionCursor(ctx, effective, access, revision, pager.ListCollectionItemsPage, collection.DisplayQueryDefinition)
	})
	return finishCollectionCursor(ctx, req, revision, pager.CollectionRevision, result, err)
}

func (r *CatalogResolver) resolveSmartCollectionCursorWithDisplay(ctx context.Context, req CatalogRequest, access AccessFilter, def QueryDefinition, display string) (*CatalogResult, error) {
	baseAccess := access
	if req.Source == CatalogSourceLibraryCollection {
		baseAccess = stripCatalogUserScope(access)
		if err := def.ValidateWithOptions(false, false); err != nil {
			return nil, fmt.Errorf("%w: library collection definition: %w", ErrInvalidCatalogRequest, err)
		}
	} else if err := r.requireQueryStore(ctx, def, baseAccess); err != nil {
		return nil, err
	}

	def = ApplySmartCollectionItemLimit(def)
	if merged, ok, err := r.libraryDisplayQuery(ctx, req, def, display, access); err != nil {
		return nil, err
	} else if ok {
		def, baseAccess, display = merged, access, ""
		if isEpisodeCatalogScope(def.MediaScope) && !catalogRequestHasOverlay(req) {
			return r.resolveMergedEpisodeCursor(ctx, req, def, access)
		}
	}
	if !catalogRequestHasOverlay(req) && strings.TrimSpace(display) == "" {
		after := req.After
		if after != nil && len(after.Keys) == 0 {
			after = nil
		}
		return r.resolveQuerySource(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: def, Limit: req.Limit, CursorPaging: true, GroupByWork: req.GroupByWork, After: after, Seek: req.Seek, SkipTotal: req.SkipTotal, SnapshotAt: req.SnapshotAt}, baseAccess)
	}
	base := r.queryExecutorForScope(def.MediaScope, req.SnapshotAt)
	predicate, args, err := listedDefinitionPredicate(ctx, base, def, baseAccess)
	if err != nil {
		return nil, err
	}
	overlay := req.Query
	if overlay.Sort.Field == "" {
		overlay.Sort = def.Sort
	}
	if req.Source == CatalogSourceLibraryCollection && !catalogRequestHasOverlay(req) {
		// Only display brings a request without a sort, filter or search here.
		// Without display it lists def itself, whose own sort reads the date
		// each title entered def's libraries; keep that order.
		overlay.LibraryIDs = def.LibraryIDs
	}
	if err := r.requireQueryStore(ctx, overlay, access); err != nil {
		return nil, err
	}
	executor := r.queryExecutorForScope(overlay.MediaScope, req.SnapshotAt)
	if overlay.MediaScope == "" {
		executor.Scope = def.MediaScope
	}
	executor.SourceWhere = predicate
	executor.SourceArgs = args
	if err := r.applyCollectionDisplayPredicate(ctx, executor, predicate, display, access); err != nil {
		return nil, err
	}

	return resolveCollectionExecutorCursor(ctx, executor, req, overlay, access)
}

// resolveMergedEpisodeCursor pages an episode collection's libraryDisplayQuery
// as previewQuerySource would, with a source that keeps its jumps off
// episode_catalog_entries, which is slow for a mostly watched collection.
func (r *CatalogResolver) resolveMergedEpisodeCursor(ctx context.Context, req CatalogRequest, def QueryDefinition, access AccessFilter) (*CatalogResult, error) {
	snapshot := time.Now()
	if req.SnapshotAt != nil {
		snapshot = *req.SnapshotAt
	}
	executor := r.queryExecutorForScope(def.MediaScope, &snapshot)
	executor.SourceWhere = cursorTruePredicate
	if req.SnapshotAt != nil {
		executor.SeekAnchors = r.seekAnchors
	}
	result, err := resolveCollectionExecutorCursor(ctx, executor, req, def, access)
	if err != nil {
		return nil, err
	}
	result.SnapshotAt = snapshot
	return result, nil
}

// libraryDisplayQuery is the one query that lists what the viewer in access
// sees of an uncapped server collection, def less what display hides. The
// caller reads it like any smart collection's, but with the viewer's watch
// state. It reports false when the members have to be picked first.
func (r *CatalogResolver) libraryDisplayQuery(ctx context.Context, req CatalogRequest, def QueryDefinition, display string, access AccessFilter) (QueryDefinition, bool, error) {
	if req.Source != CatalogSourceLibraryCollection || display == "" {
		return def, false, nil
	}
	filter, err := displayFilterDefinition(display)
	if err != nil {
		return def, false, err
	}
	merged, ok := withDisplayRules(def, filter)
	if !ok {
		return def, false, nil
	}
	return merged, true, r.requireQueryStore(ctx, merged, access)
}

// The inner SELECT is evaluated by PostgreSQL; it never transfers or retains
// the full source membership in the API process. Keeping its ORDER/LIMIT inside
// the membership predicate preserves capped smart-source semantics for overlays.
func collectionDefinitionPredicate(executor *QueryExecutor, def QueryDefinition, access AccessFilter) (string, []any, error) {
	plan, err := executor.buildPreviewPagePlan(def, access, 1, 0)
	if err != nil {
		return "", nil, err
	}
	args := append([]any{}, plan.cteArgs...)
	args = append(args, plan.args...)
	args = append(args, plan.sortArgs...)
	prefix := ""
	if len(plan.ctes) > 0 {
		prefix = "WITH " + strings.Join(plan.ctes, ",\n") + "\n"
	}
	query := prefix + "SELECT mi.content_id " + plan.fromClausePaged + " " + plan.whereClause + " " + plan.orderBy
	if def.Limit != nil {
		args = append(args, *def.Limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	return "mi.content_id IN (" + query + ")", args, nil
}

// listedDefinitionPredicate is collectionDefinitionPredicate, listing def's
// matches first where that reads less (listingMatches).
func listedDefinitionPredicate(ctx context.Context, executor *QueryExecutor, def QueryDefinition, access AccessFilter) (string, []any, error) {
	rows := maxListingRows
	if def.Limit != nil {
		rows = *def.Limit
	}
	executor, err := executor.listingMatches(ctx, def, access, rows, 0)
	if err != nil {
		return "", nil, err
	}
	return collectionDefinitionPredicate(executor, def, access)
}

func (r *CatalogResolver) resolveManualCollectionCursor(ctx context.Context, req CatalogRequest, access AccessFilter, revision int64, read collectionPageReader, display string) (*CatalogResult, error) {
	if req.Limit < 1 || req.Limit > 200 {
		return nil, fmt.Errorf("%w: collection page limit must be between 1 and 200", ErrInvalidCatalogRequest)
	}
	if req.Seek != nil && *req.Seek != 0 {
		return nil, fmt.Errorf("%w: manual collection jumps are not supported by the selected user store", ErrCatalogStorageUnsupported)
	}
	if req.Query.Sort.Field != "" {
		return nil, fmt.Errorf("%w: personal collection sorting requires selected-store membership SQL", ErrCatalogStorageUnsupported)
	}
	if req.Query.Limit != nil {
		if consumedLimit := *req.Query.Limit; consumedLimit < 1 {
			return nil, fmt.Errorf("%w: collection limit must be positive", ErrInvalidCatalogRequest)
		}
	}
	var position *userstore.CollectionItemPosition
	consumed := 0
	if req.After != nil {
		position = req.After.Collection.Position
		consumed = req.After.Consumed
	}
	if req.Query.Limit != nil {
		if consumed >= *req.Query.Limit {
			return &CatalogResult{Items: []*models.MediaItem{}}, nil
		}
		req.Limit = min(req.Limit, *req.Query.Limit-consumed)
	}
	result := &CatalogResult{Items: []*models.MediaItem{}}
	// Bounded work even if most collection members are inaccessible. A partial
	// page can continue from the last inspected tuple without exposing hidden IDs
	// outside the signed cursor envelope.
	const maxBatches = 10
	for range maxBatches {
		page, err := read(ctx, req.CollectionID, userstore.CollectionItemsPageOptions{Limit: 200, After: position, Revision: revision})
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(page.Items))
		for i, item := range page.Items {
			ids[i] = item.MediaItemID
		}
		if access.AllowedContentIDs != nil {
			ids = intersectContentIDs(ids, access.AllowedContentIDs)
		}
		visible, err := r.collectionVisibleBatch(ctx, ids, req, access)
		if err != nil {
			return nil, err
		}
		visible, err = FilterCollectionItemsByDisplayQuery(ctx, r.itemRepo.pool, visible, display, access)
		if err != nil {
			return nil, err
		}
		byID := make(map[string]*models.MediaItem, len(visible))
		for _, item := range visible {
			byID[item.ContentID] = item
		}
		for _, membership := range page.Items {
			item := byID[membership.MediaItemID]
			if item != nil && len(result.Items) == req.Limit {
				if req.Query.Limit != nil && consumed+len(result.Items) >= *req.Query.Limit {
					return result, nil
				}
				result.HasMore = true
				result.Next = &QueryCursor{Consumed: consumed + len(result.Items), Collection: &CollectionCursor{Position: position}}
				return result, nil
			}
			position = &userstore.CollectionItemPosition{Position: membership.Position, MediaItemID: membership.MediaItemID}
			if item != nil {
				result.Items = append(result.Items, item)
			}
		}
		if !page.HasMore {
			return result, nil
		}
	}
	result.HasMore = true
	result.Next = &QueryCursor{Consumed: consumed + len(result.Items), Collection: &CollectionCursor{Position: position}}
	return result, nil
}

// The membership predicate remains in PostgreSQL, so arbitrary structured
// filters and sorting do not materialize a collection's IDs in the API process.
func (r *CatalogResolver) resolveLibraryMembershipQueryCursor(ctx context.Context, req CatalogRequest, access AccessFilter, display string) (*CatalogResult, error) {
	if err := r.requireQueryStore(ctx, req.Query, access); err != nil {
		return nil, err
	}
	executor := r.queryExecutorForScope(req.Query.MediaScope, req.SnapshotAt)
	executor.SourceArgs = []any{req.CollectionID}
	if req.Query.Sort.Field == "" {
		applyCollectionPositionOrder(executor, libraryMembershipOrderJoin, "member_id")
	} else {
		executor.SourceWhere = libraryMembershipSourceWhere
	}
	def, access, err := readLibraryCollectionMembers(ctx, r.itemRepo.pool, executor, req.CollectionID, req.Query, access)
	if err != nil {
		return nil, err
	}
	// After the members' relation is set, so the filter judges the same rows.
	if err := r.applyCollectionDisplayPredicate(ctx, executor, libraryMembershipSourceWhere, display, access); err != nil {
		return nil, err
	}
	return resolveCollectionExecutorCursor(ctx, executor, req, def, access)
}

func resolveCollectionExecutorCursor(ctx context.Context, executor *QueryExecutor, req CatalogRequest, def QueryDefinition, access AccessFilter) (*CatalogResult, error) {
	executor.GroupByWork = req.GroupByWork
	applyCollectionSearchPredicate(executor, req.SearchQuery)
	access.NamePrefix = req.NamePrefix
	after := req.After
	if after != nil && len(after.Keys) == 0 {
		after = nil
	}
	if req.Seek != nil {
		var err error
		after, err = executor.SeekCursor(ctx, def, access, *req.Seek)
		if errors.Is(err, pgx.ErrNoRows) {
			empty := &CatalogResult{Items: []*models.MediaItem{}}
			if executor.SnapshotAt != nil {
				empty.SnapshotAt = *executor.SnapshotAt
			} else if req.SnapshotAt != nil {
				empty.SnapshotAt = *req.SnapshotAt
			}
			return empty, nil
		}
		if err != nil {
			return nil, err
		}
	}
	page, err := executor.PreviewCursorPage(ctx, def, access, req.Limit, after, !req.SkipTotal)
	if err != nil {
		return nil, err
	}
	return &CatalogResult{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact, HasMore: page.HasMore, Next: page.Next}, nil
}

func (r *CatalogResolver) collectionVisibleBatch(ctx context.Context, ids []string, req CatalogRequest, access AccessFilter) ([]*models.MediaItem, error) {
	if len(ids) == 0 {
		return []*models.MediaItem{}, nil
	}
	if !catalogRequestHasOverlay(req) {
		return r.fetchAccessibleItemsByID(ctx, ids, catalogBaseCollectionRequest(req), access)
	}
	def := req.Query
	def.Limit = nil
	if err := r.requireQueryStore(ctx, def, access); err != nil {
		return nil, err
	}
	access.AllowedContentIDs = ids
	access.NamePrefix = req.NamePrefix
	executor := r.queryExecutorForScope(def.MediaScope, req.SnapshotAt)
	applyCollectionSearchPredicate(executor, req.SearchQuery)
	page, err := executor.PreviewCursorPage(ctx, def, access, 200, nil, false)
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// Collection search keeps its token-substring semantics in SQL. It does not
// invoke a catalog-wide relevance provider or mistake unmatched batches for
// fuzzy-provider results.
func applyCollectionSearchPredicate(executor *QueryExecutor, raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	parsed := parseSearchQuery(raw)
	tokens := strings.Fields(normalizeTitleForComparison(firstNonEmptySearchValue(parsed.Text, raw)))
	for _, token := range tokens {
		executor.SourceArgs = append(executor.SourceArgs, "%"+token+"%")
		condition := fmt.Sprintf("public.normalize_search_text(concat_ws(' ',mi.title,mi.sort_title,mi.original_title,mi.overview)) LIKE $%d", len(executor.SourceArgs))
		if executor.SourceWhere == "" {
			executor.SourceWhere = condition
		} else {
			executor.SourceWhere = "(" + executor.SourceWhere + ") AND " + condition
		}
	}
}

// applyCollectionDisplayPredicate narrows executor to the members display
// admits for the viewer in access. memberWhere, whose arguments are executor's
// SourceArgs, admits the collection's members, so the display rules read only
// those members' watch state rather than the whole catalog's.
func (r *CatalogResolver) applyCollectionDisplayPredicate(ctx context.Context, executor *QueryExecutor, memberWhere, display string, access AccessFilter) error {
	if strings.TrimSpace(display) == "" {
		return nil
	}
	canonical, err := NormalizeDisplayQueryFragment([]byte(display))
	if err != nil || canonical == "" {
		return err
	}
	var fragment QueryDefinition
	if err := json.Unmarshal([]byte(canonical), &fragment); err != nil {
		return err
	}
	if err := r.requireQueryStore(ctx, fragment, access); err != nil {
		return err
	}
	return applyDisplayPredicate(executor, memberWhere, fragment, access)
}

// applyDisplayPredicate is applyCollectionDisplayPredicate for a parsed
// filter. It reads the relation executor pages, so a collection's episode and
// season members are judged as its titles are.
func applyDisplayPredicate(executor *QueryExecutor, memberWhere string, fragment QueryDefinition, access AccessFilter) error {
	fragment.MediaScope = executor.Scope
	shown := &QueryExecutor{
		Scope: executor.Scope, BaseRelationSQL: executor.BaseRelationSQL, BaseRelationArgs: executor.BaseRelationArgs,
		CollectionMembers: executor.CollectionMembers, MemberFileLibraryIDs: executor.MemberFileLibraryIDs, MemberDisabledLibraryIDs: executor.MemberDisabledLibraryIDs,
		SourceWhere: memberWhere, SourceArgs: executor.SourceArgs,
	}
	predicate, args, err := collectionDefinitionPredicate(shown, fragment, access)
	if err != nil {
		return err
	}
	if executor.SourceJoin == "" {
		// The predicate already admits only members.
		executor.SourceWhere, executor.SourceArgs = predicate, args
		return nil
	}
	// The join binds the first arguments, so the predicate's follow them.
	executor.SourceWhere = "(" + executor.SourceWhere + ") AND (" + rebindSQLPlaceholders(predicate, len(executor.SourceArgs)) + ")"
	executor.SourceArgs = append(slices.Clone(executor.SourceArgs), args...)
	return nil
}

func (r *CatalogResolver) resolvePersonalMembershipQueryCursor(ctx context.Context, req CatalogRequest, access AccessFilter, display string) (*CatalogResult, error) {
	executor := r.queryExecutorForScope(req.Query.MediaScope, req.SnapshotAt)
	executor.SourceArgs = []any{access.UserID, req.CollectionID}
	if req.Query.Sort.Field == "" {
		applyCollectionPositionOrder(executor, personalMembershipOrderJoin, "media_item_id")
	} else {
		executor.SourceWhere = personalMembershipSourceWhere
	}
	if err := r.applyCollectionDisplayPredicate(ctx, executor, personalMembershipSourceWhere, display, access); err != nil {
		return nil, err
	}
	return resolveCollectionExecutorCursor(ctx, executor, req, req.Query, access)
}

// The membership joins for curated order. Their SourceArgs are those of the
// matching membership EXISTS: the collection ID for a library collection, and
// the account ID and collection ID for a personal one.
const (
	// libraryMembershipSourceWhere is a stored library collection's
	// membership test for a sort that isn't its curated order.
	libraryMembershipSourceWhere = "EXISTS (SELECT 1 FROM library_collection_items cursor_membership WHERE cursor_membership.collection_id=$1 AND cursor_membership.member_id=mi.content_id)"
	libraryMembershipOrderJoin   = "JOIN library_collection_items cursor_membership ON cursor_membership.collection_id=$1 AND cursor_membership.member_id=mi.content_id"
	personalMembershipOrderJoin  = "JOIN user_personal_collection_items cursor_membership ON cursor_membership.user_id=$1 AND cursor_membership.collection_id=$2 AND cursor_membership.sub_item_id='' AND cursor_membership.media_item_id=mi.content_id"
)

// applyCollectionPositionOrder pages a membership source in curated order. It
// joins each member's row, one per member by the table's primary key, instead
// of testing membership with EXISTS, and orders by that row's
// (COALESCE(position,0), idColumn), idColumn being the member's ID column.
// That matches the table's continuation index, so PostgreSQL reads a page in
// index order and stops, and a continuation starts its index range at the
// cursor, which is why the position binds as integer. Ordering by a correlated
// position subquery evaluated and sorted every member for each page. The tie
// breaker equals mi.content_id through the join, so the order and the cursor
// keys are unchanged.
func applyCollectionPositionOrder(executor *QueryExecutor, membershipJoin, idColumn string) {
	// TRUE keeps the display filter and collection search able to AND onto the
	// source predicate.
	executor.SourceWhere = cursorTruePredicate
	executor.SourceJoin = membershipJoin
	executor.SourceOrder = []queryCursorTerm{
		{expression: "COALESCE(cursor_membership.position,0)", kind: cursorKindNumber, nullsLast: true, notNull: true, sqlType: "integer"},
		{expression: "cursor_membership." + idColumn, kind: cursorKindText, nullsLast: true, notNull: true},
	}
}

// libraryCollectionDisplay is LibraryCollectionDisplayFor for the resolver,
// whose display predicates require a user store PostgreSQL can read. With any
// other store it lists every member rather than failing the page.
func (r *CatalogResolver) libraryCollectionDisplay(ctx context.Context, c *models.LibraryCollection, access AccessFilter) string {
	display := LibraryCollectionDisplayFor(c, access)
	if display == "" {
		return ""
	}
	store, err := r.catalogStoreForAccess(ctx, access)
	if err != nil || !userstore.HasCatalogSQLState(store) {
		return ""
	}
	return display
}

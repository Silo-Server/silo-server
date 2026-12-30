package jellycompat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// collectionSource is the subset of *catalog.LibraryCollectionRepository the
// compat layer relies on to expose library collections as Jellyfin BoxSets.
type collectionSource interface {
	ListAll(ctx context.Context, libraryID *int, opts catalog.ListLibraryCollectionsOptions) ([]*models.LibraryCollection, error)
	GetByID(ctx context.Context, id string) (*models.LibraryCollection, error)
	ListItems(ctx context.Context, collectionID string) ([]*models.LibraryCollectionItem, error)
	ListContainingItem(ctx context.Context, mediaItemID string) ([]*models.LibraryCollection, error)
	AnyVisibleInLibraries(ctx context.Context, libraryIDs []int) (bool, error)
	ViewerCollectionCounts(ctx context.Context, collections []*models.LibraryCollection, access catalog.AccessFilter) (map[string]catalog.ViewerCollectionCount, error)
}

// CollectionPosterResolver picks the poster a viewer sees for each server
// collection (*catalog.LibraryCollectionService). A collection without an
// uploaded or template poster shows a collage of the members that viewer can
// access, so its poster differs by viewer.
type CollectionPosterResolver interface {
	CollectionPosters(ctx context.Context, collections []*models.LibraryCollection, access catalog.AccessFilter) map[string]catalog.CollectionPoster
	CollectionCollage(ctx context.Context, collectionID, key string) (catalog.CollectionPoster, bool, error)
}

// viewerCollectionPosters returns each collection's poster for the session's
// viewer, keyed by collection ID. Without a resolver or the viewer's access
// only uploaded and template posters are returned, never another viewer's
// collage.
func viewerCollectionPosters(ctx context.Context, resolver CollectionPosterResolver, access func() catalog.AccessFilter, collections []*models.LibraryCollection) map[string]catalog.CollectionPoster {
	if resolver != nil && access != nil {
		return resolver.CollectionPosters(ctx, collections, access())
	}
	posters := make(map[string]catalog.CollectionPoster, len(collections))
	for _, c := range collections {
		if poster, ok := catalog.AssignedCollectionPoster(c); ok {
			posters[c.ID] = poster
		}
	}
	return posters
}

// collectionsViewID is the canonical Jellyfin "Collections" (boxsets)
// CollectionFolder GUID. It is stable across all Jellyfin servers, so clients
// recognise it as the box-set library; Silo reuses the same constant rather
// than minting a per-server ID. Emitted in the compact 32-char form Jellyfin
// uses for these views; isCollectionsViewID tolerates the dashed form clients
// may echo back as a ParentId.
const collectionsViewID = "9d7ad6afe9afa2dab1a2f6e00ad28fa6"

var collectionsViewUUID = uuid.MustParse(collectionsViewID)

// isCollectionsViewID reports whether raw refers to the synthetic Collections
// view, comparing parsed UUIDs so the compact and dashed forms both match.
func isCollectionsViewID(raw string) bool {
	if raw == "" {
		return false
	}
	parsed, err := uuid.Parse(raw)
	return err == nil && parsed == collectionsViewUUID
}

// idsRequestCollectionsView reports whether a raw Ids= param references the
// synthetic Collections view. The sentinel decodes to neither an item nor a
// collection, so parseItemsQuery drops it; this lets the /Items?Ids= path
// re-hydrate the CollectionFolder the same way clients re-hydrate libraries.
func idsRequestCollectionsView(r *http.Request) bool {
	for _, raw := range newCaseInsensitiveQuery(r.URL.Query()).Values("Ids") {
		for part := range strings.SplitSeq(raw, ",") {
			if isCollectionsViewID(strings.TrimSpace(part)) {
				return true
			}
		}
	}
	return false
}

// collectionsView builds the synthetic CollectionFolder that wraps the server's
// library collections, exposing them as a top-level Jellyfin library whose
// children are BoxSets (CollectionType "boxsets"). It holds no per-collection
// state and never touches the database; the empty-tab gate lives in
// collectionsViewVisible. ChildCount is intentionally left zero (omitempty):
// counting members would re-run the heavy ListAll on every /UserViews, and an
// unwatched badge would need per-user state across every collection member.
func (h *ItemsHandler) collectionsView() baseItemDTO {
	// Advertise a Primary image tag so clients fetch the generated "Collections"
	// gradient tile; the seed matches serveCollectionsViewImage.
	primaryTag := h.mapper.imageTagSigner.Tag(
		imageTagSeed(collectionsViewID, "Primary", generatedPosterSeed(collectionsViewCaption)),
	)
	posterAspect := 2.0 / 3.0 // portrait tile; match the generated poster so clients don't square-crop
	return baseItemDTO{
		ID:                      collectionsViewID,
		Type:                    "CollectionFolder",
		CollectionType:          "boxsets",
		MediaType:               "Unknown",
		IsFolder:                true,
		Name:                    "Collections",
		ServerID:                h.mapper.serverID,
		SortName:                "collections",
		DisplayPreferencesID:    displayPreferencesID(collectionsViewID),
		PrimaryImageAspectRatio: &posterAspect,
		ImageTags:               map[string]string{"Primary": primaryTag},
		UserData: &itemUserDataDTO{
			Key:    collectionsViewID,
			ItemID: collectionsViewID,
		},
	}
}

// collectionsViewVisible reports whether the Collections view should appear in
// the session's library list. It is shown only when at least one collection is
// visible to the session, via an index-only EXISTS probe scoped to the
// libraries the session can already see. A probe error fails closed (no tab)
// rather than failing the whole /UserViews response.
func (h *ItemsHandler) collectionsViewVisible(ctx context.Context, libraries []upstreamUserLibrary) bool {
	if h.collections == nil {
		return false
	}
	ids := make([]int, 0, len(libraries))
	for _, lib := range libraries {
		ids = append(ids, lib.ID)
	}
	visible, err := h.collections.AnyVisibleInLibraries(ctx, ids)
	if err != nil {
		slog.DebugContext(ctx, "jellycompat collections view existence check failed", "component", "jellycompat", "error", err)
		return false
	}
	return visible
}

// smartCollectionQueryExecutor resolves a smart (live-query) collection's members
// at read time. Backed by *catalog.QueryExecutor in production; an interface so
// the BoxSet children path is unit-testable without a database.
type smartCollectionQueryExecutor interface {
	Preview(ctx context.Context, def catalog.QueryDefinition, access catalog.AccessFilter, limit int) ([]*models.MediaItem, int, error)
	PreviewPage(ctx context.Context, def catalog.QueryDefinition, access catalog.AccessFilter, limit, offset int, includeTotal bool) ([]*models.MediaItem, int, bool, error)
}

// visibleLibraryIDSet returns the set of library IDs the session may see on
// the compat surface (access-filtered and ABS-library-excluded by
// ListUserLibraries).
func visibleLibraryIDSet(ctx context.Context, content ContentService, session *Session) (map[int]struct{}, error) {
	libraries, err := content.ListUserLibraries(ctx, session)
	if err != nil {
		return nil, err
	}
	visible := make(map[int]struct{}, len(libraries))
	for _, lib := range libraries {
		visible[lib.ID] = struct{}{}
	}
	return visible, nil
}

func (h *ItemsHandler) visibleLibraryIDs(ctx context.Context, session *Session) (map[int]struct{}, error) {
	return visibleLibraryIDSet(ctx, h.content, session)
}

// collectionVisible reports whether any of the collection's libraries is
// visible to the session. Collections scoped only to hidden or ABS-surface
// libraries stay off the compat surface.
func collectionVisible(c *models.LibraryCollection, visible map[int]struct{}) bool {
	if len(c.LibraryIDs) == 0 {
		_, ok := visible[c.LibraryID]
		return ok
	}
	for _, id := range c.LibraryIDs {
		if _, ok := visible[id]; ok {
			return true
		}
	}
	return false
}

// loadVisibleCollection fetches a collection and applies the compat
// visibility rules. Returns (nil, nil) when the collection does not exist or
// the session may not see it; infrastructure errors propagate so transient
// failures don't masquerade as 404s.
func (h *ItemsHandler) loadVisibleCollection(ctx context.Context, session *Session, collectionID string) (*models.LibraryCollection, error) {
	if h.collections == nil {
		return nil, nil
	}
	collection, err := h.collections.GetByID(ctx, collectionID)
	if err != nil {
		if errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if collection == nil || !strings.EqualFold(collection.Visibility, "visible") {
		return nil, nil
	}
	visible, err := h.visibleLibraryIDs(ctx, session)
	if err != nil {
		return nil, err
	}
	if !collectionVisible(collection, visible) {
		return nil, nil
	}
	return collection, nil
}

// collectionsForViewer returns the collections the session's viewer is shown,
// carrying the members it can open (catalog CollectionsShownToViewer), as the
// native collection lists do.
func (h *ItemsHandler) collectionsForViewer(ctx context.Context, session *Session, collections []*models.LibraryCollection) []*models.LibraryCollection {
	if session == nil || h.collections == nil || len(collections) == 0 {
		return collections
	}
	counts, err := h.collections.ViewerCollectionCounts(ctx, collections, compatCollectionCountAccess(h.resolveAccessFilter(ctx, session)))
	if err != nil {
		slog.WarnContext(ctx, "counting compat collections for the viewer failed", "component", "jellycompat", "error", err)
	}
	return catalog.CollectionsShownToViewer(collections, counts)
}

// listViewerCollections returns the collections the session sees as BoxSets:
// those in a visible library (optionally only libFilter) that keep accepts and
// that hold something the viewer can see.
func (h *ItemsHandler) listViewerCollections(ctx context.Context, session *Session, visible map[int]struct{}, libFilter *int, keep func(*models.LibraryCollection) bool) ([]*models.LibraryCollection, error) {
	collections, err := h.collections.ListAll(ctx, libFilter, catalog.ListLibraryCollectionsOptions{})
	if err != nil {
		return nil, err
	}
	matched := make([]*models.LibraryCollection, 0, len(collections))
	for _, c := range collections {
		if collectionVisible(c, visible) && (keep == nil || keep(c)) {
			matched = append(matched, c)
		}
	}
	return h.collectionsForViewer(ctx, session, matched), nil
}

// boxSetsFromCollections maps collections to BoxSet DTOs carrying the posters
// the session's viewer sees.
func (h *ItemsHandler) boxSetsFromCollections(ctx context.Context, session *Session, collections []*models.LibraryCollection) []baseItemDTO {
	var access func() catalog.AccessFilter
	if session != nil && h.accessFilter != nil {
		access = func() catalog.AccessFilter { return h.resolveAccessFilter(ctx, session) }
	}
	posters := viewerCollectionPosters(ctx, h.collectionPosters, access, collections)
	items := make([]baseItemDTO, 0, len(collections))
	for _, c := range collections {
		items = append(items, h.boxSetFromCollection(ctx, c, posters[c.ID]))
	}
	return items
}

// boxSetFromCollection maps a library collection to a Jellyfin BoxSet DTO
// showing poster, the one its viewer sees. Image tags are signed from the
// stable artwork key (like library views) so they survive restarts and presign
// rotation. A collage's tag also names the collage, so an image request that
// carries only the tag can find it.
func (h *ItemsHandler) boxSetFromCollection(ctx context.Context, c *models.LibraryCollection, poster catalog.CollectionPoster) baseItemDTO {
	routeID := h.codec.EncodeStringID(EncodedIDCollection, c.ID)
	imgTags := map[string]string{}
	posterURL := h.presignCollectionPoster(ctx, poster.Path)
	switch {
	case posterURL != "" && poster.CollageKey != "":
		imgTags["Primary"] = collageImageTag(h.mapper.imageTagSigner, routeID, poster.CollageKey)
	case posterURL != "":
		imgTags["Primary"] = h.mapper.imageTagSigner.Tag(
			imageTagSeed(routeID, "Primary", poster.Path),
		)
	default:
		// No stored poster: advertise a Primary tag anyway so clients request the
		// generated gradient fallback instead of showing a blank card. The seed
		// matches collectionImageTagSeed's generated branch.
		imgTags["Primary"] = h.mapper.imageTagSigner.Tag(
			imageTagSeed(routeID, "Primary", generatedPosterSeed(c.Title)),
		)
	}
	posterAspect := 2.0 / 3.0 // portrait poster; without it clients square-crop the card
	dto := baseItemDTO{
		ID:                      routeID,
		Type:                    "BoxSet",
		IsFolder:                true,
		Name:                    c.Title,
		ServerID:                h.mapper.serverID,
		Overview:                c.Description,
		SortName:                strings.ToLower(c.Title),
		ChildCount:              c.ItemCount,
		RecursiveItemCount:      c.ItemCount,
		ImageTags:               imgTags,
		PrimaryImageAspectRatio: &posterAspect,
		UserData: &itemUserDataDTO{
			Key:    routeID,
			ItemID: routeID,
		},
	}
	if backdropURL := h.presignCollectionPoster(ctx, c.BackdropURL); backdropURL != "" {
		dto.BackdropImageTags = []string{h.mapper.imageTagSigner.Tag(
			imageTagSeed(routeID, "Backdrop", c.BackdropURL),
		)}
	}
	return dto
}

// presignCollectionPoster resolves a collection artwork reference to a
// fetchable URL. Collection posters are stored as S3 keys in the
// general-purpose bucket (same bucket as library posters); absolute and
// app-relative references pass through untouched (matching the main API's
// presignGPURL semantics).
func (h *ItemsHandler) presignCollectionPoster(ctx context.Context, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "/") {
		return path
	}
	if h.libraryArtwork == nil {
		return ""
	}
	return h.libraryArtwork.ResolveLibraryArtwork(ctx, path).URL
}

// boxSetsByIDs maps the given collection IDs to BoxSet DTOs, skipping any the
// session may not see. Used by /Items?Ids= re-hydration.
func (h *ItemsHandler) boxSetsByIDs(ctx context.Context, session *Session, collectionIDs []string) ([]baseItemDTO, error) {
	if len(collectionIDs) == 0 || h.collections == nil {
		return nil, nil
	}
	collections := make([]*models.LibraryCollection, 0, len(collectionIDs))
	for _, id := range collectionIDs {
		collection, err := h.loadVisibleCollection(ctx, session, id)
		if err != nil {
			return nil, err
		}
		if collection == nil {
			continue
		}
		collections = append(collections, collection)
	}
	return h.boxSetsFromCollections(ctx, session, h.collectionsForViewer(ctx, session, collections)), nil
}

// handleBoxSetsList serves GET /Items with IncludeItemTypes=BoxSet by listing
// visible library collections, optionally scoped to one library via ParentId.
// Filtering, sorting, and paging happen on the lightweight collection rows;
// DTOs (with artwork presigning) are built only for the returned page.
func (h *ItemsHandler) handleBoxSetsList(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	if h.collections == nil {
		writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
		return
	}

	// Box-set/collection search is an in-memory filter over every collection
	// (not the Meilisearch-backed /Items media search), so short type-ahead
	// terms are gated before any rows are loaded.
	if auxSearchTermTooShort(query.searchTerm) {
		writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
		return
	}

	visible, err := h.visibleLibraryIDs(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	var libFilter *int
	if query.parentLibraryID > 0 {
		if _, ok := visible[query.parentLibraryID]; !ok {
			writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
			return
		}
		libFilter = &query.parentLibraryID
	}

	searchTerm := strings.ToLower(strings.TrimSpace(query.searchTerm))
	namePrefix := strings.ToLower(query.namePrefix)
	matched, err := h.listViewerCollections(r.Context(), session, visible, libFilter, func(c *models.LibraryCollection) bool {
		title := strings.ToLower(c.Title)
		if searchTerm != "" && !strings.Contains(title, searchTerm) {
			return false
		}
		if namePrefix != "" && !strings.HasPrefix(title, namePrefix) {
			return false
		}
		if query.nameLessThan != "" && title >= strings.ToLower(query.nameLessThan) {
			return false
		}
		if query.nameStartsWithOrGreater != "" && title < strings.ToLower(query.nameStartsWithOrGreater) {
			return false
		}
		return true
	})
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	if query.sort == "sort_title" {
		ascending := query.order != "desc"
		sort.SliceStable(matched, func(i, j int) bool {
			a, b := strings.ToLower(matched[i].Title), strings.ToLower(matched[j].Title)
			if ascending {
				return a < b
			}
			return a > b
		})
	}

	// A search term makes this a guarded aux search path, so cap results like
	// the other guarded handlers; an empty term is a browse/list request and
	// keeps the client-requested paging window.
	pageLimit := query.limit
	if strings.TrimSpace(query.searchTerm) != "" {
		pageLimit = clampAuxSearchLimit(query.limit)
	}
	page := slicePage(matched, query.startIndex, pageLimit)
	if query.countOnly {
		page = nil
	}
	items := h.boxSetsFromCollections(r.Context(), session, page)
	writeJSONWithETag(w, r, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(matched),
		StartIndex:       query.startIndex,
	})
}

// slicePage returns the [startIndex, startIndex+limit) window of items;
// limit <= 0 means no cap.
func slicePage[T any](items []T, startIndex, limit int) []T {
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(items) {
		return []T{}
	}
	// Compare limit with what is left rather than adding it to startIndex: a
	// client Limit near math.MaxInt would overflow the sum.
	end := len(items)
	if limit > 0 && limit < end-startIndex {
		end = startIndex + limit
	}
	return items[startIndex:end]
}

// pageFetchLimit returns how many rows to read from offset 0 to serve the
// page at startIndex, saturating at math.MaxInt instead of wrapping negative.
func pageFetchLimit(startIndex, limit int) int {
	if startIndex > 0 && limit > math.MaxInt-startIndex {
		return math.MaxInt
	}
	return startIndex + limit
}

// handleBoxSetItem serves GET /Items/{id} when the ID decodes as a collection.
func (h *ItemsHandler) handleBoxSetItem(w http.ResponseWriter, r *http.Request, session *Session, collectionID string) {
	collection, err := h.loadVisibleCollection(r.Context(), session, collectionID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	var shown []*models.LibraryCollection
	if collection != nil {
		shown = h.collectionsForViewer(r.Context(), session, []*models.LibraryCollection{collection})
	}
	if len(shown) == 0 {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	writeJSONWithETag(w, r, h.boxSetsFromCollections(r.Context(), session, shown)[0])
}

// HandleItemCollections serves GET /Items/{id}/Collections (Jellyfin 12.0+,
// the "Included In" row on item details): the visible BoxSets that contain the
// item, ordered by name and paged by StartIndex/Limit. Visibility is checked
// before membership, so an item the viewer cannot see answers 404 whether or
// not it belongs to a collection. Only movies and series can be members; a
// visible episode, or a season, returns an empty result.
func (h *ItemsHandler) HandleItemCollections(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	q := newCaseInsensitiveQuery(r.URL.Query())
	if userID := q.Get("UserId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}
	startIndex := parsePositiveInt(q.Get("StartIndex"), 0)
	limit := parsePositiveInt(q.Get("Limit"), 0)

	rawID := chi.URLParam(r, "id")
	contentID, err := decodeItemID(h.codec, rawID)
	if err != nil {
		if _, seasonErr := h.codec.DecodeStringID(EncodedIDSeason, rawID); seasonErr == nil {
			writeJSON(w, http.StatusOK, emptyQueryResult(startIndex))
			return
		}
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	items, err := h.fetchCompatItemsByContentIDs(r.Context(), session, []string{contentID}, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if _, ok := items[contentID]; !ok {
		episodes, episodeErr := h.fetchCompatEpisodeTargetsByContentIDs(r.Context(), session, []string{contentID}, nil)
		if episodeErr != nil {
			writeCompatUpstreamError(w, episodeErr)
			return
		}
		if _, ok := episodes[contentID]; ok {
			writeJSON(w, http.StatusOK, emptyQueryResult(startIndex))
			return
		}
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	if h.collections == nil {
		writeJSON(w, http.StatusOK, emptyQueryResult(startIndex))
		return
	}

	containing, err := h.collections.ListContainingItem(r.Context(), contentID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	visible, err := h.visibleLibraryIDs(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	matched := make([]*models.LibraryCollection, 0, len(containing))
	for _, c := range containing {
		if collectionVisible(c, visible) {
			matched = append(matched, c)
		}
	}
	matched = h.collectionsForViewer(r.Context(), session, matched)
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := strings.ToLower(matched[i].Title), strings.ToLower(matched[j].Title)
		if a != b {
			return a < b
		}
		return matched[i].Title < matched[j].Title
	})
	page := slicePage(matched, startIndex, limit)
	dtos := h.boxSetsFromCollections(r.Context(), session, page)
	applyItemsResponseOptions(dtos, parseItemsQuery(r, h.codec))
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            dtos,
		TotalRecordCount: len(matched),
		StartIndex:       startIndex,
	})
}

// handleBoxSetChildren serves GET /Items?ParentId={boxsetId} by hydrating the
// collection's members, or its playable leaves for Play all and Shuffle.
// Without an explicit SortBy or member filter, Play all and a listing with no
// item-type filter list the members in the order the native API resolves for
// the viewer (resolveCollectionOrder); where the collection keeps its own
// order, the curated position order of a stored collection or the query's own
// order of a smart one is preserved. An explicit SortBy delegates ordering and
// paging to the catalog browse path, except for episode-scoped smart
// collections and stored episode and season members, which catalog browse
// cannot see.
func (h *ItemsHandler) handleBoxSetChildren(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	collection, err := h.loadVisibleCollection(r.Context(), session, query.parentCollectionID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if collection == nil {
		writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
		return
	}
	// Limit=0 asks only for TotalRecordCount. The paths below read a zero
	// limit as no cap or as a default page, so read one row for the total;
	// writeListItemsPage drops it.
	if query.countOnly {
		query.limit = 1
	}
	leafType, membersAreLeaves := smartCollectionLeafType(collection)

	// Without SortBy the collection lists in the order the native API resolves
	// for this viewer; nil keeps the order below.
	order := h.resolveCollectionOrder(r.Context(), session, collection, query)

	// Play all / Shuffle asks for the collection's playable leaves. A smart
	// collection scoped to movies or episodes already lists only leaves, so
	// unless the client shuffles it pages in SQL like a plain listing.
	if query.wantsCollectionLeaves() {
		if !membersAreLeaves || (query.sortExplicit && query.sort == compatBrowseRandomSort) {
			h.handleBoxSetLeaves(w, r, session, query, collection, leafType, order)
			return
		}
		if !query.allowsItemType(leafType) || !query.allowsVideo() {
			writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
			return
		}
		if order != nil && h.writeResolvedCollectionPage(w, r, session, query, collection, order) {
			return
		}
		h.writeSmartCollectionPage(w, r, session, query, collection)
		return
	}

	// A type filter keeps the paths below: catalog browse, which sorts the
	// members itself, or curated order for stored episodes and seasons.
	if order != nil && !query.hasItemTypeFilter && h.writeResolvedCollectionPage(w, r, session, query, collection, order) {
		return
	}

	// Smart (live-query) collections have no curated position order — their
	// members come straight from the query's own ordering, and their membership
	// is deliberately uncapped (an admin decision). Without an explicit client
	// sort we page that query directly in SQL rather than resolving the entire
	// membership and slicing one page locally, so per-request work stays
	// proportional to the page size instead of the collection size. The
	// explicit-sort case falls through to the browse allowlist path below, which
	// re-sorts the whole membership.
	if catalog.IsLiveQueryType(collection.CollectionType) && !query.sortExplicit && !query.hasItemTypeFilter && !query.hasMemberFilters() {
		h.writeSmartCollectionPage(w, r, session, query, collection)
		return
	}

	routeID := h.codec.EncodeStringID(EncodedIDCollection, collection.ID)

	// Stored collections keep their membership in SQL: an explicit sort or a
	// filter browses the catalog joined to it, and the curated order pages it
	// directly, so neither path loads every member to serve one page.
	if !catalog.IsLiveQueryType(collection.CollectionType) {
		pool := h.compatPool()
		var memberTypes []string // nil lists every type
		if query.hasItemTypeFilter {
			memberTypes = query.memberTypes
		}
		// Clients ask for a collection's episodes and seasons by type, or by
		// excluding movies and series.
		admitsMembers := !query.hasItemTypeFilter || (query.allowsVideo() &&
			(slices.Contains(memberTypes, compatEpisodeType) || slices.Contains(memberTypes, compatCatalogTypeSeason)))
		if (query.sortExplicit || query.hasItemTypeFilter) && admitsMembers && !query.hasMemberFilters() && pool != nil {
			// Catalog browse reads titles only, so a collection that holds
			// episodes or seasons keeps its curated order rather than lose
			// them to a client's sort or type filter.
			holds, err := catalog.LibraryCollectionHoldsEpisodesOrSeasons(r.Context(), pool, collection.ID)
			if err != nil {
				writeCompatUpstreamError(w, err)
				return
			}
			if holds {
				h.writeStoredCollectionPage(w, r, session, query, routeID, pool, collection.ID, memberTypes)
				return
			}
		}
		if query.sortExplicit || query.hasItemTypeFilter || query.hasMemberFilters() {
			params := buildBrowseParams(query)
			params.Set("collection_id", collection.ID)
			h.writeCollectionBrowsePage(w, r, session, query, routeID, params)
			return
		}
		if pool != nil {
			h.writeStoredCollectionPage(w, r, session, query, routeID, pool, collection.ID, nil)
			return
		}
	}

	contentIDs, err := h.collectionMemberIDs(r.Context(), session, collection)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if len(contentIDs) == 0 {
		writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
		return
	}

	if query.sortExplicit || query.hasItemTypeFilter || query.hasMemberFilters() {
		// Catalog browse reads media_items only, so an episode-scoped smart
		// collection sorts its own members instead. Catalog and user-state
		// filters still need the browse path.
		if leafType == compatEpisodeType && !query.hasMemberFilters() {
			if !query.allowsItemType(leafType) || !query.allowsVideo() {
				writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
				return
			}
			sorted := contentIDs
			if query.sortExplicit {
				var sortErr error
				if sorted, sortErr = h.sortEpisodeMembers(r.Context(), contentIDs, query); sortErr != nil {
					writeCompatUpstreamError(w, sortErr)
					return
				}
			}
			ordered, episodeTargets, hydrateErr := h.hydrateCollectionMembers(r.Context(), session, slicePage(sorted, query.startIndex, query.limit))
			if hydrateErr != nil {
				writeCompatUpstreamError(w, hydrateErr)
				return
			}
			h.writeListItemsPage(w, r, session, query, routeID, ordered, episodeTargets, len(sorted))
			return
		}

		// Catalog handles ordering and paging; the member list acts as an
		// access-filtered allowlist.
		params := buildBrowseParams(query)
		params.Set("content_ids", strings.Join(contentIDs, ","))
		h.writeCollectionBrowsePage(w, r, session, query, routeID, params)
		return
	}

	// Position order without a database pool: hydrate the surviving members,
	// rebuild curated order, then page locally before building DTOs.
	ordered, episodeTargets, err := h.hydrateCollectionMembers(r.Context(), session, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	page := slicePage(ordered, query.startIndex, query.limit)
	h.writeListItemsPage(w, r, session, query, routeID, page, episodeTargets, len(ordered))
}

// writeCollectionBrowsePage lets the catalog browse order, filter, and page a
// collection's members, then writes that page.
func (h *ItemsHandler) writeCollectionBrowsePage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, routeID string, params url.Values) {
	result, err := h.content.BrowseItems(r.Context(), session, params)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.writeListItemsPage(w, r, session, query, routeID, result.Items, nil, result.Total)
}

// writeStoredCollectionPage writes one page of a stored collection in curated
// order, paged in SQL over the members the viewer can see. memberTypes narrows
// them as in storedCollectionContentIDPage.
func (h *ItemsHandler) writeStoredCollectionPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, routeID string, pool *pgxpool.Pool, collectionID string, memberTypes []string) {
	pageIDs, total, err := h.storedCollectionContentIDPage(r.Context(), session, pool, collectionID, memberTypes, query.startIndex, query.limit)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if len(pageIDs) == 0 {
		result := emptyQueryResult(query.startIndex)
		result.TotalRecordCount = total
		writeJSONWithETag(w, r, result)
		return
	}
	ordered, episodeTargets, err := h.hydrateCollectionMembers(r.Context(), session, pageIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.writeListItemsPage(w, r, session, query, routeID, ordered, episodeTargets, total)
}

// storedCollectionContentIDPage returns the [offset, offset+limit) window of a
// stored collection's members in curated order, plus the member total. Both
// count only members the viewer can see, with the same access rules as
// loadCompatItemsByContentIDs, so a hidden member neither shortens a page nor
// shifts later pages. Episode and season members count as the native
// collection page shows them. memberTypes, unless nil, keeps only members of
// those types. limit <= 0 means no cap.
func (h *ItemsHandler) storedCollectionContentIDPage(ctx context.Context, session *Session, pool *pgxpool.Pool, collectionID string, memberTypes []string, offset, limit int) ([]string, int, error) {
	access := h.resolveAccessFilter(ctx, session)
	memberMatch := "lci.collection_id = $1"
	args := []any{collectionID}
	argIdx := 2
	if memberTypes != nil {
		args = append(args, memberTypes)
		memberMatch += " AND mi.type = ANY($2)"
		argIdx++
	}
	conditions := []string{memberMatch}
	if !applyCompatLibraryAccess(&access, nil, "mi.content_id", &conditions, &args, &argIdx) {
		return nil, 0, nil
	}
	// A member in no library (one the scanner's file removal grace holds)
	// is gone from its library pages, so it is no child here either.
	conditions = append(conditions, catalog.InSomeLibraryWhere("mi.content_id"))
	catalog.ApplySectionAccessFilter("mi", access, &conditions, &args, &argIdx)
	const memberColumns = "lci.member_id, lci.position, lci.source_rank"
	from := "(SELECT " + memberColumns + " FROM library_collection_items lci JOIN media_items mi ON mi.content_id = lci.media_item_id WHERE " +
		strings.Join(conditions, " AND ") +
		catalog.CollectionEpisodeAndSeasonMembersSQL(memberColumns, memberMatch, access, &args, &argIdx) + ") lci"

	offset = max(offset, 0)
	var limitArg any // NULL is LIMIT ALL
	if limit > 0 {
		limitArg = limit
	}
	args = append(args, limitArg, offset)
	// One statement, so the total and the page come from the same snapshot
	// even while a sync replaces the membership.
	var (
		total int
		ids   []string
	)
	if err := pool.QueryRow(ctx, fmt.Sprintf(
		"SELECT (SELECT COUNT(*) FROM %[1]s), ARRAY(SELECT lci.member_id FROM %[1]s ORDER BY lci.position, lci.source_rank, lci.member_id LIMIT $%[2]d OFFSET $%[3]d)",
		from, argIdx, argIdx+1), args...).Scan(&total, &ids); err != nil {
		return nil, 0, fmt.Errorf("paging collection members: %w", err)
	}
	return ids, total, nil
}

// writeSmartCollectionPage pages a smart collection's query in SQL and writes
// that page of members.
func (h *ItemsHandler) writeSmartCollectionPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, collection *models.LibraryCollection) {
	pageIDs, total, ok, err := h.smartCollectionContentIDPage(r.Context(), session, collection, query.startIndex, query.limit)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if !ok {
		writeJSONWithETag(w, r, emptyQueryResult(query.startIndex))
		return
	}
	if len(pageIDs) == 0 {
		// Empty membership, or a page past the end: preserve the real total
		// so clients that paged beyond the last item still see the size.
		result := emptyQueryResult(query.startIndex)
		result.TotalRecordCount = total
		writeJSONWithETag(w, r, result)
		return
	}
	ordered, episodeTargets, err := h.hydrateCollectionMembers(r.Context(), session, pageIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	routeID := h.codec.EncodeStringID(EncodedIDCollection, collection.ID)
	h.writeListItemsPage(w, r, session, query, routeID, ordered, episodeTargets, total)
}

// collectionOrder is the order the native API lists a collection in for this
// viewer when the request carries no sort, with the viewer it was resolved for.
type collectionOrder struct {
	sort   catalog.QuerySort
	access catalog.AccessFilter
}

// resolveCollectionOrder resolves the order the native API lists collection in
// for the session's viewer: their saved sort, then the collection's default,
// never a sort by a rating the administrator hides. It returns nil when the
// request orders or filters the members itself, when the handler has no
// resolver, or when the collection keeps its own order (stored order, or a
// smart query's own sort), which the paths in handleBoxSetChildren already
// serve.
func (h *ItemsHandler) resolveCollectionOrder(ctx context.Context, session *Session, collection *models.LibraryCollection, query itemsQuery) *collectionOrder {
	if h.resolver == nil || query.sortExplicit || query.hasMemberFilters() {
		return nil
	}
	access := h.collectionViewerAccess(ctx, session)
	qs, ok := h.resolver.EffectiveCollectionSort(ctx, access, userstore.CollectionKindLibrary, collection.ID, collection.SortConfig, catalog.LibraryCollectionOwnSort(collection))
	if !ok {
		return nil
	}
	return &collectionOrder{sort: qs, access: access}
}

// hiddenOwnOrder is the order a smart collection keeps when a request keeps
// its own order (Play all with a non-random SortBy, or a listing with an
// item-type filter) and its query sorts by a rating clients are not shown:
// date added, newest first, as the native API lists it. It returns nil for
// any other collection, whose own order the query or storage gives.
func (h *ItemsHandler) hiddenOwnOrder(ctx context.Context, session *Session, collection *models.LibraryCollection) *collectionOrder {
	if h.resolver == nil {
		return nil
	}
	qs, ok := h.resolver.LibraryCollectionOwnOrder(ctx, collection)
	if !ok {
		return nil
	}
	return &collectionOrder{sort: qs, access: h.collectionViewerAccess(ctx, session)}
}

// collectionViewerAccess is the session's access filter with its user and
// profile set, as the resolver reads saved sorts and user state by them.
func (h *ItemsHandler) collectionViewerAccess(ctx context.Context, session *Session) catalog.AccessFilter {
	access := h.resolveAccessFilter(ctx, session)
	if access.UserID <= 0 {
		access.UserID = session.StreamAppUserID
	}
	if strings.TrimSpace(access.ProfileID) == "" {
		access.ProfileID = session.ProfileID
	}
	return access
}

// libraryCollectionPage pages collection's members in the resolved order and
// reports ok. When the selected user store cannot run that order (a saved sort
// on viewer state a SQLite store does not hold), a smart collection whose own
// sort is by a rating clients are not shown pages in the order every other
// viewer gets, so its hidden sort never ranks the list. Any other collection
// reports ok false, listing nothing: the caller serves it as it does without a
// resolved order, which keeps its stored order or its query's own shown sort.
func (h *ItemsHandler) libraryCollectionPage(ctx context.Context, collection *models.LibraryCollection, order *collectionOrder, offset, limit int) (ids []string, total int, ok bool, err error) {
	ids, total, err = h.resolver.LibraryCollectionPage(ctx, collection, order.access, order.sort, offset, limit)
	if !errors.Is(err, catalog.ErrCatalogStorageUnsupported) {
		return ids, total, true, err
	}
	fallback, hidden := h.resolver.LibraryCollectionHiddenOwnOrder(ctx, collection)
	if !hidden {
		return nil, 0, false, nil
	}
	ids, total, err = h.resolver.LibraryCollectionPage(ctx, collection, order.access, fallback, offset, limit)
	return ids, total, true, err
}

// writeResolvedCollectionPage writes one page of collection's members in the
// resolved order, paged in SQL over the members the viewer can see. It reports
// false, writing nothing, when the selected user store cannot run the order
// and the collection has no order to use instead (libraryCollectionPage); the
// caller then serves the listing as it does without a resolved order.
func (h *ItemsHandler) writeResolvedCollectionPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, collection *models.LibraryCollection, order *collectionOrder) bool {
	ctx := r.Context()
	pageIDs, total, ok, err := h.libraryCollectionPage(ctx, collection, order, query.startIndex, query.limit)
	if !ok {
		return false
	}
	if err != nil {
		writeCompatUpstreamError(w, err)
		return true
	}
	if len(pageIDs) == 0 {
		// Empty membership, or a window past the end: keep the real total so a
		// client that paged beyond the last item still sees the size.
		result := emptyQueryResult(query.startIndex)
		result.TotalRecordCount = total
		writeJSONWithETag(w, r, result)
		return true
	}
	ordered, episodeTargets, err := h.hydrateCollectionMembers(ctx, session, pageIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return true
	}
	routeID := h.codec.EncodeStringID(EncodedIDCollection, collection.ID)
	h.writeListItemsPage(w, r, session, query, routeID, ordered, episodeTargets, total)
	return true
}

// resolvedCollectionMemberIDs lists every member of collection the viewer can
// see, in the resolved order. A store that cannot run the order lists them as
// libraryCollectionPage describes, or as collectionMemberIDs does when the
// collection has no order to use instead.
func (h *ItemsHandler) resolvedCollectionMemberIDs(ctx context.Context, session *Session, collection *models.LibraryCollection, order *collectionOrder) ([]string, error) {
	ids, _, ok, err := h.libraryCollectionPage(ctx, collection, order, 0, 0)
	if !ok {
		return h.collectionMemberIDs(ctx, session, collection)
	}
	return ids, err
}

// sortEpisodeMembers orders episode members by the client's SortBy without
// changing which episodes belong to the collection, so a smart query's own
// limit still decides membership. Keys the episode rows cannot supply keep the
// query's order; ties keep it too, as does a handler without an episode
// repository.
func (h *ItemsHandler) sortEpisodeMembers(ctx context.Context, contentIDs []string, query itemsQuery) ([]string, error) {
	if h.episodeRepo == nil {
		return contentIDs, nil
	}
	episodes, err := h.episodeRepo.GetByIDs(ctx, contentIDs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*models.Episode, len(episodes))
	for _, episode := range episodes {
		byID[episode.ContentID] = episode
	}
	ordered := make([]*models.Episode, 0, len(byID))
	for _, contentID := range contentIDs {
		if episode, ok := byID[contentID]; ok {
			ordered = append(ordered, episode)
		}
	}

	if query.sort == compatBrowseRandomSort {
		rand.Shuffle(len(ordered), func(i, j int) { ordered[i], ordered[j] = ordered[j], ordered[i] })
	} else if compare := episodeSortCompare(query.sort); compare != nil {
		if query.order == catalog.BrowseOrderDescending {
			ascending := compare
			compare = func(a, b *models.Episode) int { return ascending(b, a) }
		}
		slices.SortStableFunc(ordered, compare)
	}
	ids := make([]string, 0, len(ordered))
	for _, episode := range ordered {
		ids = append(ids, episode.ContentID)
	}
	return ids, nil
}

// episodeSortCompare returns an ascending comparison for a mapped browse sort
// key, or nil when episode rows carry no matching field. Missing dates and
// ratings sort first ascending, so they trail a descending sort.
func episodeSortCompare(sortKey string) func(a, b *models.Episode) int {
	switch sortKey {
	case catalog.BrowseSortTitle:
		return func(a, b *models.Episode) int {
			return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		}
	case catalog.BrowseSortReleaseDate, catalog.BrowseSortYear:
		return func(a, b *models.Episode) int { return compareOptional(a.AirDate, b.AirDate, time.Time.Compare) }
	case catalog.BrowseSortCreatedAt:
		return func(a, b *models.Episode) int { return a.CreatedAt.Compare(b.CreatedAt) }
	case catalog.BrowseSortRatingIMDB:
		return func(a, b *models.Episode) int {
			return compareOptional(a.RatingIMDB, b.RatingIMDB, cmp.Compare[float64])
		}
	default:
		return nil
	}
}

// compareOptional orders nil before any value, then compares values.
func compareOptional[T any](a, b *T, compare func(T, T) int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return compare(*a, *b)
}

// smartCollectionLeafType returns the item type of a smart collection whose
// query is scoped to movies or episodes, whose members are therefore all
// playable leaves. Episode-scoped queries only match episodes with a live file
// in a library the viewer may access.
func smartCollectionLeafType(c *models.LibraryCollection) (string, bool) {
	if !catalog.IsLiveQueryType(c.CollectionType) || len(c.QueryDefinition) == 0 {
		return "", false
	}
	var def catalog.QueryDefinition
	if err := json.Unmarshal(c.QueryDefinition, &def); err != nil {
		return "", false
	}
	switch scope := def.Normalize().MediaScope; scope {
	case compatMovieType, compatEpisodeType:
		return scope, true
	default:
		return "", false
	}
}

// Native item types the collection paths branch on.
const (
	compatMovieType   = "movie"
	compatSeriesType  = "series"
	compatEpisodeType = "episode"
)

// collectionMemberIDs returns a collection's member content IDs in collection
// order. Smart (live-query) collections derive membership from a query at read
// time and store no rows in library_collection_items, so ListItems returns
// nothing for them — that previously left smart-collection BoxSets showing a
// non-zero ChildCount but no browsable children. Resolve them via the query
// executor; stored collections keep the materialized ListItems path.
func (h *ItemsHandler) collectionMemberIDs(ctx context.Context, session *Session, collection *models.LibraryCollection) ([]string, error) {
	if catalog.IsLiveQueryType(collection.CollectionType) {
		return h.smartCollectionContentIDs(ctx, session, collection)
	}
	members, err := h.collections.ListItems(ctx, collection.ID)
	if err != nil {
		return nil, err
	}
	contentIDs := make([]string, 0, len(members))
	for _, member := range members {
		contentIDs = append(contentIDs, member.MediaItemID)
	}
	return contentIDs, nil
}

// wantsCollectionLeaves reports whether a BoxSet-children request asks for the
// collection's playable leaves rather than its direct members. Play all and
// Shuffle send Recursive=true with Filters=IsNotFolder (jellyfin-web) or with
// IncludeItemTypes naming Episode but no Series or Season (Android TV,
// Wholphin). Other recursive requests, including ones that only exclude types
// or that also ask for series, keep the member listing so collection pages
// don't fill with episodes. User-state, search, and catalog filters stay on
// the member paths, which already support them.
func (q itemsQuery) wantsCollectionLeaves() bool {
	return q.recursive && (q.isNotFolder || q.includesOnlyLeafTypes) && !q.hasMemberFilters()
}

// handleBoxSetLeaves serves a collection's playable leaves: member movies and
// episodes as they are, and member series expanded to the episodes the viewer
// can see, in the order the members list in: the resolved order when order is
// set (a request with no SortBy), otherwise collection order. Within a series,
// regular seasons play in order and specials (season 0) follow them.
// SortBy=Random shuffles the whole set; any other sort keeps collection order.
// leafType is set for smart collections scoped to movies or episodes, whose
// members are all leaves already.
func (h *ItemsHandler) handleBoxSetLeaves(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, collection *models.LibraryCollection, leafType string, order *collectionOrder) {
	ctx := r.Context()
	if !query.allowsVideo() || (leafType != "" && !query.allowsItemType(leafType)) {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	var contentIDs []string
	var err error
	if order != nil {
		contentIDs, err = h.resolvedCollectionMemberIDs(ctx, session, collection, order)
	} else {
		contentIDs, err = h.collectionMemberIDs(ctx, session, collection)
	}
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	leaves := contentIDs
	if leafType == "" {
		if leaves, err = h.expandCollectionLeaves(ctx, session, query, contentIDs); err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
	}
	if query.sortExplicit && query.sort == compatBrowseRandomSort {
		leaves = slices.Clone(leaves)
		rand.Shuffle(len(leaves), func(i, j int) { leaves[i], leaves[j] = leaves[j], leaves[i] })
	}

	listItems, episodeTargets, err := h.hydrateCollectionMembers(ctx, session, slicePage(leaves, query.startIndex, query.limit))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	routeID := h.codec.EncodeStringID(EncodedIDCollection, collection.ID)
	h.writeListItemsPage(w, r, session, query, routeID, listItems, episodeTargets, len(leaves))
}

// expandCollectionLeaves turns members into playable leaf IDs in the order
// contentIDs lists the members: movies and episodes as they are, series and
// seasons as their visible episodes, each leaf once. Members found nowhere
// are hidden from this session.
func (h *ItemsHandler) expandCollectionLeaves(ctx context.Context, session *Session, query itemsQuery, contentIDs []string) ([]string, error) {
	members, err := h.loadCompatItemsByContentIDs(ctx, session, contentIDs, nil)
	if err != nil {
		return nil, err
	}
	memberTypes := make(map[string]string, len(members))
	for _, member := range members {
		memberTypes[member.ContentID] = strings.ToLower(member.Type)
	}
	var seriesEpisodes, seasonEpisodes map[string][]string
	var episodeMembers map[string]bool
	if query.allowsItemType(compatEpisodeType) {
		if seriesEpisodes, err = h.collectionSeriesEpisodeIDs(ctx, session, members); err != nil {
			return nil, err
		}
		// Members missing from media_items are episodes or seasons of a
		// synced list, or hidden from this session.
		var missing []string
		for _, contentID := range contentIDs {
			if _, ok := memberTypes[contentID]; !ok {
				missing = append(missing, contentID)
			}
		}
		if len(missing) > 0 {
			if episodeMembers, err = h.visibleEpisodeMembers(ctx, session, missing); err != nil {
				return nil, err
			}
			missing = slices.DeleteFunc(missing, func(id string) bool { return episodeMembers[id] })
			if seasonEpisodes, err = h.collectionSeasonEpisodeIDs(ctx, session, missing); err != nil {
				return nil, err
			}
		}
	}

	leaves := make([]string, 0, len(contentIDs))
	seen := make(map[string]bool, len(contentIDs))
	add := func(ids ...string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				leaves = append(leaves, id)
			}
		}
	}
	for _, contentID := range contentIDs {
		switch itemType := memberTypes[contentID]; {
		case itemType == compatSeriesType:
			add(seriesEpisodes[contentID]...)
		case isPlayableItemType(itemType) && query.allowsItemType(itemType):
			add(contentID)
		case episodeMembers[contentID]:
			add(contentID)
		default:
			add(seasonEpisodes[contentID]...)
		}
	}
	return leaves, nil
}

// visibleEpisodeIDs reports which episodes the viewer can see: those with a
// present file serving them in a library the viewer may access. Membership
// alone isn't enough, since playback can mark a file missing before a scan
// removes the episode's episode_libraries row. Until that scan, an
// episode-scoped smart collection, which goes by membership, can still list
// such an episode. Playback-quality limits apply at PlaybackInfo, as for
// every listing. Without a database pool it falls back to live-file presence.
func (h *ItemsHandler) visibleEpisodeIDs(ctx context.Context, session *Session, episodeIDs []string) (map[string]bool, error) {
	if len(episodeIDs) == 0 {
		return map[string]bool{}, nil
	}
	pool := h.compatPool()
	if pool == nil {
		if h.episodeRepo == nil {
			return map[string]bool{}, nil
		}
		return h.episodeRepo.HasFilesByIDs(ctx, episodeIDs)
	}

	access := h.resolveAccessFilter(ctx, session)
	conditions := []string{"el.episode_id = ANY($1)", "NOT (" + catalog.NoServingEpisodeFileSQL + ")"}
	args := []any{episodeIDs}
	if access.AllowedLibraryIDs != nil {
		args = append(args, access.AllowedLibraryIDs)
		conditions = append(conditions, fmt.Sprintf("el.media_folder_id = ANY($%d)", len(args)))
	}
	if len(access.DisabledLibraryIDs) > 0 {
		// Like the catalog's episode queries, membership in any hidden library
		// hides the episode, even when another membership is allowed.
		args = append(args, access.DisabledLibraryIDs)
		conditions = append(conditions, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM episode_libraries el_out WHERE el_out.episode_id = el.episode_id AND el_out.media_folder_id = ANY($%d))",
			len(args)))
	}
	rows, err := pool.Query(ctx, "SELECT DISTINCT el.episode_id FROM episode_libraries el WHERE "+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	visible := make(map[string]bool, len(episodeIDs))
	for rows.Next() {
		var episodeID string
		if err := rows.Scan(&episodeID); err != nil {
			return nil, err
		}
		visible[episodeID] = true
	}
	return visible, rows.Err()
}

// visibleEpisodeMembers reports which of ids are episodes the viewer can
// play as collection members: those whose series they can see, under the
// same library, rating and type limits as the BoxSet's children, with a
// present file, as visibleEpisodeIDs requires. Without a database pool it
// checks the file alone.
func (h *ItemsHandler) visibleEpisodeMembers(ctx context.Context, session *Session, ids []string) (map[string]bool, error) {
	pool := h.compatPool()
	if pool == nil {
		return h.visibleEpisodeIDs(ctx, session, ids)
	}
	members, err := catalog.NewItemRepository(pool).GetListedMembersByIDsWithAccess(ctx, ids, h.resolveAccessFilter(ctx, session))
	if err != nil {
		return nil, err
	}
	episodeIDs := make([]string, 0, len(members))
	for _, member := range members {
		if member.Type == compatEpisodeType {
			episodeIDs = append(episodeIDs, member.ContentID)
		}
	}
	return h.visibleEpisodeIDs(ctx, session, episodeIDs)
}

// collectionSeriesEpisodeIDs lists the visible episode IDs of each series
// member, regular seasons first and specials last. Series members were already
// access-filtered; each episode is checked too, since a series can span
// libraries with different access.
func (h *ItemsHandler) collectionSeriesEpisodeIDs(ctx context.Context, session *Session, members []upstreamListItem) (map[string][]string, error) {
	var seriesIDs []string
	for _, member := range members {
		if strings.EqualFold(member.Type, compatSeriesType) {
			seriesIDs = append(seriesIDs, member.ContentID)
		}
	}
	if len(seriesIDs) == 0 || h.episodeRepo == nil {
		return nil, nil
	}

	episodesBySeries, err := h.episodeRepo.ListBySeriesIDs(ctx, seriesIDs)
	if err != nil {
		return nil, err
	}
	var allIDs []string
	for _, episodes := range episodesBySeries {
		for _, episode := range episodes {
			allIDs = append(allIDs, episode.ContentID)
		}
	}
	visible, err := h.visibleEpisodeIDs(ctx, session, allIDs)
	if err != nil {
		return nil, err
	}

	result := make(map[string][]string, len(episodesBySeries))
	for seriesID, episodes := range episodesBySeries {
		kept := make([]*models.Episode, 0, len(episodes))
		for _, episode := range episodes {
			if visible[episode.ContentID] {
				kept = append(kept, episode)
			}
		}
		slices.SortStableFunc(kept, func(a, b *models.Episode) int {
			if aSpecial, bSpecial := a.SeasonNumber == 0, b.SeasonNumber == 0; aSpecial != bSpecial {
				if aSpecial {
					return 1
				}
				return -1
			}
			if c := cmp.Compare(a.SeasonNumber, b.SeasonNumber); c != 0 {
				return c
			}
			return cmp.Compare(a.EpisodeNumber, b.EpisodeNumber)
		})
		ids := make([]string, 0, len(kept))
		for _, episode := range kept {
			ids = append(ids, episode.ContentID)
		}
		result[seriesID] = ids
	}
	return result, nil
}

// collectionSeasonEpisodeIDs lists, for each of contentIDs that is a season
// the viewer can see, its visible episodes in order.
func (h *ItemsHandler) collectionSeasonEpisodeIDs(ctx context.Context, session *Session, contentIDs []string) (map[string][]string, error) {
	seasons, err := h.fetchCompatSeasonListItems(ctx, session, contentIDs)
	if err != nil || len(seasons) == 0 {
		return nil, err
	}
	return h.visibleSeasonEpisodeIDs(ctx, session, slices.Collect(maps.Keys(seasons)))
}

// visibleSeasonEpisodeIDs lists the episodes of each season that the viewer
// can play, in order. The seasons were already access-filtered; each episode
// is checked too, since a season can span libraries with different access.
func (h *ItemsHandler) visibleSeasonEpisodeIDs(ctx context.Context, session *Session, seasonIDs []string) (map[string][]string, error) {
	if len(seasonIDs) == 0 || h.episodeRepo == nil {
		return nil, nil
	}
	episodesBySeason, err := h.episodeRepo.ListIDsBySeasonIDs(ctx, seasonIDs)
	if err != nil {
		return nil, err
	}
	visible, err := h.visibleEpisodeIDs(ctx, session, slices.Concat(slices.Collect(maps.Values(episodesBySeason))...))
	if err != nil {
		return nil, err
	}
	for seasonID, episodeIDs := range episodesBySeason {
		episodesBySeason[seasonID] = slices.DeleteFunc(episodeIDs, func(id string) bool { return !visible[id] })
	}
	return episodesBySeason, nil
}

// hydrateCollectionMembers resolves collection members to list items in the
// given order, dropping any the session cannot see. Movies and series come
// from media_items; members missing there resolve as episodes, then as
// seasons. Episodes reach a collection through
// episode-scoped smart queries, series expansion for Play all, or a synced
// list of episodes; seasons only through a synced list. The returned
// episode targets carry their season and series context.
func (h *ItemsHandler) hydrateCollectionMembers(ctx context.Context, session *Session, contentIDs []string) ([]upstreamListItem, map[string]compatEpisodeTarget, error) {
	itemsByID, err := h.fetchCompatItemsByContentIDs(ctx, session, contentIDs, nil)
	if err != nil {
		return nil, nil, err
	}
	var missing []string
	for _, contentID := range contentIDs {
		if _, ok := itemsByID[contentID]; !ok {
			missing = append(missing, contentID)
		}
	}
	var episodeTargets map[string]compatEpisodeTarget
	if len(missing) > 0 {
		episodeTargets, err = h.fetchCompatEpisodeTargetsByContentIDsWithDurations(ctx, session, missing, nil)
		if err != nil {
			return nil, nil, err
		}
	}
	var seasons map[string]upstreamListItem
	if len(missing) > len(episodeTargets) {
		rest := make([]string, 0, len(missing)-len(episodeTargets))
		for _, contentID := range missing {
			if _, ok := episodeTargets[contentID]; !ok {
				rest = append(rest, contentID)
			}
		}
		if seasons, err = h.fetchCompatSeasonListItems(ctx, session, rest); err != nil {
			return nil, nil, err
		}
	}
	ordered := make([]upstreamListItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		if item, ok := itemsByID[contentID]; ok {
			ordered = append(ordered, item)
		} else if target, ok := episodeTargets[contentID]; ok {
			ordered = append(ordered, target.Item)
		} else if season, ok := seasons[contentID]; ok {
			ordered = append(ordered, season)
		}
	}
	return ordered, episodeTargets, nil
}

// seasonMemberUserData rolls each season among listItems up from the
// viewer's progress on its episodes they can play, the ones Play all plays.
// A lookup failure leaves the seasons without watch state.
func (h *ItemsHandler) seasonMemberUserData(ctx context.Context, session *Session, listItems []upstreamListItem) map[string]*catalog.SeasonUserData {
	var seasonIDs []string
	for _, item := range listItems {
		if item.Type == compatCatalogTypeSeason {
			seasonIDs = append(seasonIDs, item.ContentID)
		}
	}
	if len(seasonIDs) == 0 || h.episodeRepo == nil {
		return nil
	}
	episodesBySeason, err := h.visibleSeasonEpisodeIDs(ctx, session, seasonIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "loading collection season episodes", "component", "jellycompat", "error", err)
		return nil
	}
	progress, err := resolveProgressForContentIDs(ctx, session, h.userData, slices.Concat(slices.Collect(maps.Values(episodesBySeason))...))
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "loading collection season progress", "component", "jellycompat", "error", err)
		return nil
	}
	result := make(map[string]*catalog.SeasonUserData, len(seasonIDs))
	for _, seasonID := range seasonIDs {
		var counts userstore.SeriesWatchCounts
		for _, episodeID := range episodesBySeason[seasonID] {
			counts.TotalEpisodes++
			if p := progress[episodeID]; p != nil && p.Completed {
				counts.WatchedCount++
			} else if p != nil && p.PositionSeconds > 0 {
				counts.InProgressCount++
			}
		}
		result[seasonID] = catalog.SeasonUserDataFromCounts(counts)
	}
	return result
}

// writeListItemsPage hydrates user state for one page of list items, such as
// collection members, and writes the /Items result, stamping routeID as each
// item's ParentId unless it is empty.
// Detail-level Fields (MediaSources, Path, ...) upgrade each child to its
// detail DTO, as the library-parent browse path does; Infuse treats children
// without them as unplayable. Episode members also get their season and
// series context from episodeTargets. A count-only request (Limit=0) gets
// only the total.
func (h *ItemsHandler) writeListItemsPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, routeID string, listItems []upstreamListItem, episodeTargets map[string]compatEpisodeTarget, total int) {
	if query.countOnly {
		writeJSONWithETag(w, r, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: total, StartIndex: query.startIndex})
		return
	}
	contentIDs := contentIDsFromListItems(listItems)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	var detailsByID map[string]*upstreamItemDetail
	if query.needsDetailFields {
		// Members may span libraries, so the detail fetch is not library-scoped.
		detailsByID = h.batchListItemDetails(r.Context(), session, contentIDs, nil, query.requestedFields)
	}
	var seasonUserData map[string]*catalog.SeasonUserData
	if !query.disableUserData {
		seasonUserData = h.seasonMemberUserData(r.Context(), session, listItems)
	}
	items := make([]baseItemDTO, 0, len(listItems))
	for _, item := range listItems {
		var dto baseItemDTO
		if item.Type == compatCatalogTypeSeason {
			dto = h.mapper.seasonListItem(item, favorites[item.ContentID], seasonUserData[item.ContentID])
		} else if detail, ok := detailsByID[item.ContentID]; ok && detail != nil {
			dto = h.mapper.itemFromDetailWithFields(*detail, favorites[item.ContentID], progress[item.ContentID], query.requestedFields)
		} else {
			dto = h.mapper.itemFromList(item, favorites[item.ContentID], progress[item.ContentID], query.requestedFields)
		}
		if routeID != "" {
			dto.ParentID = routeID
		}
		if target, ok := episodeTargets[item.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSONWithETag(w, r, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       query.startIndex,
	})
}

// prepareSmartCollectionQuery resolves a smart (live-query) collection's stored
// query definition into an executable form: normalized, validated and
// item-limited, over the rules' own libraries, plus the session access filter.
// ok is false when the collection has no executable query (no executor wired,
// or a malformed or invalid definition), so callers degrade to no children
// rather than error and a single bad collection never 500s a browse.
func (h *ItemsHandler) prepareSmartCollectionQuery(ctx context.Context, session *Session, c *models.LibraryCollection) (catalog.QueryDefinition, catalog.AccessFilter, bool) {
	if h.queryExecutor == nil {
		return catalog.QueryDefinition{}, catalog.AccessFilter{}, false
	}

	var def catalog.QueryDefinition
	if len(c.QueryDefinition) > 0 {
		if err := json.Unmarshal(c.QueryDefinition, &def); err != nil {
			slog.DebugContext(ctx, "jellycompat smart collection query definition unmarshal failed", "component", "jellycompat",
				"collection_id", c.ID, "error", err)
			return catalog.QueryDefinition{}, catalog.AccessFilter{}, false
		}
	}
	def = def.Normalize()
	if err := def.ValidateWithOptions(false, false); err != nil {
		slog.DebugContext(ctx, "jellycompat smart collection query definition invalid", "component", "jellycompat",
			"collection_id", c.ID, "error", err)
		return catalog.QueryDefinition{}, catalog.AccessFilter{}, false
	}
	// The rules' own libraries pick the titles (every library when they name
	// none); the session's access filter narrows them to what the viewer may see.
	def = catalog.ApplySmartCollectionItemLimit(def)

	return def, h.resolveAccessFilter(ctx, session), true
}

// smartCollectionContentIDPage resolves a single page of a smart collection's
// member content IDs directly in SQL (OFFSET/LIMIT over the query's own order),
// plus the total membership count. This bounds per-request work to one page
// regardless of collection size — the membership is uncapped, so materializing
// every member to serve one browse page would scale memory and latency with the
// collection. ok is false when the collection has no executable query. A query
// sorted by a rating clients are not shown keeps its members and lists them in
// hiddenOwnOrder instead.
func (h *ItemsHandler) smartCollectionContentIDPage(ctx context.Context, session *Session, c *models.LibraryCollection, offset, limit int) (contentIDs []string, total int, ok bool, err error) {
	if order := h.hiddenOwnOrder(ctx, session, c); order != nil {
		contentIDs, total, err = h.resolver.LibraryCollectionPage(ctx, c, order.access, order.sort, offset, limit)
		return contentIDs, total, err == nil, err
	}
	def, access, prepared := h.prepareSmartCollectionQuery(ctx, session, c)
	if !prepared {
		return nil, 0, false, nil
	}

	items, total, _, err := h.queryExecutor.PreviewPage(ctx, def, access, limit, offset, true)
	if err != nil {
		return nil, 0, false, err
	}

	contentIDs = make([]string, 0, len(items))
	for _, item := range items {
		contentIDs = append(contentIDs, item.ContentID)
	}
	return contentIDs, total, true, nil
}

// smartCollectionContentIDs resolves a live-query (smart) collection's full
// member set at read time, mirroring the web API's loadLiveCollectionItems. The
// returned content IDs are in the smart query's own order, or in hiddenOwnOrder
// when that order is by a rating clients are not shown, and access-filtered
// for the session. Used by the explicit-sort browse path, which re-sorts and
// paginates the membership as an allowlist; the default (no explicit sort) path
// uses smartCollectionContentIDPage to page directly in SQL.
func (h *ItemsHandler) smartCollectionContentIDs(ctx context.Context, session *Session, c *models.LibraryCollection) ([]string, error) {
	if order := h.hiddenOwnOrder(ctx, session, c); order != nil {
		ids, _, err := h.resolver.LibraryCollectionPage(ctx, c, order.access, order.sort, 0, 0)
		return ids, err
	}
	def, access, ok := h.prepareSmartCollectionQuery(ctx, session, c)
	if !ok {
		return nil, nil
	}

	items, total, err := h.queryExecutor.Preview(ctx, def, access, 1)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return nil, nil
	}
	if total > len(items) {
		items, _, err = h.queryExecutor.Preview(ctx, def, access, total)
		if err != nil {
			return nil, err
		}
	}

	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		contentIDs = append(contentIDs, item.ContentID)
	}
	return contentIDs, nil
}

// compatCollectionCountAccess is the access a BoxSet is counted with: the
// viewer's limits without its profile. BoxSet children list every member,
// including ones a server collection hides from the profile because it has
// watched them, so the count leaves the viewer's watch state out too.
func compatCollectionCountAccess(access catalog.AccessFilter) catalog.AccessFilter {
	access.UserID, access.ProfileID = 0, ""
	return access
}

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// QueryCollectionItemsBySort loads collection members through the catalog
// query executor, applying an optional personal-collection display filter and
// the resolved sort before the database limit. This keeps rail queries bounded
// without changing the full-match total returned to callers.
func QueryCollectionItemsBySort(
	ctx context.Context,
	pool *pgxpool.Pool,
	contentIDs []string,
	qs QuerySort,
	access AccessFilter,
	limit int,
	displayQueryDefinition string,
) ([]*models.MediaItem, int, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	def := QueryDefinition{Sort: qs}
	if trimmed := strings.TrimSpace(displayQueryDefinition); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &def); err != nil {
			return nil, 0, fmt.Errorf("parsing collection display_query_definition: %w", err)
		}
		// Display fragments are filter-only. Never let stale or malformed stored
		// execution fields expand scope, replace the selected sort, or set a
		// different limit.
		def.MediaScope = ""
		def.LibraryIDs = nil
		def.Sort = qs
		def.Limit = nil
	}

	queryAccess := access
	if access.AllowedContentIDs != nil {
		queryAccess.AllowedContentIDs = intersectContentIDs(contentIDs, access.AllowedContentIDs)
	} else {
		queryAccess.AllowedContentIDs = contentIDs
	}

	if limit <= 0 || limit > len(contentIDs) {
		limit = len(contentIDs)
	}
	executor := &QueryExecutor{Pool: pool}
	items, total, err := executor.Preview(ctx, def.Normalize(), queryAccess, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("querying collection items by %q: %w", qs.Field, err)
	}
	return items, total, nil
}

// CollectionOwnOrder is the order a collection lists its members in when no
// sort was chosen for it, from its own query. A stored collection keeps its
// stored order (ok == false). A smart collection keeps its query's own order
// (ok == false) unless that sort is by a rating sel hides: then it lists the
// members the query's sort and limit select by date added, newest first
// (ok == true). The members stay the same, so only their order changes.
func CollectionOwnOrder(sel ratingsources.Selection, ownSort QuerySort, smart bool) (QuerySort, bool) {
	if !smart || !HiddenRatingSort(sel, NormalizeQuerySort(ownSort).Field) {
		return QuerySort{}, false
	}
	return ratingFallbackSort(), true
}

// CollectionDefaultOrder is the order a collection lists its members in when
// the viewer chose none: the creator's sort_config when sel shows it,
// otherwise CollectionOwnOrder. sortConfig is the parsed sort_config, with
// hasSortConfig false for an absent or unusable one. Every reader that picks a
// collection's default order asks this one rule: the collection's page, its
// rails and its collage.
func CollectionDefaultOrder(sel ratingsources.Selection, sortConfig QuerySort, hasSortConfig bool, ownSort QuerySort, smart bool) (QuerySort, bool) {
	if hasSortConfig && SortShown(sel, sortConfig) {
		return sortConfig, true
	}
	return CollectionOwnOrder(sel, ownSort, smart)
}

// EffectiveCollectionSort resolves the order a collection's items are shown in
// when the request itself carries no sort. Precedence, highest first:
//
//  1. the viewing profile's saved override, set by changing the sort while
//     browsing the collection, and sticky from then on;
//  2. the default sort the collection's creator configured (sort_config);
//  3. the collection's own order, signaled by ok == false: stored order for a
//     stored collection, the query's own order for a smart one.
//
// A sort by a rating the administrator hides never applies: each rule that
// would pick one is skipped. A smart collection whose own sort is hidden lists
// its members by date added, newest first (ok == true), so a capped query
// keeps the titles it holds.
//
// An override row with an empty sort field is a real choice ("keep source
// order") and short-circuits the creator's default, which is why it falls to
// the collection's own order rather than through to sort_config.
//
// ownSort is a smart collection's own query sort, and empty for a stored one.
//
// Creator defaults for library collections stay user-agnostic because they are
// shared. A viewer override is profile-scoped, however, so personalized fields
// (progress, date viewed, plays) are valid for either collection kind.
func (r *CatalogResolver) EffectiveCollectionSort(
	ctx context.Context,
	access AccessFilter,
	kind string,
	collectionID string,
	sortConfig []byte,
	ownSort QuerySort,
) (QuerySort, bool) {
	smart := strings.TrimSpace(ownSort.Field) != ""
	defaultSort, hasDefault := ParseCollectionDefaultSort(sortConfig, kind == userstore.CollectionKindUser)

	if pref := r.collectionSortOverride(ctx, access, kind, collectionID); pref != nil {
		if strings.TrimSpace(pref.SortField) == "" {
			return CollectionOwnOrder(r.ratingSelection(ctx, ownSort), ownSort, smart)
		}
		if qs, ok := NormalizeCollectionSort(pref.SortField, pref.SortOrder, true); ok {
			if SortShown(r.ratingSelection(ctx, qs), qs) {
				return qs, true
			}
			// A saved sort by a rating clients are not shown is skipped, as
			// one that no longer validates is.
		}
		// A stored override that no longer validates (a sort field retired from
		// the vocabulary) falls back to the creator's default rather than
		// failing the browse.
	}

	return CollectionDefaultOrder(r.ratingSelection(ctx, defaultSort, ownSort), defaultSort, hasDefault, ownSort, smart)
}

// LibraryCollectionOwnOrder is CollectionOwnOrder for c under the rating
// sources clients are shown: the order c lists its members in when it keeps
// its own order. ok is true only for a smart collection whose own sort is by a
// rating clients are not shown, which then lists date added, newest first.
func (r *CatalogResolver) LibraryCollectionOwnOrder(ctx context.Context, c *models.LibraryCollection) (QuerySort, bool) {
	own := LibraryCollectionOwnSort(c)
	return CollectionOwnOrder(r.ratingSelection(ctx, own), own, strings.TrimSpace(own.Field) != "")
}

// LibraryCollectionHiddenOwnOrder is the order c lists its members in for a
// viewer whose saved sort the selected user store cannot run, when c is a
// smart collection whose own sort is by a rating clients are not shown. It is
// the order every other viewer gets without a saved sort: the creator's
// default when it is shown, otherwise date added, newest first. ok is false
// for any other collection, which keeps the order its own query or storage
// gives.
func (r *CatalogResolver) LibraryCollectionHiddenOwnOrder(ctx context.Context, c *models.LibraryCollection) (QuerySort, bool) {
	own := LibraryCollectionOwnSort(c)
	smart := strings.TrimSpace(own.Field) != ""
	defaultSort, hasDefault := ParseCollectionDefaultSort(c.SortConfig, false)
	sel := r.ratingSelection(ctx, defaultSort, own)
	if _, hidden := CollectionOwnOrder(sel, own, smart); !hidden {
		return QuerySort{}, false
	}
	return CollectionDefaultOrder(sel, defaultSort, hasDefault, own, smart)
}

// isHiddenOwnFallback reports whether qs is the date-added order c falls to
// because its own sort is by a rating clients are not shown and no shown
// creator default replaces it. A listing in that order reads the date each
// title entered the query's libraries; a sort a viewer or the creator chose
// reads the catalog dates, whatever its field. A chosen date-added sort on
// such a collection reads as the fallback, as the same order cannot tell the
// two apart across the pages of one listing.
func (r *CatalogResolver) isHiddenOwnFallback(ctx context.Context, c *models.LibraryCollection, qs QuerySort) bool {
	own := LibraryCollectionOwnSort(c)
	if strings.TrimSpace(own.Field) == "" || strings.TrimSpace(qs.Field) == "" {
		return false
	}
	defaultSort, hasDefault := ParseCollectionDefaultSort(c.SortConfig, false)
	sel := r.ratingSelection(ctx, defaultSort, own)
	if hasDefault && SortShown(sel, defaultSort) {
		return false
	}
	fallback, hidden := CollectionOwnOrder(sel, own, true)
	return hidden && NormalizeQuerySort(qs) == fallback
}

// LibraryCollectionOwnSort is the order a smart library collection's own query
// lists its members in, and the empty sort for any other collection.
func LibraryCollectionOwnSort(c *models.LibraryCollection) QuerySort {
	if c == nil {
		return QuerySort{}
	}
	return collectionOwnSort(c.CollectionType, c.QueryDefinition)
}

// collectionOwnSort reads the sort of a smart collection's query definition.
// A stored collection, and a query that does not parse, have none: the paths
// that read the definition report its error themselves.
func collectionOwnSort(collectionType string, queryDefinition []byte) QuerySort {
	if !IsLiveQueryType(collectionType) {
		return QuerySort{}
	}
	def, err := parseCatalogCollectionQueryDefinition(queryDefinition)
	if err != nil {
		return QuerySort{}
	}
	return def.Sort
}

// OrderCollectionItemsBySort reorders already-loaded collection members by a
// resolved sort, returning them in that order.
//
// Ordering runs through the catalog query executor constrained to the member
// IDs, so a rail orders items exactly as the collection's browse page does —
// same NULLS LAST handling, same sort_title collation — rather than through a
// second, drifting in-memory comparator. An empty sort field returns items
// untouched (source order). Items the executor does not return (no longer
// visible to this access scope) are dropped, matching the browse path.
func OrderCollectionItemsBySort(
	ctx context.Context,
	pool *pgxpool.Pool,
	items []*models.MediaItem,
	qs QuerySort,
	access AccessFilter,
) ([]*models.MediaItem, error) {
	if strings.TrimSpace(qs.Field) == "" || len(items) == 0 {
		return items, nil
	}

	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && strings.TrimSpace(item.ContentID) != "" {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return items, nil
	}

	ordered, _, err := QueryCollectionItemsBySort(ctx, pool, ids, qs, access, len(ids), "")
	if err != nil {
		return nil, fmt.Errorf("ordering collection items by %q: %w", qs.Field, err)
	}

	// Preview returns freshly loaded rows; re-project onto the caller's items so
	// any enrichment already applied to them survives the reorder.
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		if item != nil {
			byID[item.ContentID] = item
		}
	}
	result := make([]*models.MediaItem, 0, len(ordered))
	for _, item := range ordered {
		if item == nil {
			continue
		}
		if original, ok := byID[item.ContentID]; ok {
			result = append(result, original)
		}
	}
	return result, nil
}

// collectionSortOverride loads the viewing profile's saved sort for a
// collection, or nil when there is none. A lookup failure is logged and treated
// as "no override": a browse must not fail because a preference row could not
// be read.
func (r *CatalogResolver) collectionSortOverride(
	ctx context.Context,
	access AccessFilter,
	kind string,
	collectionID string,
) *userstore.CollectionSortPreference {
	if r.storeProvider == nil || access.UserID <= 0 || strings.TrimSpace(access.ProfileID) == "" {
		return nil
	}
	store, err := r.storeProvider.ForUser(ctx, access.UserID)
	if err != nil || store == nil {
		if err != nil {
			slog.WarnContext(ctx, "loading user store for collection sort preference",
				"collection_kind", kind, "collection_id", collectionID, "error", err)
		}
		return nil
	}
	pref, err := store.GetCollectionSortPreference(ctx, access.ProfileID, kind, collectionID)
	if err != nil {
		slog.WarnContext(ctx, "loading collection sort preference",
			"collection_kind", kind, "collection_id", collectionID, "error", err)
		return nil
	}
	return pref
}

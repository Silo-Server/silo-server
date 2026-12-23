package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// A server collection's stored count is every member it has: the stored
// members of a curated or synced collection, or for a smart collection the
// matches the smart-count refresher found with no access filter. A viewer
// whose access narrows the catalog opens fewer members than that, so user
// surfaces show it ViewerCollectionCounts instead (#2828).

// NarrowsCatalog reports whether access can hide a title that an unfiltered
// read lists: a library allowlist or disabled libraries, a content allowlist,
// maturity limits, excluded media types, or a playback-quality ceiling, which
// hides movies with no file within it. Without any of them, a server
// collection's stored count is already what the viewer opens. Viewer request
// filters never set a content allowlist; it is listed so that a filter
// carrying one is never treated as unrestricted.
func (f AccessFilter) NarrowsCatalog() bool {
	limits := f.MaturityLimits
	return f.AllowedLibraryIDs != nil || len(f.DisabledLibraryIDs) > 0 || f.AllowedContentIDs != nil ||
		limits.Active() || len(f.ExcludedMediaTypes) > 0 || access.NormalizePlaybackQuality(f.MaxPlaybackQuality) != ""
}

// onlyCeiling is f's playback-quality ceiling when nothing else narrows the
// viewer's catalog, or "".
func (f AccessFilter) onlyCeiling() string {
	if f.CeilingChecked().NarrowsCatalog() {
		return ""
	}
	return access.NormalizePlaybackQuality(f.MaxPlaybackQuality)
}

// ViewerCollectionCount is what one server collection shows a viewer.
type ViewerCollectionCount struct {
	// Count is the members the viewer can open.
	Count int
	// HidesMembers reports that the collection has members and the viewer
	// can open none of them.
	HidesMembers bool
}

// ViewerCollectionCounts returns what each server collection shows the viewer
// described by access, keyed by collection ID, counted the way the
// collection's catalog page counts its members. It returns nil when access
// narrows nothing and no collection hides watched titles from the viewer,
// since the stored counts are then the viewer's, and otherwise a non-nil map.
// Stored members are counted in one statement; smart collections run their
// count queries in concurrent batches, and those the viewer can open nothing
// in are counted again without the viewer's access, because their cached
// count may predate their current members. A collection whose count could not
// be read is absent from the result, and the error says why.
//
// A collection that hides watched titles counts, for a viewer with a profile,
// only the members that profile has not watched, so its card matches its
// page; the other collections then keep their stored counts when access
// narrows nothing. For such a viewer, a hiding collection whose unwatched
// count fails keeps its stored count rather than dropping out of the list.
func (r *LibraryCollectionRepository) ViewerCollectionCounts(ctx context.Context, collections []*models.LibraryCollection, access AccessFilter) (map[string]ViewerCollectionCount, error) {
	narrows := access.NarrowsCatalog()
	var hiding, rest []*models.LibraryCollection
	for _, c := range collections {
		switch {
		case c == nil:
		case LibraryCollectionDisplayFor(c, access) != "":
			hiding = append(hiding, c)
		default:
			rest = append(rest, c)
		}
	}
	if !narrows && len(hiding) == 0 {
		return nil, nil
	}
	shared := stripCatalogUserScope(access)
	counts := make(map[string]ViewerCollectionCount, len(collections))
	var restErr, emptyErr error
	if narrows {
		counts, restErr = r.accessCollectionCounts(ctx, rest, shared)
	} else {
		for _, c := range rest {
			counts[c.ID] = ViewerCollectionCount{Count: c.ItemCount}
		}
	}
	unwatched, unwatchedErr := r.countUnwatchedMembers(ctx, hiding, access)
	// One that shows the viewer nothing is told apart, as any collection is,
	// from one whose members the viewer's access hides.
	var empty []*models.LibraryCollection
	for _, c := range hiding {
		n, ok := unwatched[c.ID]
		if !ok {
			if !narrows {
				// The viewer could open every member before; a failed
				// count must not hide the card from them.
				counts[c.ID] = ViewerCollectionCount{Count: c.ItemCount}
			}
			continue
		}
		counts[c.ID] = ViewerCollectionCount{Count: n}
		if n == 0 && narrows {
			empty = append(empty, c)
		}
	}
	if len(empty) > 0 {
		var visible map[string]ViewerCollectionCount
		visible, emptyErr = r.accessCollectionCounts(ctx, empty, shared)
		for _, c := range empty {
			if v, ok := visible[c.ID]; ok {
				counts[c.ID] = ViewerCollectionCount{HidesMembers: v.HidesMembers}
			} else {
				delete(counts, c.ID)
			}
		}
	}
	return counts, errors.Join(restErr, unwatchedErr, emptyErr)
}

// countUnwatchedMembers counts, for each collection, the members the viewer
// in access opens and has not watched, as the collection's page lists them.
// One whose count could not be read is absent from the result.
func (r *LibraryCollectionRepository) countUnwatchedMembers(ctx context.Context, collections []*models.LibraryCollection, access AccessFilter) (map[string]int, error) {
	counts := make(map[string]int, len(collections))
	var queries []collectionCountStatement
	var failures []error
	shared := stripCatalogUserScope(access)
	for _, c := range collections {
		display := LibraryCollectionDisplayFor(c, access)
		var sql string
		var args []any
		var err error
		if collectionUsesLiveQuery(c) {
			var membership LibraryCollectionMembership
			membership, err = ResolveLibraryCollectionMembership(c, shared, ratingsources.Selection{})
			if err == nil && membership.OutOfScope {
				counts[c.ID] = 0
				continue
			}
			if err == nil {
				sql, args, err = displayedMemberCountQuery("", nil, &membership.Query, display, shared, access)
			}
		} else {
			sql, args, err = displayedMemberCountQuery(libraryMembershipSourceWhere, []any{c.ID}, nil, display, shared, access)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("collection %s: %w", c.ID, err))
			continue
		}
		queries = append(queries, collectionCountStatement{id: c.ID, sql: sql, args: args})
	}
	batchCounts, batchFailures := runCollectionCountStatements(ctx, r.pool, queries)
	maps.Copy(counts, batchCounts)
	return counts, errors.Join(append(failures, batchFailures...)...)
}

// cachedQualityCounts reads the counts SmartCountRefresher keeps of smart
// collections for a viewer whose only limit is the playback-quality ceiling
// quality. One it has not counted under its current rules and total is absent.
func (r *LibraryCollectionRepository) cachedQualityCounts(ctx context.Context, collections []*models.LibraryCollection, quality string) (map[string]int, error) {
	counts := make(map[string]int, len(collections))
	if quality == "" {
		return counts, nil
	}
	smart := slices.DeleteFunc(slices.Clone(collections), func(c *models.LibraryCollection) bool {
		return c == nil || !collectionUsesLiveQuery(c)
	})
	if len(smart) == 0 {
		return counts, nil
	}
	column := "within_1080p"
	if quality == access.PlaybackQuality4K {
		column = "within_2160p"
	}
	rows, err := r.pool.Query(ctx, `
		SELECT qc.collection_id, qc.`+column+`
		FROM library_collection_quality_counts qc
		JOIN library_collections lc ON lc.id = qc.collection_id
			AND lc.smart_rule_generation = qc.rule_generation AND lc.item_count_cached = qc.total
		WHERE qc.collection_id = ANY($1) AND qc.`+column+` IS NOT NULL`, collectionIDs(smart))
	if err != nil {
		return nil, fmt.Errorf("reading smart collection counts by quality: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scanning smart collection count by quality: %w", err)
		}
		counts[id] = n
	}
	return counts, rows.Err()
}

func collectionIDs(collections []*models.LibraryCollection) []string {
	ids := make([]string, 0, len(collections))
	for _, c := range collections {
		ids = append(ids, c.ID)
	}
	return ids
}

// accessCollectionCounts is ViewerCollectionCounts for a viewer whose access
// narrows the catalog, before any collection hides watched titles.
//
// A viewer whose only limit is a playback-quality ceiling is shown the numbers
// already at hand, as a viewer without limits is: the listing's own count of
// stored members, and the refresher's count of smart ones. A collection where
// those find nothing is counted live, since it may be hidden for it.
func (r *LibraryCollectionRepository) accessCollectionCounts(ctx context.Context, collections []*models.LibraryCollection, access AccessFilter) (map[string]ViewerCollectionCount, error) {
	counts := make(map[string]ViewerCollectionCount, len(collections))
	var stored []*models.LibraryCollection
	var smart []*models.LibraryCollection
	var failures []error
	var ruledOut []*models.LibraryCollection // stored ones the ceiling leaves nothing of
	quality := access.onlyCeiling()
	cached, err := r.cachedQualityCounts(ctx, collections, quality)
	if err != nil {
		failures = append(failures, err)
	}
	for _, c := range collections {
		switch {
		case c == nil:
		case cached[c.ID] > 0:
			counts[c.ID] = ViewerCollectionCount{Count: cached[c.ID]}
		case collectionUsesLiveQuery(c):
			smart = append(smart, c)
		case quality == "" || c.ItemCountQuality != quality:
			stored = append(stored, c)
		case c.ItemCount > 0:
			counts[c.ID] = ViewerCollectionCount{Count: c.ItemCount}
		default:
			ruledOut = append(ruledOut, c)
		}
	}
	if len(ruledOut) > 0 {
		everyone, err := r.countVisibleStoredMembers(ctx, collectionIDs(ruledOut), AccessFilter{})
		if err != nil {
			failures = append(failures, err)
		} else {
			for _, c := range ruledOut {
				counts[c.ID] = ViewerCollectionCount{HidesMembers: everyone[c.ID] > 0}
			}
		}
	}
	if len(stored) > 0 {
		visible, err := r.countVisibleStoredMembers(ctx, collectionIDs(stored), access)
		if err != nil {
			failures = append(failures, err)
		} else {
			// The stored count is read live, so it says whether members exist.
			for _, c := range stored {
				n := visible[c.ID]
				counts[c.ID] = ViewerCollectionCount{Count: n, HidesMembers: n == 0 && c.ItemCount > 0}
			}
		}
	}
	visible, err := r.countSmartCollections(ctx, smart, access)
	if err != nil {
		failures = append(failures, err)
	}
	var none []*models.LibraryCollection
	for _, c := range smart {
		n, ok := visible[c.ID]
		switch {
		case !ok:
		case n > 0:
			counts[c.ID] = ViewerCollectionCount{Count: n}
		default:
			none = append(none, c)
		}
	}
	everyone, err := r.countSmartCollections(ctx, none, AccessFilter{})
	if err != nil {
		failures = append(failures, err)
	}
	for _, c := range none {
		if n, ok := everyone[c.ID]; ok {
			counts[c.ID] = ViewerCollectionCount{HidesMembers: n > 0}
		}
	}
	return counts, errors.Join(failures...)
}

// countSmartCollections counts the members each smart collection lists under
// access, as its catalog page resolves them: its rules over their own
// libraries narrowed to access's, with its item limit. A collection whose count could
// not be read is absent from the result.
func (r *LibraryCollectionRepository) countSmartCollections(ctx context.Context, collections []*models.LibraryCollection, access AccessFilter) (map[string]int, error) {
	counts := make(map[string]int, len(collections))
	var queries []collectionCountStatement
	var failures []error
	for _, c := range collections {
		membership, err := ResolveLibraryCollectionMembership(c, access, ratingsources.Selection{})
		if err != nil {
			failures = append(failures, fmt.Errorf("collection %s: %w", c.ID, err))
			continue
		}
		if membership.OutOfScope {
			counts[c.ID] = 0
			continue
		}
		executor := &QueryExecutor{Scope: membership.Query.MediaScope}
		sql, args, err := executor.buildCountQuery(membership.Query, access)
		if err != nil {
			failures = append(failures, fmt.Errorf("collection %s: %w", c.ID, err))
			continue
		}
		queries = append(queries, collectionCountStatement{id: c.ID, sql: sql, args: args})
	}
	batchCounts, batchFailures := runCollectionCountStatements(ctx, r.pool, queries)
	maps.Copy(counts, batchCounts)
	return counts, errors.Join(append(failures, batchFailures...)...)
}

// CollectionsShownToViewer returns copies of the server collections a user
// surface lists for a viewer, carrying that viewer's counts from
// ViewerCollectionCounts. With nil counts every collection is listed as
// stored. Otherwise a collection is left out when its count could not be read,
// or when it has members the viewer can open none of: either way its card
// would name titles the viewer's limits may hide, and a stored count would
// say how many. One that is empty for everyone stays listed.
func CollectionsShownToViewer(collections []*models.LibraryCollection, counts map[string]ViewerCollectionCount) []*models.LibraryCollection {
	if counts == nil {
		return collections
	}
	shown := make([]*models.LibraryCollection, 0, len(collections))
	for _, c := range collections {
		n, ok := counts[c.ID]
		if !ok || n.HidesMembers {
			continue
		}
		viewed := *c
		viewed.ItemCount = n.Count
		shown = append(shown, &viewed)
	}
	return shown
}

// countVisibleStoredMembers counts the stored members of each collection that
// access admits and the collection's catalog page lists. Collections with
// none are absent from the result.
func (r *LibraryCollectionRepository) countVisibleStoredMembers(ctx context.Context, collectionIDs []string, access AccessFilter) (map[string]int, error) {
	counts := make(map[string]int, len(collectionIDs))
	if access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0 {
		return counts, nil
	}
	sql, args := buildCountVisibleStoredMembersSQL(collectionIDs, access)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("counting visible library collection members: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scanning library collection member count: %w", err)
		}
		counts[id] = n
	}
	return counts, rows.Err()
}

func buildCountVisibleStoredMembersSQL(collectionIDs []string, access AccessFilter) (string, []any) {
	args := []any{collectionIDs}
	argIdx := 2
	var sql strings.Builder
	sql.WriteString(`SELECT lci.collection_id, COUNT(*)
            FROM library_collection_items lci
            JOIN media_items mi ON mi.content_id = lci.media_item_id
            WHERE lci.collection_id = ANY($1)`)
	for _, c := range listedItemAccessConditions(access, &args, &argIdx) {
		sql.WriteString("\n            AND " + c)
	}
	// The catalog page a collection card opens never lists manga chapters.
	sql.WriteString("\n            AND " + MangaChapterExclusionWhere("mi"))
	sql.WriteString("\n            GROUP BY lci.collection_id")
	return sql.String(), args
}

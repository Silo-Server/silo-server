package catalog

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// LibraryCollectionMembership says where a library collection's members come
// from: its stored items, or for a live collection the titles Query matches
// when it is read.
type LibraryCollectionMembership struct {
	// Live is true when Query selects the members and false when they are the
	// collection's stored items.
	Live bool
	// Query selects a live collection's members: its rules narrowed to the
	// requested scope, with the smart item limit applied. Its sort and limit
	// decide which titles are members.
	Query QueryDefinition
	// OutOfScope reports that a live collection has no members because none of
	// the libraries its rules draw from, or none of the libraries it shows in,
	// is in scope. Query must not run then: its empty LibraryIDs would mean
	// every library.
	OutOfScope bool
	// Sort is the order the members are listed in when the viewer picks none:
	// the creator's default from sort_config, otherwise Query's own sort for a
	// live collection. A default or own sort by a rating clients are not shown
	// is skipped: a live collection then lists the members its query selects by
	// date added, newest first. It is empty for a stored collection without a
	// shown default, which keeps its curated order.
	Sort QuerySort
	// FallbackSort is true when Sort is that date-added fallback. Only the
	// fallback reads the date each title entered the query's libraries; a sort
	// the creator or the query chose reads the catalog dates.
	FallbackSort bool
}

// capped reports whether the query's own limit picks the members, rather than
// every match being one.
func (m LibraryCollectionMembership) capped() bool {
	return m.Query.Limit != nil && *m.Query.Limit < DefaultSmartCollectionItemLimit
}

// ResolveLibraryCollectionMembership decides how a library collection's
// members are read, for every reader that lists them (rails, the collection's
// browse page, collages), so they all agree.
//
// collection_type alone decides, matching how members are written: only a
// smart collection is live, and it never stores items (sync refuses it). Every
// other type keeps its members in library_collection_items, written by manual
// edits and syncs. A query_definition on a non-smart collection is ignored:
// the admin API accepts one on any type, and a PATCH without collection_type
// normalizes it as smart, but neither makes the collection live.
//
// access is the reader's: its AllowedLibraryIDs list the libraries the reader
// may list, nil for no limit, and its disabled libraries can't make the
// collection reachable. Library collections are shared across profiles, so a
// query with per-profile rules or sorts is an error.
//
// sel is the rating sources clients are shown: a default or own sort by a
// source it hides is skipped.
func ResolveLibraryCollectionMembership(c *models.LibraryCollection, access AccessFilter, sel ratingsources.Selection) (LibraryCollectionMembership, error) {
	defaultSort, hasDefaultSort := ParseCollectionDefaultSort(c.SortConfig, false)
	if !IsLiveQueryType(c.CollectionType) {
		m := LibraryCollectionMembership{}
		if qs, ok := CollectionDefaultOrder(sel, defaultSort, hasDefaultSort, QuerySort{}, false); ok {
			m.Sort = qs
		}
		return m, nil
	}

	def, err := parseCatalogCollectionQueryDefinition(c.QueryDefinition)
	if err != nil {
		return LibraryCollectionMembership{}, err
	}
	if err := def.ValidateWithOptions(false, false); err != nil {
		return LibraryCollectionMembership{}, err
	}
	m := LibraryCollectionMembership{Live: true, Sort: def.Sort}
	if qs, ok := CollectionDefaultOrder(sel, defaultSort, hasDefaultSort, def.Sort, true); ok {
		m.Sort = qs
		// A shown default is returned as chosen; any other order returned is
		// the fallback for a hidden own sort.
		m.FallbackSort = !hasDefaultSort || !SortShown(sel, defaultSort)
	}

	// The rules' own libraries are where its titles come from, every library
	// when they name none. The collection's libraries only decide which
	// Collections tabs show it, so they never narrow the rules. A reader who
	// can't reach any of those libraries lists none of it, as the collection's
	// own page refuses them (CanAccessLibraryCollection).
	placement := c.LibraryIDs
	if len(placement) == 0 && c.LibraryID > 0 {
		placement = []int{c.LibraryID}
	}
	if len(placement) > 0 {
		if _, none := access.LibraryScope(placement); none {
			m.OutOfScope = true
		}
	}
	if scope := access.AllowedLibraryIDs; scope != nil {
		if len(def.LibraryIDs) == 0 {
			def.LibraryIDs = slices.Clone(scope)
		} else {
			def.LibraryIDs = intersectInts(def.LibraryIDs, scope)
		}
		m.OutOfScope = m.OutOfScope || len(def.LibraryIDs) == 0
	}
	m.Query = ApplySmartCollectionItemLimit(def)
	return m, nil
}

// PreviewLiveLibraryCollection lists up to limit members of a live collection
// in m.Sort order, with the number of members access admits. It orders them
// the way the collection's browse page does: a sort other than the query's own
// reorders the members without choosing different ones, so a capped query
// keeps the titles its own sort ranks first. The members never depend on the
// viewer's profile, because library collections are shared; display
// (LibraryCollectionDisplayFor) then hides some of them from the viewer in
// access.
func PreviewLiveLibraryCollection(ctx context.Context, pool *pgxpool.Pool, m LibraryCollectionMembership, access AccessFilter, display string, limit int) ([]*models.MediaItem, int, error) {
	return previewLiveLibraryCollection(ctx, pool, m, access, display, limit, true)
}

// previewLiveLibraryCollection is PreviewLiveLibraryCollection, counting the
// members only when includeTotal is set.
func previewLiveLibraryCollection(ctx context.Context, pool *pgxpool.Pool, m LibraryCollectionMembership, access AccessFilter, display string, limit int, includeTotal bool) ([]*models.MediaItem, int, error) {
	if !m.Live || m.OutOfScope {
		return []*models.MediaItem{}, 0, nil
	}
	if display != "" {
		// As below: the query's own sort and the fallback read the date each
		// title entered the query's libraries; a chosen default reads the
		// catalog dates.
		libraryDates := m.FallbackSort || m.Sort == m.Query.Sort
		executor, outer, err := displayedMembersExecutor(QueryExecutor{Pool: pool}, m.Query, display, m.Sort, libraryDates, stripCatalogUserScope(access))
		if err != nil {
			return nil, 0, err
		}
		items, total, _, err := executor.PreviewPage(ctx, outer, access, limit, 0, includeTotal)
		return items, total, err
	}
	access = stripCatalogUserScope(access)
	executor := &QueryExecutor{Pool: pool, Scope: m.Query.MediaScope}
	def := m.Query
	if m.Sort != def.Sort {
		predicate, args, err := listedDefinitionPredicate(ctx, executor, def, access)
		if err != nil {
			return nil, 0, err
		}
		executor.SourceWhere, executor.SourceArgs = predicate, args
		def = QueryDefinition{Sort: m.Sort}
		if m.FallbackSort {
			// The fallback keeps the query's libraries, so date added reads the
			// date each title entered them, as the query's own listing does.
			def.LibraryIDs = m.Query.LibraryIDs
		}
	}
	items, total, _, err := executor.PreviewPage(ctx, def, access, limit, 0, includeTotal)
	return items, total, err
}

// PreviewLibraryCollectionCursorPage pages a smart server collection's
// members, def, for the viewer in access, less those display
// (LibraryCollectionDisplayFor) hides from that viewer.
func PreviewLibraryCollectionCursorPage(ctx context.Context, executor *QueryExecutor, def QueryDefinition, display string, access AccessFilter, limit int, after *QueryCursor) (QueryCursorPage, error) {
	if display == "" {
		return executor.PreviewCursorPage(ctx, def, access, limit, after, false)
	}
	// The page lists in the query's own sort, which reads the date each title
	// entered the query's libraries, as the page without display does.
	scoped, outer, err := displayedMembersExecutor(*executor, def, display, def.Sort, true, stripCatalogUserScope(access))
	if err != nil {
		return QueryCursorPage{}, err
	}
	return scoped.PreviewCursorPage(ctx, outer, access, limit, after, false)
}

// displayedMembersExecutor reads def's members as base's source, with the
// viewer's user scope stripped since members are shared, and returns the
// display filter as the query to run over them in sort order with the
// viewer's access. Its ORDER/LIMIT stay inside the source, so a capped
// collection picks its members before the filter hides any. An uncapped one
// picks every match, so its query takes the filter's rules directly where it
// can, which spares sorting all its members to list a few.
//
// libraryDates orders date added by when each title entered def's libraries
// rather than the catalog.
//
// memberAccess reads the members: a server collection's are shared, so its
// callers strip the viewer's user scope from it.
func displayedMembersExecutor(base QueryExecutor, def QueryDefinition, display string, sort QuerySort, libraryDates bool, memberAccess AccessFilter) (*QueryExecutor, QueryDefinition, error) {
	outer, err := displayFilterDefinition(display)
	if err != nil {
		return nil, outer, err
	}
	base.Scope = def.MediaScope
	if base.BaseRelationSQL != "" {
		base.BaseRelationSQL = catalogBaseRelationForScope(def.MediaScope)
	}
	if libraryDates || len(def.LibraryIDs) == 0 {
		if merged, ok := withDisplayRules(def, outer); ok {
			if sort != (QuerySort{}) {
				merged.Sort = sort
			}
			if isEpisodeCatalogScope(def.MediaScope) {
				// PreviewPage would read a query without a source from
				// episode_catalog_entries, where a profile that has watched most
				// of what matches costs a scan of its history per episode.
				base.SourceWhere = cursorTruePredicate
			}
			return &base, merged, nil
		}
	}
	predicate, args, err := collectionDefinitionPredicate(&base, def, memberAccess)
	if err != nil {
		return nil, outer, err
	}
	base.SourceWhere, base.SourceArgs = predicate, args
	outer.MediaScope = def.MediaScope
	if sort != (QuerySort{}) {
		outer.Sort = sort
	}
	if libraryDates {
		outer.LibraryIDs = def.LibraryIDs
	}
	return &base, outer, nil
}

// withDisplayRules is def with display's rules added, or false when that would
// not list def's members less those display hides: def picks its members with a
// limit, or either matches any one of several groups.
func withDisplayRules(def, display QueryDefinition) (QueryDefinition, bool) {
	const all = "all"
	matchesAll := func(d QueryDefinition) bool { return len(d.Groups) < 2 || d.Match == all }
	if (def.Limit != nil && *def.Limit < DefaultSmartCollectionItemLimit) || !matchesAll(def) || !matchesAll(display) {
		return def, false
	}
	def.Match, def.Limit = all, nil
	def.Groups = slices.Concat(def.Groups, display.Groups)
	return def, true
}

// displayFilterDefinition parses a display filter into the query that runs
// over a collection's members; an empty filter admits them all.
func displayFilterDefinition(display string) (QueryDefinition, error) {
	outer := QueryDefinition{}.Normalize()
	canonical, err := NormalizeDisplayQueryFragment([]byte(display))
	if err != nil || canonical == "" {
		return outer, err
	}
	err = json.Unmarshal([]byte(canonical), &outer)
	return outer, err
}

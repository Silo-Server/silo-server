package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
)

// facetSnapshotServe reports whether a snapshot answers a facet list over
// baseRelation and mediaScope for filters: the titles of whole libraries and
// item types, any file access and quality ceiling, and nothing else. Every
// field it does not clear below sends the list to the live query, so a new
// BrowseFilters field does too until it is added here. The cleared fields
// past the scope are those no facet query reads.
func facetSnapshotServe(filters BrowseFilters, baseRelation, mediaScope string) bool {
	if baseRelation != mediaItemsBaseRelation || isEpisodeCatalogScope(mediaScope) {
		return false
	}
	// The live query answers an empty allowance without reading anything.
	if filters.LibraryIDs != nil && len(filters.LibraryIDs) == 0 {
		return false
	}
	if !maturityLimitsUnrestricted(filters.MaturityLimits) {
		return false
	}
	rest := filters
	// What a snapshot answers.
	rest.Type, rest.LibraryID, rest.LibraryIDs = "", 0, nil
	rest.ScopeFacetFilesToAccess, rest.MaxPlaybackQuality = false, ""
	rest.MaturityLimits = access.MaturityLimits{}
	if len(rest.DisabledLibraryIDs) == 0 {
		rest.DisabledLibraryIDs = nil
	}
	// What no facet query reads.
	rest.UserID, rest.ProfileID = 0, ""
	rest.Genre, rest.ContentRating, rest.YearMin, rest.YearMax = "", nil, 0, 0
	rest.Sort, rest.Order, rest.Limit, rest.MaxLimit, rest.Offset = "", "", 0, 0, 0
	rest.SnapshotAt, rest.RequireBackdrop = nil, false
	return reflect.ValueOf(rest).IsZero()
}

// maturityLimitsUnrestricted reports whether limits hide nothing.
func maturityLimitsUnrestricted(limits access.MaturityLimits) bool {
	var conditions []string
	var args []any
	argIdx := 1
	applyAccessFilter("mi", AccessFilter{MaturityLimits: limits}, &conditions, &args, &argIdx)
	return len(conditions) == 0
}

// facetSnapshotQuery is one list's read from a snapshot table, aliased v.
type facetSnapshotQuery struct {
	args  []any
	ready string
	where []string
}

// newFacetSnapshotQuery scopes a read to the libraries and item types filters
// cover. empty reports a scope that holds nothing: a library outside the
// viewer's allowance.
func newFacetSnapshotQuery(filters BrowseFilters) (q *facetSnapshotQuery, empty bool) {
	q = &facetSnapshotQuery{args: []any{facetSnapshotMaxAge}}
	var libraryIDs []int
	switch {
	case filters.LibraryID > 0:
		if filters.LibraryIDs != nil && !slices.Contains(filters.LibraryIDs, filters.LibraryID) {
			return nil, true
		}
		libraryIDs = []int{filters.LibraryID}
	case filters.LibraryIDs != nil:
		libraryIDs = slices.Compact(slices.Sorted(slices.Values(filters.LibraryIDs)))
	}
	// A list is read from the snapshots only when every library it covers
	// has one younger than facetSnapshotMaxAge: a library added or failing
	// since sends it to the live query.
	if libraryIDs == nil {
		q.ready = `NOT EXISTS (
			SELECT 1 FROM media_folders f
			WHERE NOT EXISTS (
				SELECT 1 FROM catalog_facet_snapshots s
				WHERE s.media_folder_id = f.id AND s.built_at > now() - $1::interval))`
	} else {
		ids := q.arg(libraryIDs)
		q.ready = fmt.Sprintf(`(SELECT COUNT(*) FROM catalog_facet_snapshots s
			WHERE s.media_folder_id = ANY(%[1]s::int[]) AND s.built_at > now() - $1::interval) = cardinality(%[1]s::int[])`, ids)
		q.where = append(q.where, "v.media_folder_id = ANY("+ids+"::int[])")
	}
	if filters.Type != "" {
		q.where = append(q.where, "v.item_type = ANY("+q.arg(splitTypes(filters.Type))+"::text[])")
	}
	return q, false
}

// arg adds value to the query's arguments and returns its placeholder.
func (q *facetSnapshotQuery) arg(value any) string {
	q.args = append(q.args, value)
	return fmt.Sprintf("$%d", len(q.args))
}

// read runs list, a subquery over the snapshot rows the query's conditions
// select, into dest when every library of the scope has a snapshot. served is
// false when one does not, and list does not run then.
func (q *facetSnapshotQuery) read(ctx context.Context, s *FacetSnapshots, list func(where string) string, dest any) (served bool, err error) {
	where := "true"
	if len(q.where) > 0 {
		where = strings.Join(q.where, " AND ")
	}
	query := fmt.Sprintf(`
		WITH ready AS MATERIALIZED (SELECT %s AS ok)
		SELECT ok, CASE WHEN ok THEN ARRAY(%s) END FROM ready`, q.ready, list(where))
	if err := s.pool.QueryRow(ctx, query, q.args...).Scan(&served, dest); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		slog.WarnContext(ctx, "facet snapshot read failed, using live query", "component", "catalog", "err", err)
		return false, nil
	}
	return served, nil
}

// columnValues answers listDistinctArrayColumnWithSource and
// listDistinctScalarColumnWithSource for column; served is false when the
// live query must.
func (s *FacetSnapshots) columnValues(ctx context.Context, column string, filters BrowseFilters, baseRelation, mediaScope string) (values []string, served bool, err error) {
	if s == nil || s.pool == nil || !slices.Contains(facetSnapshotColumns, column) || !facetSnapshotServe(filters, baseRelation, mediaScope) {
		return nil, false, nil
	}
	q, empty := newFacetSnapshotQuery(filters)
	if empty {
		return []string{}, true, nil
	}
	facet := q.arg(column)
	// The live query keeps the first values in the database's collation
	// and lists them in byte order.
	served, err = q.read(ctx, s, func(where string) string {
		return fmt.Sprintf(`SELECT DISTINCT v.value FROM catalog_facet_snapshot_columns v
			WHERE %s AND v.facet = %s ORDER BY v.value LIMIT %d`, where, facet, catalogFacetMaxValues)
	}, &values)
	if err != nil || !served {
		return nil, false, err
	}
	if values == nil {
		values = []string{}
	}
	slices.Sort(values)
	return values, true, nil
}

// years answers ListYears; served is false when the live query must.
func (s *FacetSnapshots) years(ctx context.Context, filters BrowseFilters) (years []int, served bool, err error) {
	if s == nil || s.pool == nil || !facetSnapshotServe(filters, mediaItemsBaseRelation, "") {
		return nil, false, nil
	}
	q, empty := newFacetSnapshotQuery(filters)
	if empty {
		return []int{}, true, nil
	}
	facet := q.arg(facetSnapshotYear)
	served, err = q.read(ctx, s, func(where string) string {
		return fmt.Sprintf(`SELECT DISTINCT v.value::int FROM catalog_facet_snapshot_columns v
			WHERE %s AND v.facet = %s ORDER BY 1 DESC LIMIT %d`, where, facet, catalogFacetMaxValues)
	}, &years)
	if err != nil || !served {
		return nil, false, err
	}
	if years == nil {
		years = []int{}
	}
	return years, true, nil
}

// fileValues answers listResolutionsWithSource (facetSnapshotResolution),
// listDistinctJSONBLanguageWithSource for audio_tracks (facetSnapshotAudio)
// and listSubtitleLanguagesWithSource (facetSnapshotSubtitle); served is
// false when the live query must.
func (s *FacetSnapshots) fileValues(ctx context.Context, facet string, filters BrowseFilters, baseRelation, mediaScope string) (values []string, served bool, err error) {
	if s == nil || s.pool == nil || !facetSnapshotServe(filters, baseRelation, mediaScope) {
		return nil, false, nil
	}
	q, empty := newFacetSnapshotQuery(filters)
	if empty {
		return finishFacetFileValues(facet, nil), true, nil
	}
	facetArg := q.arg(facet)
	// The language lists keep to files the viewer may play when asked to
	// (facetFileAccessSQL); the resolution list never does.
	if filters.ScopeFacetFilesToAccess && facet != facetSnapshotResolution {
		if filters.LibraryIDs != nil {
			q.where = append(q.where, "v.storage_folder_id = ANY("+q.arg(filters.LibraryIDs)+"::int[])")
		}
		if maxRank, ceiling := mediaFileQualityMaxRank(filters.MaxPlaybackQuality); ceiling {
			q.where = append(q.where, "v.quality_rank <= "+q.arg(maxRank)+"::int")
		}
	}
	served, err = q.read(ctx, s, func(where string) string {
		if facet == facetSnapshotResolution {
			// Highest rank first, then byte order, as
			// listResolutionsWithSource orders.
			return fmt.Sprintf(`SELECT v.value FROM catalog_facet_snapshot_files v
				WHERE %s AND v.facet = %s
				GROUP BY v.value ORDER BY MAX(v.resolution_order) DESC, v.value COLLATE "C"`, where, facetArg)
		}
		// The first values in the database's collation, as the live
		// language queries keep.
		return fmt.Sprintf(`SELECT DISTINCT v.value FROM catalog_facet_snapshot_files v
			WHERE %s AND v.facet = %s ORDER BY v.value LIMIT %d`, where, facetArg, catalogFacetMaxValues)
	}, &values)
	if err != nil || !served {
		return nil, false, err
	}
	return finishFacetFileValues(facet, values), true, nil
}

// finishFacetFileValues drops blank values after the limit, as
// queryDistinctStrings does, and restores the subtitle tags' canonical
// spelling as listSubtitleLanguagesWithSource does.
func finishFacetFileValues(facet string, values []string) []string {
	values = slices.DeleteFunc(values, func(value string) bool { return strings.TrimSpace(value) == "" })
	if facet == facetSnapshotSubtitle {
		return canonicalSubtitleFacetValues(values)
	}
	if values == nil {
		return []string{}
	}
	return slices.Clip(values)
}

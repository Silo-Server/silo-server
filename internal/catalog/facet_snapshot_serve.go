package catalog

import (
	"cmp"
	"maps"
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

// scope returns the snapshots of the libraries and item types filters cover.
// ok is false when a library has no snapshot yet.
func (s *FacetSnapshots) scope(filters BrowseFilters) (types []*facetSnapshotType, ok bool) {
	var libraries []*facetSnapshotLibrary
	collect := func(id int) bool {
		library, held := s.libraries[id]
		if held {
			libraries = append(libraries, library)
		}
		// A named library may have been added since the last full build,
		// so the live query answers when its snapshot is missing.
		return held
	}
	switch {
	case filters.LibraryID > 0:
		if filters.LibraryIDs != nil && !slices.Contains(filters.LibraryIDs, filters.LibraryID) {
			return nil, true
		}
		if !collect(filters.LibraryID) {
			return nil, false
		}
	case filters.LibraryIDs != nil:
		for _, id := range slices.Compact(slices.Sorted(slices.Values(filters.LibraryIDs))) {
			if !collect(id) {
				return nil, false
			}
		}
	default:
		if !s.complete {
			return nil, false
		}
		for _, library := range s.libraries {
			libraries = append(libraries, library)
		}
	}
	itemTypes := splitTypes(filters.Type)
	for _, library := range libraries {
		if filters.Type == "" {
			for _, t := range library.Types {
				types = append(types, t)
			}
			continue
		}
		for _, itemType := range itemTypes {
			if t := library.Types[itemType]; t != nil {
				types = append(types, t)
			}
		}
	}
	return types, true
}

// columnValues answers listDistinctArrayColumnWithSource and
// listDistinctScalarColumnWithSource for column; ok is false when the live
// query must.
func (s *FacetSnapshots) columnValues(column string, filters BrowseFilters, baseRelation, mediaScope string) ([]string, bool) {
	if s == nil || !slices.Contains(facetSnapshotColumns, column) || !facetSnapshotServe(filters, baseRelation, mediaScope) {
		return nil, false
	}
	// The live query keeps the first values in the database's collation
	// and lists them in byte order. Only a union longer than that needs the
	// collation.
	order := s.facetOrder()
	s.mu.RLock()
	types, ok := s.scope(filters)
	total := 0
	for _, t := range types {
		total += len(t.Columns[column])
	}
	values := []string{}
	var lists [][]facetSortKey
	for _, t := range types {
		if total <= catalogFacetMaxValues || order.bytes {
			values = append(values, t.Columns[column]...)
		} else {
			lists = append(lists, t.columnKeys(order, column))
		}
	}
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	switch {
	case lists != nil:
		values = mergeFirstFacetKeys(lists)
	case total > catalogFacetMaxValues:
		// A byte order: the first values are the lowest bytes.
		values = order.first(values)
	}
	// A union within the cap keeps every value, so it needs no collation.
	slices.Sort(values)
	return slices.Compact(values), true
}

// years answers ListYears; ok is false when the live query must.
func (s *FacetSnapshots) years(filters BrowseFilters) ([]int, bool) {
	if s == nil || !facetSnapshotServe(filters, mediaItemsBaseRelation, "") {
		return nil, false
	}
	s.mu.RLock()
	types, ok := s.scope(filters)
	years := []int{}
	for _, t := range types {
		years = append(years, t.Years...)
	}
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return latestFacetYears(years), true
}

// fileValues answers listResolutionsWithSource (facetSnapshotResolution),
// listDistinctJSONBLanguageWithSource for audio_tracks (facetSnapshotAudio)
// and listSubtitleLanguagesWithSource (facetSnapshotSubtitle); ok is false
// when the live query must.
func (s *FacetSnapshots) fileValues(facet string, filters BrowseFilters, baseRelation, mediaScope string) ([]string, bool) {
	if s == nil || !facetSnapshotServe(filters, baseRelation, mediaScope) {
		return nil, false
	}
	// The language lists keep to files the viewer may play when asked to
	// (facetFileAccessSQL); the resolution list never does.
	var allowedFolders []int
	maxRank, ceiling := 0, false
	if filters.ScopeFacetFilesToAccess && facet != facetSnapshotResolution {
		allowedFolders = filters.LibraryIDs
		maxRank, ceiling = mediaFileQualityMaxRank(filters.MaxPlaybackQuality)
	}
	order := map[string]int64{}
	s.mu.RLock()
	types, ok := s.scope(filters)
	for _, t := range types {
		for _, file := range t.Files {
			if file.Facet != facet ||
				(allowedFolders != nil && !slices.Contains(allowedFolders, file.Folder)) ||
				(ceiling && file.Rank > maxRank) {
				continue
			}
			order[file.Value] = file.Order
		}
	}
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(order))
	values = slices.AppendSeq(values, maps.Keys(order))
	if facet == facetSnapshotResolution {
		// Highest rank first, then byte order, as listResolutionsWithSource
		// orders.
		slices.SortFunc(values, func(a, b string) int {
			return cmp.Or(cmp.Compare(order[b], order[a]), strings.Compare(a, b))
		})
	} else if facet != facetSnapshotSubtitle || len(values) > catalogFacetMaxValues {
		// The first values in the database's collation, in that order, as
		// the live language queries list them. canonicalSubtitleFacetValues
		// sorts the subtitle list by byte again.
		values = s.facetOrder().first(values)
	}
	// queryDistinctStrings drops blank values after the query's limit.
	values = slices.DeleteFunc(values, func(value string) bool { return strings.TrimSpace(value) == "" })
	if facet == facetSnapshotSubtitle {
		return canonicalSubtitleFacetValues(values), true
	}
	return slices.Clip(values), true
}

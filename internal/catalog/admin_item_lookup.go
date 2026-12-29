package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

// AdminCatalogLookupMaxItems bounds one POST /api/v2/admin/catalog/items/lookup
// request, matching the 200-ID limit of GET /api/v2/admin/catalog/items.
const AdminCatalogLookupMaxItems = 200

// AdminCatalogLookupRef names one catalog title by content_id, imdb_id,
// tvdb_id, or typed tmdb_id.
type AdminCatalogLookupRef struct {
	ContentID string
	ImdbID    string
	TvdbID    string
	TmdbID    string
	MediaType string
}

// AdminCatalogLookupUnmatched records one unresolved or ambiguous reference
// correlated to its zero-based request position.
type AdminCatalogLookupUnmatched struct {
	Index  int
	Reason string
	Ref    string
}

// AdminCatalogLookupResult preserves request order for found items and reports
// unresolved or ambiguous entries in Unmatched.
type AdminCatalogLookupResult struct {
	Items     []AdminCatalogItem
	Unmatched []AdminCatalogLookupUnmatched
}

func normalizeLookupTMDBID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	end := 0
	for end < len(trimmed) && trimmed[end] >= '0' && trimmed[end] <= '9' {
		end++
	}
	if end > 0 && (end == len(trimmed) || trimmed[end] == '-') {
		return trimmed[:end]
	}
	return trimmed
}

func dedupeLookupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

const (
	adminLookupReasonAmbiguous = "ambiguous"
	adminLookupReasonNotFound  = "not_found"
)

func resolveAdminLookupExtRef(ref AdminCatalogLookupRef, ext overlays.ExternalRefMatches) (cid, reason, label string) {
	switch {
	case strings.TrimSpace(ref.ContentID) != "":
		k := strings.TrimSpace(ref.ContentID)
		return k, "", k
	case strings.TrimSpace(ref.ImdbID) != "":
		k := strings.ToLower(strings.TrimSpace(ref.ImdbID))
		if ext.AmbiguousIMDb[k] {
			return "", adminLookupReasonAmbiguous, "imdb:" + k
		}
		if id, ok := ext.ByIMDb[k]; ok {
			return id, "", "imdb:" + k
		}
		return "", adminLookupReasonNotFound, "imdb:" + k
	case strings.TrimSpace(ref.TvdbID) != "":
		k := strings.TrimSpace(ref.TvdbID)
		if ext.AmbiguousTVDB[k] {
			return "", adminLookupReasonAmbiguous, "tvdb:" + k
		}
		if id, ok := ext.ByTVDB[k]; ok {
			return id, "", "tvdb:" + k
		}
		return "", adminLookupReasonNotFound, "tvdb:" + k
	default:
		k := normalizeLookupTMDBID(ref.TmdbID)
		mt := strings.ToLower(strings.TrimSpace(ref.MediaType))
		by, amb := ext.ByTMDBSeries, ext.AmbiguousTMDBSeries
		if mt == AdminCatalogTypeMovie {
			by, amb = ext.ByTMDBMovie, ext.AmbiguousTMDBMovie
		}
		if amb[k] {
			return "", adminLookupReasonAmbiguous, "tmdb:" + mt + ":" + k
		}
		if id, ok := by[k]; ok {
			return id, "", "tmdb:" + mt + ":" + k
		}
		return "", adminLookupReasonNotFound, "tmdb:" + mt + ":" + k
	}
}

// LookupAdminCatalogItems resolves up to AdminCatalogLookupMaxItems internal or
// external references and returns matching AdminCatalogItems in request order.
func (r *ItemRepository) LookupAdminCatalogItems(ctx context.Context, refs []AdminCatalogLookupRef, filter AdminCatalogItemFilter) (AdminCatalogLookupResult, error) {
	out := AdminCatalogLookupResult{
		Items:     []AdminCatalogItem{},
		Unmatched: []AdminCatalogLookupUnmatched{},
	}
	if r == nil || r.pool == nil {
		return out, errors.New("looking up admin catalog items: item repository has no database pool")
	}
	if len(refs) == 0 {
		return out, nil
	}

	var imdbIDs, tvdbIDs, tmdbMovies, tmdbSeries []string
	for _, ref := range refs {
		switch {
		case strings.TrimSpace(ref.ImdbID) != "":
			imdbIDs = append(imdbIDs, strings.ToLower(strings.TrimSpace(ref.ImdbID)))
		case strings.TrimSpace(ref.TvdbID) != "":
			tvdbIDs = append(tvdbIDs, strings.TrimSpace(ref.TvdbID))
		case strings.TrimSpace(ref.TmdbID) != "":
			norm := normalizeLookupTMDBID(ref.TmdbID)
			if strings.EqualFold(strings.TrimSpace(ref.MediaType), AdminCatalogTypeMovie) {
				tmdbMovies = append(tmdbMovies, norm)
			} else {
				tmdbSeries = append(tmdbSeries, norm)
			}
		}
	}

	var ext overlays.ExternalRefMatches
	var err error
	if len(imdbIDs) > 0 || len(tvdbIDs) > 0 || len(tmdbMovies) > 0 || len(tmdbSeries) > 0 {
		var libs []int
		if filter.LibraryID > 0 {
			libs = []int{filter.LibraryID}
		}
		ext, err = NewOverlayRefResolver(r.pool).ResolveExternalRefsInLibraries(ctx, overlays.ExternalRefBatch{
			IMDbIDs:       dedupeLookupStrings(imdbIDs),
			TVDBIDs:       dedupeLookupStrings(tvdbIDs),
			TMDBMovieIDs:  dedupeLookupStrings(tmdbMovies),
			TMDBSeriesIDs: dedupeLookupStrings(tmdbSeries),
		}, libs)
		if err != nil {
			return out, fmt.Errorf("resolving admin lookup refs: %w", err)
		}
	}

	type slot struct {
		cid    string
		reason string
		label  string
	}
	slots := make([]slot, len(refs))
	contentIDs := make([]string, 0, len(refs))
	for i, ref := range refs {
		cid, reason, label := resolveAdminLookupExtRef(ref, ext)
		slots[i] = slot{cid: cid, reason: reason, label: label}
		if cid != "" {
			contentIDs = append(contentIDs, cid)
		}
	}
	slices.Sort(contentIDs)
	contentIDs = slices.Compact(contentIDs)

	byID := make(map[string]AdminCatalogItem, len(contentIDs))
	if len(contentIDs) > 0 {
		listFilter := AdminCatalogItemFilter{
			LibraryID:  filter.LibraryID,
			ContentIDs: contentIDs,
			People:     filter.People,
			FilePaths:  filter.FilePaths,
		}
		page, err := r.ListAdminCatalogItems(ctx, listFilter, "", len(contentIDs))
		if err != nil {
			return out, err
		}
		for _, item := range page.Items {
			byID[item.ContentID] = item
		}
	}

	emitted := make(map[string]bool, len(byID))
	for i, s := range slots {
		if s.reason != "" {
			out.Unmatched = append(out.Unmatched, AdminCatalogLookupUnmatched{Index: i, Reason: s.reason, Ref: s.label})
			continue
		}
		item, ok := byID[s.cid]
		if !ok {
			out.Unmatched = append(out.Unmatched, AdminCatalogLookupUnmatched{Index: i, Reason: adminLookupReasonNotFound, Ref: s.label})
			continue
		}
		if emitted[s.cid] {
			continue
		}
		emitted[s.cid] = true
		out.Items = append(out.Items, item)
	}
	return out, nil
}

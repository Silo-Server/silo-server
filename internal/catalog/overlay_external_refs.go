package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

// OverlayRefResolver resolves the external IDs in custom overlay item syncs
// against the catalog for overlays.ExternalRefResolver, without a package
// cycle between catalog and overlays.
type OverlayRefResolver struct {
	db rowQuerier
}

// NewOverlayRefResolver constructs a resolver backed by pool.
func NewOverlayRefResolver(pool *pgxpool.Pool) *OverlayRefResolver {
	if pool == nil {
		return &OverlayRefResolver{}
	}
	return &OverlayRefResolver{db: pool}
}

// ResolveExternalRefs resolves IMDb, TVDB, and typed TMDB identifiers across
// media_items (including legacy "id-slug" tmdb_id rows) and media_item_provider_ids,
// reporting any external ID matching multiple distinct catalog items as ambiguous.
func (c *OverlayRefResolver) ResolveExternalRefs(ctx context.Context, req overlays.ExternalRefBatch) (overlays.ExternalRefMatches, error) {
	return c.ResolveExternalRefsInLibraries(ctx, req, nil)
}

// ResolveExternalRefsInLibraries resolves IMDb, TVDB, and typed TMDB
// identifiers restricted to items present in libraryIDs when non-empty.
// Filtering by library before checking uniqueness ensures a duplicate in an
// unrelated library never marks an authorized title ambiguous.
func (c *OverlayRefResolver) ResolveExternalRefsInLibraries(ctx context.Context, req overlays.ExternalRefBatch, libraryIDs []int) (overlays.ExternalRefMatches, error) {
	out := overlays.ExternalRefMatches{
		ByIMDb:              map[string]string{},
		ByTVDB:              map[string]string{},
		ByTMDBMovie:         map[string]string{},
		ByTMDBSeries:        map[string]string{},
		AmbiguousIMDb:       map[string]bool{},
		AmbiguousTVDB:       map[string]bool{},
		AmbiguousTMDBMovie:  map[string]bool{},
		AmbiguousTMDBSeries: map[string]bool{},
	}
	if c == nil || c.db == nil {
		return out, nil
	}
	if err := c.resolveExtColumn(ctx, "imdb_id", "imdb", "", req.IMDbIDs, libraryIDs, out.ByIMDb, out.AmbiguousIMDb); err != nil {
		return out, err
	}
	if err := c.resolveExtColumn(ctx, "tvdb_id", "tvdb", "", req.TVDBIDs, libraryIDs, out.ByTVDB, out.AmbiguousTVDB); err != nil {
		return out, err
	}
	if err := c.resolveTMDBColumn(ctx, AdminCatalogTypeMovie, req.TMDBMovieIDs, libraryIDs, out.ByTMDBMovie, out.AmbiguousTMDBMovie); err != nil {
		return out, err
	}
	if err := c.resolveTMDBColumn(ctx, AdminCatalogTypeSeries, req.TMDBSeriesIDs, libraryIDs, out.ByTMDBSeries, out.AmbiguousTMDBSeries); err != nil {
		return out, err
	}
	return out, nil
}

func recordUniqueExternalMatch(dst map[string]string, amb map[string]bool, key, contentID string) {
	if amb[key] {
		return
	}
	if prev, ok := dst[key]; ok {
		if prev != contentID {
			delete(dst, key)
			amb[key] = true
		}
		return
	}
	dst[key] = contentID
}

func (c *OverlayRefResolver) resolveExtColumn(ctx context.Context, col, provider, mediaType string, ids []string, libraryIDs []int, dst map[string]string, amb map[string]bool) error {
	if len(ids) == 0 {
		return nil
	}
	var query string
	var args []any
	if mediaType != "" {
		if len(libraryIDs) > 0 {
			query = fmt.Sprintf(`
				SELECT %s, content_id FROM media_items
				WHERE %s <> '' AND %s = ANY($1::text[]) AND type = $2
				  AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = media_items.content_id AND mil.media_folder_id = ANY($4::bigint[]))
				UNION
				SELECT provider_id, content_id FROM media_item_provider_ids
				WHERE provider = $3 AND provider_id = ANY($1::text[]) AND item_type = $2
				  AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = media_item_provider_ids.content_id AND mil.media_folder_id = ANY($4::bigint[]))
			`, col, col, col)
			args = []any{ids, mediaType, provider, libraryIDs}
		} else {
			query = fmt.Sprintf(`
				SELECT %s, content_id FROM media_items
				WHERE %s <> '' AND %s = ANY($1::text[]) AND type = $2
				UNION
				SELECT provider_id, content_id FROM media_item_provider_ids
				WHERE provider = $3 AND provider_id = ANY($1::text[]) AND item_type = $2
			`, col, col, col)
			args = []any{ids, mediaType, provider}
		}
	} else {
		if len(libraryIDs) > 0 {
			query = fmt.Sprintf(`
				SELECT lower(%s), content_id FROM media_items
				WHERE %s <> '' AND %s = ANY($1::text[]) AND type IN ('movie', 'series')
				  AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = media_items.content_id AND mil.media_folder_id = ANY($3::bigint[]))
				UNION
				SELECT lower(provider_id), content_id FROM media_item_provider_ids
				WHERE provider = $2 AND provider_id = ANY($1::text[]) AND item_type IN ('movie', 'series')
				  AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = media_item_provider_ids.content_id AND mil.media_folder_id = ANY($3::bigint[]))
			`, col, col, col)
			args = []any{ids, provider, libraryIDs}
		} else {
			query = fmt.Sprintf(`
				SELECT lower(%s), content_id FROM media_items
				WHERE %s <> '' AND %s = ANY($1::text[]) AND type IN ('movie', 'series')
				UNION
				SELECT lower(provider_id), content_id FROM media_item_provider_ids
				WHERE provider = $2 AND provider_id = ANY($1::text[]) AND item_type IN ('movie', 'series')
			`, col, col, col)
			args = []any{ids, provider}
		}
	}
	rows, err := c.db.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("resolving %s references: %w", col, err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, cid string
		if err := rows.Scan(&key, &cid); err != nil {
			return fmt.Errorf("scanning %s match: %w", col, err)
		}
		if provider == "imdb" {
			key = strings.ToLower(strings.TrimSpace(key))
		}
		recordUniqueExternalMatch(dst, amb, key, cid)
	}
	return rows.Err()
}

func (c *OverlayRefResolver) resolveTMDBColumn(ctx context.Context, mediaType string, ids []string, libraryIDs []int, dst map[string]string, amb map[string]bool) error {
	if err := c.resolveExtColumn(ctx, "tmdb_id", "tmdb", mediaType, ids, libraryIDs, dst, amb); err != nil || len(ids) == 0 {
		return err
	}
	// Match legacy "id-slug" tmdb_id rows via bounded B-tree range scans over
	// idx_media_items_tmdb_id (partial index WHERE tmdb_id <> ''). Split rare
	// all-nines boundaries (e.g. "999") into a separate query so ordinary IDs
	// keep a strict non-OR upper bound.
	var boundedLowers, boundedUppers, allNines []string
	for _, id := range ids {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			continue
		}
		upper := strconv.FormatUint(n+1, 10)
		if len(upper) == len(id) {
			boundedLowers = append(boundedLowers, id)
			boundedUppers = append(boundedUppers, upper)
		} else {
			allNines = append(allNines, id)
		}
	}
	if len(boundedLowers) > 0 {
		q := `
			SELECT q.lower_id, mi.content_id
			FROM unnest($1::text[], $2::text[]) AS q(lower_id, upper_id)
			JOIN media_items mi
			  ON mi.type = $3
			 AND mi.tmdb_id <> ''
			 AND mi.tmdb_id >= q.lower_id
			 AND mi.tmdb_id < q.upper_id
			 AND mi.tmdb_id LIKE q.lower_id || '-%'
		`
		args := []any{boundedLowers, boundedUppers, mediaType}
		if len(libraryIDs) > 0 {
			q += ` AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = ANY($4::bigint[]))`
			args = append(args, libraryIDs)
		}
		if err := c.scanSluggedTMDBMatches(ctx, q, args, dst, amb); err != nil {
			return err
		}
	}
	if len(allNines) > 0 {
		q := `
			SELECT q.lower_id, mi.content_id
			FROM unnest($1::text[]) AS q(lower_id)
			JOIN media_items mi
			  ON mi.type = $2
			 AND mi.tmdb_id <> ''
			 AND mi.tmdb_id >= q.lower_id
			 AND mi.tmdb_id LIKE q.lower_id || '-%'
		`
		args := []any{allNines, mediaType}
		if len(libraryIDs) > 0 {
			q += ` AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = ANY($3::bigint[]))`
			args = append(args, libraryIDs)
		}
		if err := c.scanSluggedTMDBMatches(ctx, q, args, dst, amb); err != nil {
			return err
		}
	}
	return nil
}

func (c *OverlayRefResolver) scanSluggedTMDBMatches(ctx context.Context, query string, args []any, dst map[string]string, amb map[string]bool) error {
	rows, err := c.db.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("resolving legacy slugged tmdb_id references: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, cid string
		if err := rows.Scan(&key, &cid); err != nil {
			return fmt.Errorf("scanning slugged tmdb_id match: %w", err)
		}
		recordUniqueExternalMatch(dst, amb, key, cid)
	}
	return rows.Err()
}

// OverlayAccessScope projects a catalog AccessFilter into overlays.AccessScope.
// A playback-quality ceiling is not an access boundary, so it does not narrow
// the scope: rank badges keep their numbers.
func OverlayAccessScope(f AccessFilter) overlays.AccessScope {
	return overlays.AccessScope{
		NarrowsCatalog:      f.ForPersonalRecords().NarrowsCatalog(),
		HasAllowedLibraries: f.AllowedLibraryIDs != nil,
		AllowedLibraryIDs:   f.AllowedLibraryIDs,
		DisabledLibraryIDs:  f.DisabledLibraryIDs,
	}
}

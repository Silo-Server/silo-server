package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

// OverlayRuleCompiler adapts catalog.QueryDefinition, QueryExecutor, and
// ItemRepository.GetByExternalIDs to overlays.RuleCompiler without creating a
// package cycle between catalog and overlays.
type OverlayRuleCompiler struct {
	Pool *pgxpool.Pool
}

// NewOverlayRuleCompiler constructs a compiler backed by pool.
func NewOverlayRuleCompiler(pool *pgxpool.Pool) *OverlayRuleCompiler {
	return &OverlayRuleCompiler{Pool: pool}
}

var fileRuleFields = map[string]bool{
	querySortResolution:       true,
	ruleFieldHDR:              true,
	ruleFieldDolbyVision:      true,
	querySortBitrate:          true,
	ruleFieldAudioLanguage:    true,
	ruleFieldSubtitleLanguage: true,
}

func parseOverlayRule(raw json.RawMessage) (QueryDefinition, overlays.RuleMeta, error) {
	var def QueryDefinition
	if err := json.Unmarshal(raw, &def); err != nil {
		return QueryDefinition{}, overlays.RuleMeta{}, fmt.Errorf("query_definition must be a JSON object: %w", err)
	}
	def = def.Normalize()
	if def.MediaScope == "" {
		def.MediaScope = MediaScopeVideo
	}
	if err := def.ValidateWithOptions(false, false); err != nil {
		return QueryDefinition{}, overlays.RuleMeta{}, err
	}
	switch def.MediaScope {
	case AdminCatalogTypeMovie, AdminCatalogTypeSeries, MediaScopeVideo:
	default:
		return QueryDefinition{}, overlays.RuleMeta{}, fmt.Errorf("media_scope %q is not supported for rule overlays; use movie, series, or video", def.MediaScope)
	}
	if len(def.Groups) > overlays.MaxRuleGroups {
		return QueryDefinition{}, overlays.RuleMeta{}, fmt.Errorf("at most %d rule groups are allowed", overlays.MaxRuleGroups)
	}

	meta := overlays.RuleMeta{LibraryIDs: append([]int(nil), def.LibraryIDs...)}
	if def.Limit != nil {
		lim := *def.Limit
		if lim > overlays.MaxRuleMatches {
			return QueryDefinition{}, overlays.RuleMeta{}, fmt.Errorf("limit must be at most %d", overlays.MaxRuleMatches)
		}
		meta.Limit = &lim
	}
	if !def.HasCompleteRule() && (meta.Limit == nil || *meta.Limit <= 0) {
		return QueryDefinition{}, overlays.RuleMeta{}, errors.New("a rule overlay requires at least one filter rule or a positive limit; use source=all to badge every title")
	}

	totalRules := 0
	for _, g := range def.Groups {
		totalRules += len(g.Rules)
		for _, r := range g.Rules {
			if r.Op == ruleOpInLast || r.Op == ruleOpNotInLast {
				meta.HasRelativeTime = true
			}
			if fileRuleFields[r.Field] {
				meta.HasFileFilter = true
			}
		}
	}
	if totalRules > overlays.MaxRuleTotalRules {
		return QueryDefinition{}, overlays.RuleMeta{}, fmt.Errorf("at most %d rules are allowed", overlays.MaxRuleTotalRules)
	}
	if def.Sort.Field == querySortResolution || def.Sort.Field == querySortBitrate {
		meta.HasFileFilter = true
	}
	return def, meta, nil
}

// NormalizeRule validates a non-personalized rule definition for a custom
// overlay, returning its canonical JSON and static metadata.
func (c *OverlayRuleCompiler) NormalizeRule(raw json.RawMessage) (json.RawMessage, overlays.RuleMeta, error) {
	def, meta, err := parseOverlayRule(raw)
	if err != nil {
		return nil, overlays.RuleMeta{}, err
	}
	encoded, err := json.Marshal(def)
	if err != nil {
		return nil, overlays.RuleMeta{}, fmt.Errorf("encoding query_definition: %w", err)
	}
	return encoded, meta, nil
}

// MatchSQL purely compiles a validated rule definition into an ID-only SQL query
// returning (content_id, rank) rows capped at maxRows, excluding disabledLibs.
func (c *OverlayRuleCompiler) MatchSQL(raw json.RawMessage, ordered bool, maxRows int, disabledLibs []int) (string, []any, error) {
	def, _, err := parseOverlayRule(raw)
	if err != nil {
		return "", nil, err
	}
	exec := &QueryExecutor{Pool: c.Pool, Scope: def.MediaScope}
	return exec.BuildMatchIDsSQL(def, AccessFilter{DisabledLibraryIDs: disabledLibs}, ordered, maxRows)
}

// ResolveExternalRefs resolves IMDb, TVDB, and typed TMDB identifiers across
// media_items (including legacy "id-slug" tmdb_id rows) and media_item_provider_ids,
// reporting any external ID matching multiple distinct catalog items as ambiguous.
func (c *OverlayRuleCompiler) ResolveExternalRefs(ctx context.Context, req overlays.ExternalRefBatch) (overlays.ExternalRefMatches, error) {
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
	if c == nil || c.Pool == nil {
		return out, nil
	}
	if err := c.resolveExtColumn(ctx, "imdb_id", "imdb", "", req.IMDbIDs, out.ByIMDb, out.AmbiguousIMDb); err != nil {
		return out, err
	}
	if err := c.resolveExtColumn(ctx, "tvdb_id", "tvdb", "", req.TVDBIDs, out.ByTVDB, out.AmbiguousTVDB); err != nil {
		return out, err
	}
	if err := c.resolveTMDBColumn(ctx, AdminCatalogTypeMovie, req.TMDBMovieIDs, out.ByTMDBMovie, out.AmbiguousTMDBMovie); err != nil {
		return out, err
	}
	if err := c.resolveTMDBColumn(ctx, AdminCatalogTypeSeries, req.TMDBSeriesIDs, out.ByTMDBSeries, out.AmbiguousTMDBSeries); err != nil {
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

func (c *OverlayRuleCompiler) resolveExtColumn(ctx context.Context, col, provider, mediaType string, ids []string, dst map[string]string, amb map[string]bool) error {
	if len(ids) == 0 {
		return nil
	}
	var query string
	var args []any
	if mediaType != "" {
		query = fmt.Sprintf(`
			SELECT %s, content_id FROM media_items
			WHERE %s <> '' AND %s = ANY($1::text[]) AND type = $2
			UNION
			SELECT provider_id, content_id FROM media_item_provider_ids
			WHERE provider = $3 AND provider_id = ANY($1::text[]) AND item_type = $2
		`, col, col, col)
		args = []any{ids, mediaType, provider}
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
	rows, err := c.Pool.Query(ctx, query, args...)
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

func (c *OverlayRuleCompiler) resolveTMDBColumn(ctx context.Context, mediaType string, ids []string, dst map[string]string, amb map[string]bool) error {
	if err := c.resolveExtColumn(ctx, "tmdb_id", "tmdb", mediaType, ids, dst, amb); err != nil || len(ids) == 0 {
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
		if err := c.scanSluggedTMDBMatches(ctx, `
			SELECT q.lower_id, mi.content_id
			FROM unnest($1::text[], $2::text[]) AS q(lower_id, upper_id)
			JOIN media_items mi
			  ON mi.type = $3
			 AND mi.tmdb_id <> ''
			 AND mi.tmdb_id >= q.lower_id
			 AND mi.tmdb_id < q.upper_id
			 AND mi.tmdb_id LIKE q.lower_id || '-%'
		`, []any{boundedLowers, boundedUppers, mediaType}, dst, amb); err != nil {
			return err
		}
	}
	if len(allNines) > 0 {
		if err := c.scanSluggedTMDBMatches(ctx, `
			SELECT q.lower_id, mi.content_id
			FROM unnest($1::text[]) AS q(lower_id)
			JOIN media_items mi
			  ON mi.type = $2
			 AND mi.tmdb_id <> ''
			 AND mi.tmdb_id >= q.lower_id
			 AND mi.tmdb_id LIKE q.lower_id || '-%'
		`, []any{allNines, mediaType}, dst, amb); err != nil {
			return err
		}
	}
	return nil
}

func (c *OverlayRuleCompiler) scanSluggedTMDBMatches(ctx context.Context, query string, args []any, dst map[string]string, amb map[string]bool) error {
	rows, err := c.Pool.Query(ctx, query, args...)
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

// NormalizeOverlayTMDBID exposes catalog.NormalizeTMDBID for callers outside catalog.
func NormalizeOverlayTMDBID(raw string) string { return NormalizeTMDBID(strings.TrimSpace(raw)) }

// OverlayAccessScope projects a catalog AccessFilter into overlays.AccessScope.
func OverlayAccessScope(f AccessFilter) overlays.AccessScope {
	return overlays.AccessScope{
		NarrowsCatalog:      f.NarrowsCatalog(),
		HasAllowedLibraries: f.AllowedLibraryIDs != nil,
		AllowedLibraryIDs:   f.AllowedLibraryIDs,
		DisabledLibraryIDs:  f.DisabledLibraryIDs,
		MaturityActive:      f.Active() || len(f.ExcludedMediaTypes) > 0 || f.AllowedContentIDs != nil,
	}
}

package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// seasonCatalogColumnOverrides are the season relation's own values for the
// item columns; every other column carries the season's series' value, as
// the episode relation's do.
//
//nolint:goconst // The keys are column names, listed as the relation's data.
var seasonCatalogColumnOverrides = map[string]string{
	"content_id":           "s.content_id",
	"type":                 "'season'::text",
	"title":                seasonTitleSQL,
	"sort_title":           seasonTitleSQL,
	"original_title":       "COALESCE(s.original_title, '')",
	"year":                 "COALESCE(EXTRACT(YEAR FROM s.air_date)::integer, si.year)",
	"runtime":              "0",
	"overview":             "COALESCE(s.overview, '')",
	"tagline":              "COALESCE(s.tagline, '')",
	"rating_imdb":          "NULL::double precision",
	"rating_tmdb":          "NULL::double precision",
	"imdb_id":              "COALESCE(s.imdb_id, '')",
	"tmdb_id":              "COALESCE(s.tmdb_id, '')",
	"tvdb_id":              "COALESCE(s.tvdb_id, '')",
	"poster_path":          "COALESCE(NULLIF(s.poster_path, ''), si.poster_path)",
	"poster_source_path":   "CASE WHEN COALESCE(s.poster_path, '') <> '' THEN s.poster_source_path ELSE si.poster_source_path END",
	"poster_thumbhash":     "CASE WHEN COALESCE(s.poster_path, '') <> '' THEN s.poster_thumbhash ELSE si.poster_thumbhash END",
	"backdrop_source_path": "CASE WHEN COALESCE(s.backdrop_path, '') <> '' THEN s.backdrop_source_path ELSE si.backdrop_source_path END",
	"backdrop_path":        "COALESCE(NULLIF(s.backdrop_path, ''), si.backdrop_path)",
	"backdrop_thumbhash":   "CASE WHEN COALESCE(s.backdrop_path, '') <> '' THEN s.backdrop_thumbhash ELSE si.backdrop_thumbhash END",
	"metadata_s3_path":     "s.metadata_s3_path",
	"metadata_etag":        "s.metadata_etag",
	"season_count":         "NULL::integer",
	"release_date":         "s.air_date",
	"created_at":           "s.created_at",
	"updated_at":           "s.updated_at",
}

const seasonTitleSQL = "COALESCE(NULLIF(BTRIM(s.title), ''), 'Season ' || s.season_number::text)"

// seasonCatalogBaseRelation presents seasons in the item columns' shape,
// aliased mi like episodeCatalogBaseRelation, with the series in
// season_series_id. Only seasons of a TV series, for the reason the episode
// relation gives.
var seasonCatalogBaseRelation = func() string {
	exprs := make([]string, 0, len(itemColumnNames)+1)
	for _, column := range itemColumnNames {
		name, _, _ := strings.Cut(column, "::")
		expr, ok := seasonCatalogColumnOverrides[name]
		if !ok {
			expr = "si." + name
		}
		exprs = append(exprs, expr+" AS "+name)
	}
	exprs = append(exprs, "s.series_id AS season_series_id")
	return `(SELECT ` + strings.Join(exprs, ", ") + `
	FROM seasons s
	JOIN media_items si ON si.content_id = s.series_id AND si.type = 'series') mi`
}()

// GetListedMembersByIDsWithAccess is GetListedByIDsWithAccess for a stored
// collection's members, which can be titles, episodes, or seasons. An
// episode or season comes back in an item's shape with its own type, and
// the viewer sees it when they can see its series, as detail and playback
// decide; an episode also needs a file in some library.
func (r *ItemRepository) GetListedMembersByIDsWithAccess(ctx context.Context, contentIDs []string, access AccessFilter) ([]*models.MediaItem, error) {
	items, err := r.GetListedByIDsWithAccess(ctx, contentIDs, access)
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(items))
	for _, item := range items {
		found[item.ContentID] = true
	}
	rest := make([]string, 0, len(contentIDs)-len(items))
	for _, id := range contentIDs {
		if !found[id] {
			rest = append(rest, id)
		}
	}
	if len(rest) == 0 || (access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0) {
		return items, nil
	}
	for _, relation := range []struct{ from, seriesColumn string }{
		{episodeCatalogBaseRelation, "mi.episode_series_id"},
		{seasonCatalogBaseRelation, "mi.season_series_id"},
	} {
		args := []any{rest}
		argIdx := 2
		var conditions []string
		appendListedLibraryAccessConditions(relation.seriesColumn, access, &conditions, &args, &argIdx)
		applyAccessFilterKeyed("mi", relation.seriesColumn, AccessFilter{MaturityLimits: access.MaturityLimits, ExcludedMediaTypes: access.ExcludedMediaTypes}, &conditions, &args, &argIdx)
		sql := `SELECT ` + itemColumns + ` FROM ` + relation.from + ` WHERE ` +
			strings.Join(append([]string{"mi.content_id = ANY($1)"}, conditions...), " AND ")
		rows, err := r.pool.Query(ctx, sql, args...)
		if err != nil {
			return nil, fmt.Errorf("fetching collection episode and season members: %w", err)
		}
		more, err := scanItems(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, more...)
	}
	return items, nil
}

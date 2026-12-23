package catalog

import (
	"context"
	"fmt"
	"strings"
)

// customTagListLimit bounds the tag list. Tags are typed by curators, so a
// server holds tens of them; the bound only keeps a runaway list cheap.
const customTagListLimit = 1000

// ListCustomTags lists the custom tags on the movies and series filter can
// see, most used first, each with how many of those titles carry it. Tags are
// stored normalized (access.NormalizeTags), so each tag has one spelling.
func (r *ItemRepository) ListCustomTags(ctx context.Context, filter AccessFilter) ([]FacetValue, error) {
	conditions := []string{"mi.custom_tags <> '{}'", "mi.type IN ('movie', 'series')"}
	var args []any
	argIdx := 1
	appendListedLibraryAccessConditions("mi.content_id", filter, &conditions, &args, &argIdx)
	applyAccessFilter("mi", filter.CeilingChecked(), &conditions, &args, &argIdx)
	query := fmt.Sprintf(`
		SELECT tag, COUNT(*)
		FROM media_items mi, unnest(mi.custom_tags) AS tag
		WHERE %s
		GROUP BY tag
		ORDER BY 2 DESC, tag
		LIMIT %d`, strings.Join(conditions, " AND "), customTagListLimit)
	tags, err := scanFacetValues(ctx, r.pool, query, args)
	if err != nil {
		return nil, fmt.Errorf("listing custom tags: %w", err)
	}
	return tags, nil
}

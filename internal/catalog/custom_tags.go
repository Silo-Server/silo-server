package catalog

import (
	"context"
	"fmt"
	"strings"
)

// customTagListLimit bounds the tag list. Tags are typed by curators, so a
// server holds tens of them; the bound only keeps a runaway list cheap.
const customTagListLimit = 1000

// CustomTagCount is one custom tag and how many movies and series the viewer
// can see that carry it.
type CustomTagCount struct {
	Tag        string
	TitleCount int
}

// ListCustomTags lists the custom tags on the movies and series filter can
// see, most used first. Spellings that differ only in case are one tag,
// shown in its most used spelling.
func (r *ItemRepository) ListCustomTags(ctx context.Context, filter AccessFilter) ([]CustomTagCount, error) {
	conditions := []string{"mi.custom_tags <> '{}'", "mi.type IN ('movie', 'series')", InSomeLibraryWhere("mi.content_id")}
	var args []any
	argIdx := 1
	if _, none := filter.LibraryScope(nil); none {
		return []CustomTagCount{}, nil
	}
	appendLibraryAccessConditions("mi.content_id", filter, &conditions, &args, &argIdx)
	applyAccessFilter("mi", filter, &conditions, &args, &argIdx)
	query := fmt.Sprintf(`
		SELECT mode() WITHIN GROUP (ORDER BY tag COLLATE "C"), COUNT(DISTINCT mi.content_id)
		FROM media_items mi, unnest(mi.custom_tags) AS tag
		WHERE %s
		GROUP BY lower(tag)
		ORDER BY 2 DESC, lower(tag)
		LIMIT %d`, strings.Join(conditions, " AND "), customTagListLimit)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing custom tags: %w", err)
	}
	defer rows.Close()
	out := []CustomTagCount{}
	for rows.Next() {
		var tag CustomTagCount
		if err := rows.Scan(&tag.Tag, &tag.TitleCount); err != nil {
			return nil, fmt.Errorf("scanning custom tag: %w", err)
		}
		out = append(out, tag)
	}
	return out, rows.Err()
}

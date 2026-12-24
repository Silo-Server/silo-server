package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// bookAuthorsSQL lists up to $3 author names per content ID in $1, in credit
// order. Like audiobookPeopleFromCrew on the detail page it keeps the author
// credits whose name is not blank by Go's strings.TrimSpace.
var bookAuthorsSQL = `
	SELECT target.content_id, author.name
	FROM unnest($1::text[]) WITH ORDINALITY AS target(content_id, ord)
	CROSS JOIN LATERAL (
		SELECT p.name, ip.sort_order, ip.person_id
		FROM item_people ip
		JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = target.content_id
		  AND ip.kind = $2
		  AND BTRIM(p.name, ` + SQLTrimSpaceChars + `) <> ''
		ORDER BY ip.sort_order, ip.person_id
		LIMIT $3
	) author
	ORDER BY target.ord, author.sort_order, author.person_id`

// ListBookAuthors returns at most limit author names for each book, audiobook
// and ebook among items, in credit order: the first names its detail page lists
// under its authors for this viewer. One query covers every item, so callers
// pass one page of cards. An item with no author credit is absent, and a page
// without books costs nothing.
func ListBookAuthors(ctx context.Context, pool *pgxpool.Pool, items []*models.MediaItem, limit int, filter AccessFilter) (map[string][]string, error) {
	authors := make(map[string][]string, len(items))
	if pool == nil || limit <= 0 {
		return authors, nil
	}
	// credited is the item to show the authors of an ID's own under.
	credited := make(map[string]string, len(items))
	var bookIDs []string
	for _, item := range items {
		if item == nil || item.ContentID == "" || item.Type != bookItemType && !slices.Contains(editionItemTypes, item.Type) {
			continue
		}
		credited[item.ContentID] = item.ContentID
		if item.Type == bookItemType && !creditsLocked(item) {
			bookIDs = append(bookIDs, item.ContentID)
		}
	}
	if len(credited) == 0 {
		return authors, nil
	}
	instead, err := editionsShownInstead(ctx, pool, bookIDs, filter)
	if err != nil {
		return nil, fmt.Errorf("listing book authors: %w", err)
	}
	for book, edition := range instead {
		delete(credited, book)
		if edition != "" {
			credited[edition] = book
		}
	}
	rows, err := pool.Query(ctx, bookAuthorsSQL, slices.Collect(maps.Keys(credited)), int(models.PersonKindAuthor), limit)
	if err != nil {
		return nil, fmt.Errorf("listing book authors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var contentID, name string
		if err := rows.Scan(&contentID, &name); err != nil {
			return nil, fmt.Errorf("scanning book author: %w", err)
		}
		shownUnder := credited[contentID]
		authors[shownUnder] = append(authors[shownUnder], name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating book authors: %w", err)
	}
	return authors, nil
}

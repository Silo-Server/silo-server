package catalog

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/jackc/pgx/v5"
)

// CardEdition is an edition as the card of its book needs it.
type CardEdition struct {
	BookEdition
	// Shown is set on the edition the viewer is shown the book's text and cover
	// from. None has it when that one is in another library.
	Shown bool
	// Playable is set when it has a file that is there and the viewer may play.
	Playable bool
	// DurationSeconds is an audiobook's length and PageCount an ebook's, 0 when
	// its files do not say.
	DurationSeconds, PageCount int
}

// CardEditions returns the editions of each book in bookIDs that filter's viewer
// may see, in the book's order. With libraryIDs, it keeps to editions in those
// libraries, as a page of cards from them does.
func CardEditions(ctx context.Context, q rowQuerier, bookIDs []string, libraryIDs []int, filter AccessFilter) (map[string][]CardEdition, error) {
	if len(bookIDs) == 0 {
		return nil, nil
	}
	args := []any{bookIDs}
	argIdx := 2
	conditions := []string{"be.work_content_id = ANY($1::text[])"}
	if len(libraryIDs) > 0 {
		scope, none := filter.LibraryScope(libraryIDs)
		if none {
			return nil, nil
		}
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = e.content_id AND mil.media_folder_id = ANY($%d::int[]))`, argIdx))
		args = append(args, scope)
		argIdx++
	}
	ApplyItemAccess("e", ItemRead{Listed: true, Types: editionItemTypes, ByKey: true}, filter, &conditions, &args, &argIdx)
	playable := playableEditionSQL(filter, libraryIDs, &args, &argIdx)
	// An ebook's files are formats of one text, and their duration is its page
	// count.
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := q.Query(ctx, `
		SELECT be.work_content_id, e.content_id, e.type,
		       (bw.source_edition_id = e.content_id) IS TRUE, `+playable+`,
		       CASE e.type WHEN 'audiobook' THEN COALESCE(e.runtime, 0) * 60 ELSE 0 END,
		       CASE e.type WHEN 'ebook' THEN COALESCE((
		           SELECT MAX(mf.duration) FROM media_files mf
		           WHERE mf.content_id = e.content_id AND mf.missing_since IS NULL), 0) ELSE 0 END
		FROM book_editions be
		JOIN media_items e ON e.content_id = be.edition_content_id
		LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY be.work_content_id, be.created_at, be.edition_content_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the editions on book cards: %w", err)
	}
	editions := make(map[string][]CardEdition, len(bookIDs))
	var book string
	var edition CardEdition
	if _, err := pgx.ForEachRow(rows, []any{&book, &edition.ContentID, &edition.Type, &edition.Shown, &edition.Playable, &edition.DurationSeconds, &edition.PageCount}, func() error {
		editions[book] = append(editions[book], edition)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the editions on book cards: %w", err)
	}
	instead, err := editionsShownInstead(ctx, q, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	for book, shown := range instead {
		for i := range editions[book] {
			editions[book][i].Shown = editions[book][i].ContentID == shown
		}
	}
	return editions, nil
}

// ShownEditions returns the edition that filter's viewer is shown the text and
// cover of each book from.
func ShownEditions(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string]string, error) {
	shown, err := queryIDPairs(ctx, q, `
		SELECT work_content_id, source_edition_id FROM book_works
		WHERE work_content_id = ANY($1::text[]) AND source_edition_id IS NOT NULL`, bookIDs)
	if err != nil {
		return nil, fmt.Errorf("reading the editions books show: %w", err)
	}
	instead, err := editionsShownInstead(ctx, q, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	maps.Copy(shown, instead)
	return shown, nil
}

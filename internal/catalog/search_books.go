package catalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// A book's row has the text of its source edition (see book_shown.go). A search
// must not find the book by that text for a viewer who may not see that edition:
// it would tell them which hidden edition the book has. What they may see finds it:
// the titles, overviews and aliases of their editions. A search engine has documents of
// single editions for that (catalogSearchDocument.Editions).

// bookSearch is how a PostgreSQL search finds the books among its results.
type bookSearch struct {
	// editions admits the editions the viewer may see (foundEditionConditions). It is
	// "" when the search returns no books.
	editions string
	// limited is set for a viewer who may not see every title. The row of a book then
	// finds it only by what an admin wrote there. Its editions find it by the rest.
	limited bool
}

// newBookSearch is the bookSearch for items of types, empty for any.
func newBookSearch(types []string, filter AccessFilter, args *[]any, argIdx *int) bookSearch {
	if rowsJudgedAmong(types, filter.withoutAbsentBooks(types)) == everyRow {
		return bookSearch{}
	}
	return bookSearch{editions: foundEditionConditions(filter, args, argIdx), limited: filter.NarrowsCatalog()}
}

// ownText are the conditions under which the item alias is found by the text of its
// own row that the lock field covers.
func (b bookSearch) ownText(alias string, field int) []string {
	if !b.limited {
		return nil
	}
	return []string{fmt.Sprintf("(%[1]s.type <> '%[2]s' OR %[3]d = ANY(%[1]s.locked_fields))", alias, bookItemType, field)}
}

// showsSource holds when the viewer may see the edition that the text of the book
// bookID is from.
func (b bookSearch) showsSource(bookID string) string {
	return sourceShownSQL(bookID, b.editions)
}

// aliases selects the aliases mia that match, each with the item it finds. For a
// limited viewer that of an edition finds its book, and those of a book, the
// translations of its source edition's title, find it when they may see that edition.
// The aliases of editions are left out for everyone else: the join slowed a search
// that many aliases match by up to a fifth.
func (b bookSearch) aliases(match string) string {
	if !b.limited {
		return "SELECT mia.content_id, mia.normalized_title FROM media_item_aliases mia WHERE " + match
	}
	// The edition is looked up for each alias of a book. Joined, all of media_items is
	// read for them.
	return `SELECT COALESCE(link.work_content_id, mia.content_id) AS content_id, mia.normalized_title
			FROM media_item_aliases mia
			LEFT JOIN book_editions link ON link.edition_content_id = mia.content_id
			LEFT JOIN book_works book ON book.work_content_id = mia.content_id
			WHERE ` + match + ` AND CASE WHEN link.work_content_id IS NOT NULL THEN EXISTS (
				SELECT 1 FROM media_items edition
				JOIN book_editions be ON be.edition_content_id = edition.content_id
				WHERE edition.content_id = link.edition_content_id AND ` + b.editions + ` OFFSET 0)
			WHEN book.work_content_id IS NOT NULL THEN ` + b.showsSource("mia.content_id") + ` ELSE TRUE END`
}

// titles selects the titles of the editions that the viewer may see and that match, a
// condition on the edition's row, each with the book.
func (b bookSearch) titles(match string) string {
	return `SELECT be.work_content_id AS content_id, edition.title_normalized AS normalized_title
			FROM media_items edition
			JOIN book_editions be ON be.edition_content_id = edition.content_id
			WHERE ` + match + ` AND ` + b.editions
}

// names is aliases, with titles when the search returns books.
func (b bookSearch) names(titleMatch, aliasMatch string) string {
	if b.editions == "" {
		return b.aliases(aliasMatch)
	}
	return b.aliases(aliasMatch) + "\n\t\t\tUNION ALL\n\t\t\t" + b.titles(titleMatch)
}

// overviewSource is one way a search finds media items by an overview.
type overviewSource struct {
	from string
	// vector holds the overview.
	vector     string
	conditions []string
}

// overviews are the ways to find the items that conditions admit by their overview.
// For a limited viewer a book is found by the overview of an edition, unless an admin
// wrote the book's own, which is then the one it shows.
func (b bookSearch) overviews(conditions []string) []overviewSource {
	sources := []overviewSource{{
		from: "media_items mi", vector: mediaSearchOverviewVector,
		conditions: slices.Concat([]string{searchOverviewMatchCondition(mediaSearchOverviewVector)}, b.ownText("mi", fieldOverviewLocked), conditions),
	}}
	if !b.limited {
		return sources
	}
	return append(sources, overviewSource{
		from: `media_items mi JOIN (
				SELECT DISTINCT ON (be.work_content_id) be.work_content_id, edition.search_overview_vector
				FROM media_items edition
				JOIN book_editions be ON be.edition_content_id = edition.content_id
				WHERE ` + searchOverviewMatchCondition("edition.search_overview_vector") + ` AND ` + b.editions + `
				ORDER BY be.work_content_id, ` + overviewRankSQL("edition.search_overview_vector") + ` DESC
			) described ON described.work_content_id = mi.content_id`,
		vector:     "described.search_overview_vector",
		conditions: append([]string{fmt.Sprintf("NOT (%d = ANY(mi.locked_fields))", fieldOverviewLocked)}, conditions...),
	})
}

// booksOfFoundEditions returns the book that each of the editions a search engine found
// belongs to now, for those that viewer may see. The index can lag behind, so an edition
// that has no book any more is left out too.
func (r *ItemRepository) booksOfFoundEditions(ctx context.Context, editionIDs []string, viewer AccessFilter) (map[string]string, error) {
	if len(editionIDs) == 0 {
		return nil, nil
	}
	args, argIdx := []any{editionIDs}, 2
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, `
		SELECT be.edition_content_id, be.work_content_id
		FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id
		WHERE be.edition_content_id = ANY($1::text[]) AND `+editionConditions(viewer, true, &args, &argIdx), args...)
	if err != nil {
		return nil, fmt.Errorf("reading the books of found editions: %w", err)
	}
	books := make(map[string]string, len(editionIDs))
	var edition, book string
	if _, err := pgx.ForEachRow(rows, []any{&edition, &book}, func() error {
		books[edition] = book
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the books of found editions: %w", err)
	}
	return books, nil
}

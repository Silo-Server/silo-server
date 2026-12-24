package catalog

import (
	"context"
	"fmt"
)

// The lookups between a book (type 'book') and its editions, the audiobook and
// ebook items linked to it in book_editions. None of them checks what a viewer
// may see: an edition can be hidden from a viewer who sees its book.

// BookEdition is one edition of a book.
type BookEdition struct {
	ContentID string
	// Type is the edition's item type: audiobook or ebook.
	Type string
}

// BookIDSQL returns an expression for the book an item belongs to, where idExpr
// is the item's content ID: the book of an edition, and the ID itself for a
// book, an edition without one and every other item. It probes the primary key
// of book_editions for each row.
func BookIDSQL(idExpr string) string {
	return "COALESCE((SELECT be.work_content_id FROM public.book_editions be WHERE be.edition_content_id = " + idExpr + "), " + idExpr + ")"
}

// BooksOfEditionsSQL returns a query of (id, state_id) for the IDs in the text[]
// expression idsExpr that are editions, with the book of each. It is one index
// scan, where BookIDSQL runs a lookup for each row; use it for a page of IDs.
func BooksOfEditionsSQL(idsExpr string) string {
	return "SELECT be.edition_content_id AS id, be.work_content_id AS state_id FROM public.book_editions be WHERE be.edition_content_id = ANY(" + idsExpr + ")"
}

// MissingStateSQL returns a query for the IDs of $3 whose state the profile $2
// of account $1 does not have in table, a table of rows by media_item_id. An
// edition stands for its book, and of several editions of one book it returns
// one, as an import adds one row for them.
func MissingStateSQL(table string) string {
	return `
		SELECT DISTINCT ON (x.state_id) x.item
		FROM (SELECT u.item, ` + BookIDSQL("u.item") + ` AS state_id FROM unnest($3::text[]) AS u(item)) x
		WHERE NOT EXISTS (SELECT 1 FROM ` + table + ` s WHERE s.user_id = $1 AND s.profile_id = $2 AND s.media_item_id = x.state_id)
		ORDER BY x.state_id, x.item`
}

// BooksOfEditions is the package's BooksOfEditions on the repository's pool.
func (r *ItemRepository) BooksOfEditions(ctx context.Context, ids []string) (map[string]string, error) {
	return BooksOfEditions(ctx, r.pool, ids)
}

// BooksOfEditions returns the book of each edition in ids. IDs that belong to
// no book, and books themselves, are left out.
func BooksOfEditions(ctx context.Context, q rowQuerier, ids []string) (map[string]string, error) {
	books := make(map[string]string)
	if len(ids) == 0 {
		return books, nil
	}
	rows, err := q.Query(ctx, BooksOfEditionsSQL("$1::text[]"), ids)
	if err != nil {
		return nil, fmt.Errorf("reading the books of editions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var edition, book string
		if err := rows.Scan(&edition, &book); err != nil {
			return nil, fmt.Errorf("reading the books of editions: %w", err)
		}
		books[edition] = book
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the books of editions: %w", err)
	}
	return books, nil
}

// EditionsOfBooks returns the editions of each book in ids, in the order they
// came to it. IDs that are not books are left out.
func EditionsOfBooks(ctx context.Context, q rowQuerier, ids []string) (map[string][]BookEdition, error) {
	editions := make(map[string][]BookEdition)
	if len(ids) == 0 {
		return editions, nil
	}
	rows, err := q.Query(ctx, `
		SELECT be.work_content_id, be.edition_content_id, mi.type
		FROM book_editions be
		JOIN media_items mi ON mi.content_id = be.edition_content_id
		WHERE be.work_content_id = ANY($1::text[])
		ORDER BY be.work_content_id, be.created_at, be.edition_content_id`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the editions of books: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var book string
		var edition BookEdition
		if err := rows.Scan(&book, &edition.ContentID, &edition.Type); err != nil {
			return nil, fmt.Errorf("reading the editions of books: %w", err)
		}
		editions[book] = append(editions[book], edition)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the editions of books: %w", err)
	}
	return editions, nil
}

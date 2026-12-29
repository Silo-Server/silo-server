package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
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

// MovedBookIDs returns where the state is of those ids that the catalog no longer
// has: under a book's new ID, or on the item that an edition merged into. Any
// other ID is left out, also that of an edition the viewer may not see.
func MovedBookIDs(ctx context.Context, q rowQuerier, ids []string) (map[string]string, error) {
	moved, err := queryIDPairs(ctx, q, `
		SELECT gone.id, public.book_state_item(gone.id)
		FROM unnest($1::text[]) AS gone(id)
		WHERE NOT EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = gone.id)
		  AND EXISTS (SELECT 1 FROM book_state_moves m WHERE m.from_id = gone.id)`, ids)
	if err != nil {
		return nil, fmt.Errorf("following the old IDs of books: %w", err)
	}
	return moved, nil
}

// BookIDsMovedSince returns where the state is of those ids that a book or an edition
// gave up after at. By now such an ID can be that of another book.
func BookIDsMovedSince(ctx context.Context, q rowQuerier, ids []string, at time.Time) (map[string]string, error) {
	moved, err := queryIDPairs(ctx, q, `
		SELECT saved.id, public.book_state_item(saved.id, first.id - 1)
		FROM (SELECT DISTINCT unnest($1::text[]) AS id) saved
		CROSS JOIN LATERAL (SELECT min(m.id) AS id FROM book_state_moves m WHERE m.from_id = saved.id AND m.moved_at > $2) first
		WHERE first.id IS NOT NULL`, ids, at)
	if err != nil {
		return nil, fmt.Errorf("finding books by the IDs they had: %w", err)
	}
	return moved, nil
}

// OnlyEditions returns, by ids[i], the one edition of kinds[i] in the book books[i]. An
// entry whose book has none or several of the kind is left out. State kept on an
// edition's ID, such as progress, cannot follow it to a book.
func OnlyEditions(ctx context.Context, q rowQuerier, ids, books, kinds []string) (map[string]string, error) {
	editions, err := queryIDPairs(ctx, q, `
		SELECT saved.id, MIN(be.edition_content_id)
		FROM unnest($1::text[], $2::text[], $3::text[]) AS saved(id, book, kind)
		JOIN book_editions be ON be.work_content_id = saved.book
		JOIN media_items edition ON edition.content_id = be.edition_content_id AND edition.type = saved.kind
		GROUP BY saved.id HAVING COUNT(*) = 1`, ids, books, kinds)
	if err != nil {
		return nil, fmt.Errorf("finding the editions of books: %w", err)
	}
	return editions, nil
}

// PresentItemIDs returns ids with the item that stands for each now, in order and
// once: the book of an edition, the present ID of a book that has another one by
// now, and any other ID unchanged. It is for lists of IDs that were saved.
func PresentItemIDs(ctx context.Context, q rowQuerier, ids []string) ([]string, error) {
	items, err := queryIDPairs(ctx, q, `
		SELECT saved.id, COALESCE(be.work_content_id, public.book_state_item(saved.id))
		FROM unnest($1::text[]) AS saved(id)
		LEFT JOIN media_items mi ON mi.content_id = saved.id
		LEFT JOIN book_editions be ON be.edition_content_id = saved.id
		WHERE be.work_content_id IS NOT NULL OR mi.content_id IS NULL`, ids)
	if err != nil {
		return nil, fmt.Errorf("following saved item IDs: %w", err)
	}
	return userstore.BookState(items).All(ids), nil
}

// queryIDPairs reads the rows of a query that takes ids and returns two IDs, the
// first as the key.
func queryIDPairs(ctx context.Context, q rowQuerier, sql string, ids []string, args ...any) (map[string]string, error) {
	pairs := make(map[string]string)
	rows, err := q.Query(ctx, sql, append([]any{ids}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return nil, err
		}
		pairs[from] = to
	}
	return pairs, rows.Err()
}

// BooksOfEditions is the package's BooksOfEditions on the repository's pool.
func (r *ItemRepository) BooksOfEditions(ctx context.Context, ids []string) (map[string]string, error) {
	return BooksOfEditions(ctx, r.pool, ids)
}

// BooksOfEditions returns the book of each edition in ids. IDs that belong to
// no book, and books themselves, are left out.
func BooksOfEditions(ctx context.Context, q rowQuerier, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	books, err := queryIDPairs(ctx, q, BooksOfEditionsSQL("$1::text[]"), ids)
	if err != nil {
		return nil, fmt.Errorf("reading the books of editions: %w", err)
	}
	return books, nil
}

// BookCreatedAt returns when a book was created, the zero time when there is none
// with this ID. A book that takes another ID keeps the time, so it tells the book
// from another one that it was merged into.
func (r *ItemRepository) BookCreatedAt(ctx context.Context, bookID string) (created time.Time, err error) {
	err = r.pool.QueryRow(ctx, `SELECT created_at FROM book_works WHERE work_content_id = $1`, bookID).Scan(&created)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, fmt.Errorf("reading the age of book %s: %w", bookID, err)
	}
	return created, nil
}

// UnlockBook drops an admin's locks on the book that was created at the given
// time, if bookID is still that one, and reports whether it is. A curator needs
// access to every library of the book.
func (r *ItemRepository) UnlockBook(ctx context.Context, bookID string, created time.Time) (bool, error) {
	tx, err := r.pool.BeginTx(ctx, MetadataCurationTxOptions(ctx))
	if err != nil {
		return false, fmt.Errorf("unlocking book %s: %w", bookID, err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	tag, err := tx.Exec(ctx, `
		SELECT 1 FROM media_items mi JOIN book_works bw ON bw.work_content_id = mi.content_id
		WHERE mi.content_id = $1 AND bw.created_at = $2
		FOR UPDATE OF mi`, bookID, created)
	if err != nil {
		return false, fmt.Errorf("unlocking book %s: %w", bookID, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := r.UpdateMetadataTx(ctx, tx, bookID, &MetadataUpdate{LockedFields: &[]int{}}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// EditionsOfBooks is the package's EditionsOfBooks on the repository's pool.
func (r *ItemRepository) EditionsOfBooks(ctx context.Context, ids []string) (map[string][]BookEdition, error) {
	return EditionsOfBooks(ctx, r.pool, ids)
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

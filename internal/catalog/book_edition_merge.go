package catalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// MoveBookLinksTx carries the book of an audiobook or ebook along when that
// item merges into another, in the merge's transaction and before the item is
// deleted. A favorite, rating or collection entry of a book sits on the book,
// not on the edition, and would be left on an ID that goes away with its last
// edition. Items that are not audiobooks or ebooks are left alone.
//
// Every writer but EnsureWork goes from an edition and its library memberships
// to its book, as the triggers do. So this locks the two items and their
// memberships, which the merge is about to change, before the books.
func MoveBookLinksTx(ctx context.Context, tx pgx.Tx, fromID, toID string) error {
	items := []string{fromID, toID}
	var locked int64
	for _, sql := range []string{
		`SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) AND type IN ('audiobook', 'ebook') ORDER BY content_id FOR UPDATE`,
		`SELECT 1 FROM media_item_libraries mil JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE mil.content_id = ANY($1::text[]) AND mi.type IN ('audiobook', 'ebook')
			ORDER BY mil.content_id, mil.media_folder_id FOR UPDATE OF mil`,
	} {
		tag, err := tx.Exec(ctx, sql, items)
		if err != nil {
			return fmt.Errorf("locking %s and %s for a merge: %w", fromID, toID, err)
		}
		locked += tag.RowsAffected()
	}
	if locked == 0 {
		return nil // Neither is an audiobook or ebook.
	}
	var fromBook, toBook string
	var onlyEdition bool
	// Lock the books before counting editions: another merge may be taking the
	// other edition out. Read again under the locks, until they cover what the
	// read found.
	for books := []string(nil); ; {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(mine.work_content_id, ''), COALESCE(theirs.work_content_id, ''),
			       NOT EXISTS (SELECT 1 FROM book_editions other
			                   WHERE other.work_content_id = mine.work_content_id AND other.edition_content_id <> $1)
			FROM (SELECT 1) one
			LEFT JOIN book_editions mine ON mine.edition_content_id = $1
			LEFT JOIN book_editions theirs ON theirs.edition_content_id = $2`, fromID, toID).Scan(&fromBook, &toBook, &onlyEdition); err != nil {
			return fmt.Errorf("reading the books of %s and %s: %w", fromID, toID, err)
		}
		if found := []string{fromBook, toBook}; !slices.Equal(found, books) {
			if _, err := tx.Exec(ctx, `
				SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, found); err != nil {
				return fmt.Errorf("locking the books of %s and %s: %w", fromID, toID, err)
			}
			books = found
			continue
		}
		break
	}
	switch {
	case fromBook == "" && toBook == "":
		// The state waits on the edition that stays until that has a book.
		return reattribute.MoveEditionsToBooks(ctx, tx, []string{fromID}, []string{toID})
	case toBook == "":
		if _, err := tx.Exec(ctx, `
			UPDATE book_editions SET edition_content_id = $2, updated_at = now() WHERE edition_content_id = $1`,
			fromID, toID); err != nil {
			return fmt.Errorf("moving the book of %s to %s: %w", fromID, toID, err)
		}
		toBook = fromBook
	case fromBook != "" && fromBook != toBook && onlyEdition:
		if _, err := reattribute.Run(ctx, tx, reattribute.Options{FromContentID: fromBook, ToContentID: toBook, WholeItem: true}); err != nil {
			return fmt.Errorf("moving user state from book %s to %s: %w", fromBook, toBook, err)
		}
		if err := reattribute.NoteBookMove(ctx, tx, fromBook, toBook); err != nil {
			return err
		}
	}
	// What a person kept on either item while it had no book, or what the merge
	// just moved onto the one that stays.
	return reattribute.MoveEditionsToBooks(ctx, tx, items, []string{toBook, toBook})
}

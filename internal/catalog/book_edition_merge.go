package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// MoveBookLinksTx carries the book of an audiobook or ebook along when that
// item merges into another, in the merge's transaction and before the item is
// deleted. A favorite, rating or collection entry of a book sits on the book,
// not on the edition, and would be left on an ID that goes away with its last
// edition. An item that is not linked to a book is left alone.
//
// Every writer but EnsureWork goes from an edition and its library memberships
// to its book, as the triggers do. So this locks the two items and their
// memberships, which the merge is about to change, before the books.
func MoveBookLinksTx(ctx context.Context, tx pgx.Tx, fromID, toID string) error {
	items := []string{fromID, toID}
	for _, sql := range []string{
		`SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) AND type IN ('audiobook', 'ebook') ORDER BY content_id FOR UPDATE`,
		`SELECT 1 FROM media_item_libraries mil WHERE content_id = ANY($1::text[])
			AND EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = mil.content_id AND mi.type IN ('audiobook', 'ebook'))
			ORDER BY content_id, media_folder_id FOR UPDATE OF mil`,
	} {
		if _, err := tx.Exec(ctx, sql, items); err != nil {
			return fmt.Errorf("locking %s and %s for a merge: %w", fromID, toID, err)
		}
	}
	var fromBook, toBook string
	var onlyEdition bool
	// Lock the books before counting editions: another merge may be taking the
	// other edition out. Read again under the locks, until they cover what the
	// read found.
	for locked := []string(nil); ; {
		err := tx.QueryRow(ctx, `
			SELECT mine.work_content_id, COALESCE(theirs.work_content_id, ''),
			       NOT EXISTS (SELECT 1 FROM book_editions other
			                   WHERE other.work_content_id = mine.work_content_id AND other.edition_content_id <> $1)
			FROM book_editions mine
			LEFT JOIN book_editions theirs ON theirs.edition_content_id = $2
			WHERE mine.edition_content_id = $1`, fromID, toID).Scan(&fromBook, &toBook, &onlyEdition)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the books of %s and %s: %w", fromID, toID, err)
		}
		if books := []string{fromBook, toBook}; !slices.Equal(books, locked) {
			if _, err := tx.Exec(ctx, `
				SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, books); err != nil {
				return fmt.Errorf("locking the books of %s and %s: %w", fromID, toID, err)
			}
			locked = books
			continue
		}
		break
	}
	if toBook == "" {
		if _, err := tx.Exec(ctx, `
			UPDATE book_editions SET edition_content_id = $2, updated_at = now() WHERE edition_content_id = $1`,
			fromID, toID); err != nil {
			return fmt.Errorf("moving the book of %s to %s: %w", fromID, toID, err)
		}
		return nil
	}
	if fromBook == toBook || !onlyEdition {
		return nil
	}
	if _, err := reattribute.Run(ctx, tx, reattribute.Options{FromContentID: fromBook, ToContentID: toBook, WholeItem: true}); err != nil {
		return fmt.Errorf("moving user state from book %s to %s: %w", fromBook, toBook, err)
	}
	return nil
}

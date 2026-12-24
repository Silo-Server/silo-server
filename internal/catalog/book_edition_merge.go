package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// MoveBookLinksTx keeps books together when one item merges into another, in
// the merge's transaction and before the merged item is deleted. Two books
// become one with the editions of both. When two editions merge, the merged
// one's book goes along: a favorite, rating or collection entry of a book sits
// on the book, and would be left on an ID that goes away with its last edition.
// Items without a link are left alone.
func MoveBookLinksTx(ctx context.Context, tx pgx.Tx, fromID, toID string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE book_editions SET work_content_id = $2, updated_at = now() WHERE work_content_id = $1`, fromID, toID); err != nil {
		return fmt.Errorf("moving the editions of %s to %s: %w", fromID, toID, err)
	}
	var fromBook, toBook string
	var onlyEdition bool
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

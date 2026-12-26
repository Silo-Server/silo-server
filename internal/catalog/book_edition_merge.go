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
// Call it before reattribute.Run or any other move of user rows. Run would settle
// a conflict by its own rules, and lock those rows before the items.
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
	case toBook == "" && fromBook != "":
		if _, err := tx.Exec(ctx, `
			UPDATE book_editions SET edition_content_id = $2, updated_at = now() WHERE edition_content_id = $1`,
			fromID, toID); err != nil {
			return fmt.Errorf("moving the book of %s to %s: %w", fromID, toID, err)
		}
		toBook = fromBook
	case fromBook != "" && fromBook != toBook && onlyEdition:
		if err := reattribute.MergeBooks(ctx, tx, fromBook, toBook); err != nil {
			return err
		}
	}
	if err := moveMatchDecisionsTx(ctx, tx, fromID, toID); err != nil {
		return err
	}
	return reattribute.MoveMergedEdition(ctx, tx, fromID, toID, toBook)
}

// moveMatchDecisionsTx carries over what admins said about an edition that merges
// into another: with which editions it is one book, and with which it is not. They
// would go with the item, and the link rules would undo a "Move out". Where both
// have a decision about the same edition, the later one stays.
func moveMatchDecisionsTx(ctx context.Context, tx pgx.Tx, fromID, toID string) error {
	const said = `(
		SELECT target_content_id AS other, source_content_id AS id, decision, created_by, created_at, updated_at FROM literary_work_match_decisions
		UNION ALL
		SELECT source_content_id, target_content_id, decision, created_by, created_at, updated_at FROM literary_work_match_decisions)`
	for _, sql := range []string{
		`DELETE FROM literary_work_match_decisions d USING ` + said + ` moved
			WHERE moved.id = $1 AND moved.updated_at > d.updated_at
			  AND (d.source_content_id, d.target_content_id) IN (($2, moved.other), (moved.other, $2))`,
		`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision, created_by, created_at, updated_at)
			SELECT DISTINCT ON (moved.other) moved.other, $2, moved.decision, moved.created_by, moved.created_at, moved.updated_at FROM ` + said + ` moved
			WHERE moved.id = $1 AND moved.other <> $2
			  AND NOT EXISTS (SELECT 1 FROM ` + said + ` kept WHERE kept.id = $2 AND kept.other = moved.other)
			ORDER BY moved.other, moved.updated_at DESC`,
	} {
		if _, err := tx.Exec(ctx, sql, fromID, toID); err != nil {
			return fmt.Errorf("moving the match decisions of %s to %s: %w", fromID, toID, err)
		}
	}
	return nil
}

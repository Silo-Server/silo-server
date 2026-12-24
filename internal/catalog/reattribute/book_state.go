package reattribute

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// What a person keeps about a book is stored on the book, never on one of its
// editions: favorites, watchlist, ratings, Not Interested, and membership of
// Silo's own collections, a person's and the server's. New rows land there by a
// database trigger (lock_book_state in the migration that made
// book_state_moves). The functions here move the rows that exist when a link
// or a book changes, in the transaction that changes it, with the rows of the
// books and editions locked.
//
// Each also notes the move in book_state_moves. A user store in files
// (userdb.backend=sqlite) cannot take part in the transaction. It reads the
// moves it has not applied yet from there; see internal/userdb/books.go.

// MoveEditionsToBooks moves the state of each edition in from to its book, at
// the same place in to, after they were linked. (An edition that merges into
// one without a book passes that one instead.) When several editions, or an
// edition and the book, have the same kind of state, one stays: the newest
// rating, and of the others the earliest date and the first place in a list.
// Audiobookshelf's collections keep their editions.
func MoveEditionsToBooks(ctx context.Context, tx pgx.Tx, from, to []string) error {
	if len(from) == 0 {
		return nil
	}
	// Only the file store needs links: everything else finds the book of an
	// edition in book_editions.
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_state_moves (from_id, to_id)
		SELECT m.from_id, m.to_id FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS m(from_id, to_id, place)
		WHERE EXISTS (SELECT 1 FROM server_settings WHERE key = 'userdb.backend' AND value = 'sqlite')
		ORDER BY m.place`, from, to); err != nil {
		return fmt.Errorf("reattribute: noting the books of editions: %w", err)
	}
	// Most editions are linked before anyone touched them.
	var found bool
	if err := tx.QueryRow(ctx, hasBookStateSQL, from).Scan(&found); err != nil {
		return fmt.Errorf("reattribute: looking for state on editions: %w", err)
	}
	if !found {
		return nil
	}
	return moveBookState(ctx, tx, from, to, true)
}

// MoveRenamedBook prepares a book for its new ID, before
// catalog.RenameContentIDsTx gives it that. State that an earlier book left on
// the ID is merged by the rules of MoveEditionsToBooks; the rename alone would
// drop one of two rows.
func MoveRenamedBook(ctx context.Context, tx pgx.Tx, from, to string) error {
	// A server collection's rows follow the item by foreign key, and none can
	// be left on an ID that is free.
	if err := moveBookState(ctx, tx, []string{from}, []string{to}, false); err != nil {
		return err
	}
	if err := NoteBookMove(ctx, tx, from, to); err != nil {
		return err
	}
	return NoteBookCreated(ctx, tx, to)
}

// NoteBookMove records that the state of the book from is on the book to now,
// after a merge or a rename moved it.
func NoteBookMove(ctx context.Context, tx pgx.Tx, from, to string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO book_state_moves (from_id, to_id) VALUES ($1, $2)`, from, to); err != nil {
		return fmt.Errorf("reattribute: noting the move of book %s to %s: %w", from, to, err)
	}
	return nil
}

// NoteBookCreated ends the address an earlier book left on an ID that a book
// has again, so that its state is not sent after the earlier one's.
func NoteBookCreated(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_state_moves (from_id, to_id)
		SELECT $1, $1 WHERE EXISTS (SELECT 1 FROM book_state_moves WHERE from_id = $1)`, id); err != nil {
		return fmt.Errorf("reattribute: noting that book %s is in use again: %w", id, err)
	}
	return nil
}

// nativeCollectionsOnly leaves out the rows of Audiobookshelf's collections
// and playlists. One without a collection row counts as Silo's.
const nativeCollectionsOnly = ` AND NOT EXISTS (
	SELECT 1 FROM user_personal_collections c
	WHERE c.user_id = t.user_id AND c.id = t.collection_id AND NOT c.native)`

// hasBookStateSQL reports whether any item in $1 has state that belongs on a
// book. Rows of Audiobookshelf's collections count too, which only costs a
// look that finds nothing to move.
var hasBookStateSQL = func() string {
	var tables []string
	for _, t := range intentTables {
		if t.aboutBook {
			tables = append(tables, "EXISTS (SELECT 1 FROM "+t.table+" WHERE "+t.idColumn+" = ANY($1::text[]))")
		}
	}
	return "SELECT " + strings.Join(tables, " OR ")
}()

// moveBookState moves the rows in one round trip, those of server collections
// only when asked to.
func moveBookState(ctx context.Context, tx pgx.Tx, from, to []string, serverCollections bool) error {
	var batch pgx.Batch
	for _, t := range intentTables {
		if !t.aboutBook || t.table == serverCollectionItems && !serverCollections {
			continue
		}
		extra := ""
		if t.table == personalCollectionItems {
			extra = nativeCollectionsOnly
		}
		for _, sql := range t.moveSQL(extra) {
			batch.Queue(sql, from, to)
		}
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return fmt.Errorf("reattribute: moving state to books: %w", err)
	}
	return nil
}

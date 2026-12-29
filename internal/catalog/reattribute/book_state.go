package reattribute

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// What a person keeps about a book is stored on the book, never on one of its
// editions: favorites, watchlist, ratings, Not Interested, and membership of
// Silo's own collections, a person's and the server's. New rows land there by a
// database trigger (lock_book_states in the migration that made
// book_state_moves). The functions here move the rows that exist when a link
// or a book changes, in the transaction that changes it, with the rows of the
// books and editions locked.
//
// Each also notes the move in book_state_moves, where a writer that still names
// an old ID finds the new one. A user store in files (userdb.backend=sqlite)
// cannot take part in the transaction. It reads the moves it has not applied yet
// from there; see internal/userdb/books.go.
//
// Movies and series merge by the rules in reattribute.go.

// LockBookState locks the books and editions among ids until tx ends, and
// returns the item that keeps the state of each ID that is not its own. A
// writer of more than one favorite, rating, list or collection entry calls it
// once for all of them before it writes the first, and before it locks any
// entry: editions come before books, each in ID order, and entries after both.
// Statements that follow in tx see every link made before.
func LockBookState(ctx context.Context, tx pgx.Tx, ids []string) (state userstore.BookState, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var batch pgx.Batch
	QueueLockBookState(&batch, ids, &state)
	return state, tx.SendBatch(ctx, &batch).Close()
}

// QueueLockBookState is LockBookState for a caller that sends other statements
// along. Closing the batch's results without an error sets state.
func QueueLockBookState(batch *pgx.Batch, ids []string, state *userstore.BookState) {
	batch.Queue(`SELECT id, state_id FROM lock_book_states($1)`, ids).Query(func(rows pgx.Rows) error {
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ID, StateID string }])
		if err != nil {
			return fmt.Errorf("locking the books of items: %w", err)
		}
		*state = userstore.BookState{}
		for _, row := range found {
			(*state)[row.ID] = row.StateID
		}
		return nil
	})
}

// StateBatcher sends a batch of statements: a connection pool or transaction.
type StateBatcher interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// ExecOnState runs a statement that finds a row by an item ID, which it takes as
// its last parameter and compares through LockedStateSQL. The book is locked and
// found, and the row written, once and together. The two statements go out in one
// round trip, so an item that is not a book costs none extra.
func ExecOnState(ctx context.Context, db StateBatcher, sql string, args ...any) (tag pgconn.CommandTag, err error) {
	var batch pgx.Batch
	batch.Queue(`SELECT public.lock_book_state($1)`, args[len(args)-1])
	batch.Queue(sql, args...).Exec(func(t pgconn.CommandTag) error {
		tag = t
		return nil
	})
	// Statements sent together without BEGIN are one transaction, so the second
	// runs under the first one's lock, and reads a snapshot taken after it.
	err = db.SendBatch(ctx, &batch).Close()
	return tag, err
}

// LockedStateSQL is the item that keeps the state of the item in parameter p, in
// a statement that ExecOnState runs.
func LockedStateSQL(p string) string { return "(SELECT public.lock_book_state(" + p + "))" }

// MoveEditionsToBooks moves the state of each edition in from to its book, at
// the same place in to, after they were linked. When several editions, or an
// edition and the book, have the same kind of state, one stays: the newest
// rating, and of the others the earliest date and the first place in a list.
// Audiobookshelf's collections keep their editions. A book without custom
// badges takes those of the first edition that has some.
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
	return moveEditionState(ctx, tx, from, to)
}

// MoveMergedEdition moves the state of an audiobook or ebook that merges into
// another one, with the item from still in the catalog. book is the book of to,
// "" when it has none yet; then the state waits on to. The rows of from can be
// written until the merge commits, so its new address is always noted.
func MoveMergedEdition(ctx context.Context, tx pgx.Tx, from, to, book string) error {
	if book == "" {
		if err := NoteBookMove(ctx, tx, from, to); err != nil {
			return err
		}
		return moveEditionState(ctx, tx, []string{from}, []string{to})
	}
	if err := NoteBookMove(ctx, tx, from, book); err != nil {
		return err
	}
	// Where to got its book from this merge, it can have state of its own.
	if err := MoveEditionsToBooks(ctx, tx, []string{to}, []string{book}); err != nil {
		return err
	}
	return moveEditionState(ctx, tx, []string{from}, []string{book})
}

// MergeBooks moves the state of the book from onto the book to, before from is
// deleted.
func MergeBooks(ctx context.Context, tx pgx.Tx, from, to string) error {
	if err := moveBookState(ctx, tx, []string{from}, []string{to}, true); err != nil {
		return err
	}
	// What is left is not about books alone, such as custom badges.
	if _, err := Run(ctx, tx, Options{FromContentID: from, ToContentID: to, WholeItem: true}); err != nil {
		return fmt.Errorf("moving user state from book %s to %s: %w", from, to, err)
	}
	return NoteBookMove(ctx, tx, from, to)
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

// NoteBookMove records that the state of the item from is on the item to now,
// after a merge or a rename moved it.
func NoteBookMove(ctx context.Context, tx pgx.Tx, from, to string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO book_state_moves (from_id, to_id) VALUES ($1, $2)`, from, to); err != nil {
		return fmt.Errorf("reattribute: noting the move of book %s to %s: %w", from, to, err)
	}
	return nil
}

// NoteBookCreated ends the address an earlier book left on each of ids that a book
// has again, so that its state is not sent after the earlier one's.
func NoteBookCreated(ctx context.Context, tx pgx.Tx, ids ...string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_state_moves (from_id, to_id)
		SELECT used.id, used.id FROM unnest($1::text[]) AS used(id) WHERE EXISTS (SELECT 1 FROM book_state_moves m WHERE m.from_id = used.id)`, ids); err != nil {
		return fmt.Errorf("reattribute: noting that books %q are in use again: %w", ids, err)
	}
	return nil
}

// bookStateTable is a table with what people or admins say about a title as a
// whole, one row for each keyCols and media_item_id.
type bookStateTable struct {
	name    string
	keyCols []string
	// newestBy is the time column by which the newest row stays when a book gets
	// more than one for the same key. Without it, the row the book has stays.
	newestBy string
	// least are the columns of which the row that stays takes the smallest
	// value of any: the earliest date, the first place in a list.
	least []string
	// condition on a row, with its alias t.
	condition string
}

const serverCollectionItems = "library_collection_items"

var bookStateTables = []bookStateTable{
	{name: "user_favorites", keyCols: []string{colUserID, colProfileID}, least: []string{"added_at"}},
	{name: "user_watchlist", keyCols: []string{colUserID, colProfileID}, least: []string{"added_at", "sort_index"}},
	{name: "user_ratings", keyCols: []string{colUserID, colProfileID}, newestBy: "rated_at"},
	{name: "user_not_interested", keyCols: []string{colUserID, colProfileID}, least: []string{"added_at"}},
	// Not the rows of Audiobookshelf's collections and playlists. One without a
	// collection row counts as Silo's.
	{name: "user_personal_collection_items", keyCols: []string{colUserID, "collection_id", "sub_item_id"}, least: []string{"position", "added_at"}, condition: ` AND NOT EXISTS (
		SELECT 1 FROM user_personal_collections c
		WHERE c.user_id = t.user_id AND c.id = t.collection_id AND NOT c.native)`},
	{name: serverCollectionItems, keyCols: []string{"collection_id"}, least: []string{"position", "source_rank", "created_at"}},
}

// hasEditionStateSQL reports whether any item in $1 has state that belongs on a
// book. Rows of Audiobookshelf's collections count too, which only costs a
// look that finds nothing to move.
var hasEditionStateSQL = func() string {
	conditions := []string{"EXISTS (SELECT 1 FROM custom_overlay_items WHERE content_id = ANY($1::text[]))"}
	for _, t := range bookStateTables {
		conditions = append(conditions, "EXISTS (SELECT 1 FROM "+t.name+" WHERE media_item_id = ANY($1::text[]))")
	}
	return "SELECT " + strings.Join(conditions, " OR ")
}()

// moveEditionState moves the rows and badges of editions onto their books.
func moveEditionState(ctx context.Context, tx pgx.Tx, from, to []string) error {
	// Most editions are linked before anyone touched them.
	var found bool
	if err := tx.QueryRow(ctx, hasEditionStateSQL, from).Scan(&found); err != nil {
		return fmt.Errorf("reattribute: looking for state on editions: %w", err)
	}
	if !found {
		return nil
	}
	if err := moveBookState(ctx, tx, from, to, true); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE custom_overlay_items o SET content_id = taken.to_id
		FROM (
			SELECT DISTINCT ON (p.to_id) p.from_id, p.to_id
			FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS p(from_id, to_id, place)
			WHERE EXISTS (SELECT 1 FROM custom_overlay_items e WHERE e.content_id = p.from_id)
			  AND NOT EXISTS (SELECT 1 FROM custom_overlay_items b WHERE b.content_id = p.to_id)
			ORDER BY p.to_id, p.place
		) taken
		WHERE o.content_id = taken.from_id`, from, to); err != nil {
		return fmt.Errorf("reattribute: moving badges to books: %w", err)
	}
	return nil
}

// moveBookState moves the rows of the state tables in one round trip, those of
// server collections only when asked to. Several sources may name one
// destination.
func moveBookState(ctx context.Context, tx pgx.Tx, from, to []string, serverCollections bool) error {
	var batch pgx.Batch
	for _, t := range bookStateTables {
		if t.name == serverCollectionItems && !serverCollections {
			continue
		}
		for _, sql := range t.moveSQL() {
			batch.Queue(sql, from, to)
		}
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return fmt.Errorf("reattribute: moving state to books: %w", err)
	}
	return nil
}

// moveSQL returns the statements that move the table's rows, for source IDs $1
// and the destination of each at the same place in $2. The last one moves them;
// those before it settle the rows that would share a key.
func (t bookStateTable) moveSQL() []string {
	keys, sameRow := "", "w.media_item_id = r.item"
	for _, col := range t.keyCols {
		keys += ", t." + col
		sameRow += " AND w." + col + " = r." + col
	}
	// Ranks the rows that will share a key, the one that stays first. The last
	// sort columns only make the choice the same in every statement.
	order := slices.Concat([]string{"t.media_item_id = dest.item DESC"}, qualified(t.least), []string{"t.media_item_id"})
	if t.newestBy != "" {
		order = slices.Insert(order, 0, "t."+t.newestBy+" DESC")
	}
	least, set, differs := "", make([]string, len(t.least)), make([]string, len(t.least))
	for i, col := range t.least {
		least += fmt.Sprintf(", min(t.%[1]s) OVER same AS %[1]s", col)
		set[i] = fmt.Sprintf("%[1]s = r.%[1]s", col)
		differs[i] = fmt.Sprintf("w.%[1]s IS DISTINCT FROM r.%[1]s", col)
	}
	ranked := `(
		SELECT t.media_item_id AS item` + keys + least + `,
		       row_number() OVER (PARTITION BY dest.item` + keys + ` ORDER BY ` + strings.Join(order, ", ") + `) AS place
		FROM ` + t.name + ` t
		LEFT JOIN unnest($1::text[], $2::text[]) AS p(from_id, to_id) ON p.from_id = t.media_item_id
		CROSS JOIN LATERAL (SELECT COALESCE(p.to_id, t.media_item_id) AS item) dest
		WHERE t.media_item_id = ANY($1::text[] || $2::text[])` + t.condition + `
		WINDOW same AS (PARTITION BY dest.item` + keys + `)
	) r`
	var steps []string
	if len(t.least) > 0 {
		steps = append(steps, `UPDATE `+t.name+` w SET `+strings.Join(set, ", ")+` FROM `+ranked+`
			WHERE r.place = 1 AND `+sameRow+` AND (`+strings.Join(differs, " OR ")+`)`)
	}
	return append(steps,
		`DELETE FROM `+t.name+` w USING `+ranked+` WHERE r.place > 1 AND `+sameRow,
		`UPDATE `+t.name+` t SET media_item_id = p.to_id
			FROM unnest($1::text[], $2::text[]) AS p(from_id, to_id)
			WHERE t.media_item_id = p.from_id`+t.condition)
}

func qualified(cols []string) []string {
	out := make([]string, len(cols))
	for i, col := range cols {
		out[i] = "t." + col
	}
	return out
}

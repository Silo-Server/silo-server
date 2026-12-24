package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Favorites, the watchlist, Not Interested and the members of Silo's
// collections are kept on the book, whichever edition a caller names. Progress
// and history are not: they belong to the edition. This is how the store gets
// from one to the other:
//
//   - A read maps the ID in its own SQL (stateOfSQL, booksOfSQL) and answers for
//     the ID it was asked about.
//   - An insert needs nothing. A trigger on each table maps the row and waits
//     for a link in progress (keep_state_on_book).
//   - A write that finds its rows by ID locks the book first, in the same
//     transaction. Without the lock it could look for a row on the edition while
//     a link moves that row to the book, and find neither.
//   - A write of several entries locks all their books first, in one call, so it
//     cannot deadlock with an item merge.
//
// See docs/architecture/book-works.md, "What a person keeps".

// stateOfSQL is the item that keeps the state of the item in parameter p. It is
// catalog.BookIDSQL, spelled out because the tests of that package use this one.
func stateOfSQL(p string) string {
	return "COALESCE((SELECT be.work_content_id FROM public.book_editions be WHERE be.edition_content_id = " + p + "::text), " + p + "::text)"
}

// booksOfSQL is a query of (id, state_id) for the IDs in the text[] parameter p
// that are editions, with their books. stateOfSQL would run a lookup of its own
// for each ID, which a page of movies pays for too; this is one index scan.
// It is catalog.BooksOfEditionsSQL.
func booksOfSQL(p string) string {
	return "SELECT be.edition_content_id AS id, be.work_content_id AS state_id FROM public.book_editions be WHERE be.edition_content_id = ANY(" + p + "::text[])"
}

// stateRow is an item and the one that keeps its state.
type stateRow struct{ ID, StateID string }

// listedSQL is the condition on a list's rows that the profile ($1 user, $2
// profile) keeps them, and that they are about one of the IDs in parameter p or
// a book in the CTE books. One statement shape for every batch size, as
// ListProgressByMediaItems.
func listedSQL(p string) string {
	return `user_id = $1 AND profile_id = $2 AND media_item_id = ANY(` + p + `::text[] || ARRAY(SELECT state_id FROM books))`
}

// listedItems reports which of ids the profile has in a list. An edition is
// listed when its book is.
func (s *PostgresUserStore) listedItems(ctx context.Context, table, profileID string, ids []string) (map[string]bool, error) {
	listed := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return listed, nil
	}
	rows, err := s.pool.Query(ctx, `
		WITH books AS MATERIALIZED (`+booksOfSQL("$3")+`)
		SELECT '' AS id, media_item_id AS state_id FROM `+table+` WHERE `+listedSQL("$3")+`
		UNION ALL
		SELECT id, state_id FROM books`, s.userID, profileID, ids)
	if err != nil {
		return nil, fmt.Errorf("listing items in %s: %w", table, err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stateRow])
	if err != nil {
		return nil, fmt.Errorf("listing items in %s: %w", table, err)
	}
	stored, books := make(map[string]bool), userstore.BookState{}
	for _, row := range found {
		if row.ID == "" {
			stored[row.StateID] = true
		} else {
			books[row.ID] = row.StateID
		}
	}
	for _, id := range ids {
		if stored[books.Of(id)] {
			listed[id] = true
		}
	}
	return listed, nil
}

const lockOneBookStateSQL = `SELECT public.lock_book_state($1)`

// execOnState runs a statement that finds its row by mediaItemID, which it
// takes as its last parameter and compares through lockedStateSQL. The two
// statements go out together, so an item that is not a book costs no extra round
// trip.
func (s *PostgresUserStore) execOnState(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	var batch pgx.Batch
	var tag pgconn.CommandTag
	batch.Queue(lockOneBookStateSQL, args[len(args)-1])
	batch.Queue(sql, args...).Exec(func(t pgconn.CommandTag) error {
		tag = t
		return nil
	})
	// Statements sent together without BEGIN are one transaction, so the second
	// runs under the first one's lock, and reads a snapshot taken after it.
	err := s.pool.SendBatch(ctx, &batch).Close()
	return tag, err
}

// lockedStateSQL is stateOfSQL for a statement that execOnState runs. It also
// follows an ID that a book no longer has.
func lockedStateSQL(p string) string { return "(SELECT public.lock_book_state(" + p + "))" }

// lockListBatch takes the locks of a batch on one of the profile's lists: the
// list's own, which keeps two batches with inverse changes apart, and those of
// the books. It returns the item that keeps the state of each of ids.
func (s *PostgresUserStore) lockListBatch(ctx context.Context, tx pgx.Tx, list, profileID string, ids []string) (state userstore.BookState, err error) {
	var batch pgx.Batch
	batch.Queue(`SELECT pg_advisory_xact_lock($1::integer, hashtext($2 || $3))`, s.userID, "personal-list-"+list+":", profileID)
	reattribute.QueueLockBookState(&batch, ids, &state)
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return nil, fmt.Errorf("lock %s batch: %w", list, err)
	}
	return state, nil
}

// isNativeCollectionSQL holds unless the collection is one of Audiobookshelf's
// collections or playlists, whose members are the editions its clients know.
// user and id are the parameters of the account and the collection.
func isNativeCollectionSQL(user, id string) string {
	return `NOT EXISTS (SELECT 1 FROM user_personal_collections c WHERE c.user_id = ` + user + ` AND c.id = ` + id + ` AND NOT c.native)`
}

// lockCollectionMembers is reattribute.LockBookState for IDs about to be written
// to a collection. It maps nothing for one of Audiobookshelf's. Call it before
// locking the collection's row: a link holds a book while it changes the
// collections that have it.
func (s *PostgresUserStore) lockCollectionMembers(ctx context.Context, tx pgx.Tx, collectionID string, ids []string) (userstore.BookState, error) {
	state, err := reattribute.LockBookState(ctx, tx, ids)
	if err != nil || len(state) == 0 {
		return state, err
	}
	var native bool
	if err := tx.QueryRow(ctx, `SELECT `+isNativeCollectionSQL("$1", "$2"), s.userID, collectionID).Scan(&native); err != nil {
		return nil, fmt.Errorf("reading the kind of collection %s: %w", collectionID, err)
	}
	if !native {
		return nil, nil
	}
	return state, nil
}

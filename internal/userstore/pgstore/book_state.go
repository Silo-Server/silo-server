package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Favorites, the watchlist, Not Interested and the members of Silo's
// collections are kept on the book, whichever edition a caller names. Progress
// and history are not: they belong to the edition. This is how the store gets
// from one to the other:
//
//   - A read maps the ID in its own SQL (stateOfSQL, wantedStateSQL) and
//     answers for the ID it was asked about.
//   - An insert needs nothing. A trigger on each table maps the row and waits
//     for a link in progress (keep_state_on_book).
//   - A write that finds its rows by ID runs after lockBookState, in the same
//     transaction. Without the lock it could look for a row on the edition while
//     a link moves that row to the book, and find neither.
//
// See docs/architecture/book-works.md, "What a person keeps".

// stateOfSQL is the item that keeps the state of the item in parameter p.
func stateOfSQL(p string) string {
	return "COALESCE((SELECT be.work_content_id FROM public.book_editions be WHERE be.edition_content_id = " + p + "::text), " + p + "::text)"
}

// wantedStateSQL is a FROM item that pairs each ID of the text[] parameter p
// (want.id) with the item that keeps its state (want.state_id).
func wantedStateSQL(p string) string {
	return "(SELECT u.id, COALESCE((SELECT be.work_content_id FROM public.book_editions be WHERE be.edition_content_id = u.id), u.id) AS state_id FROM unnest(" + p + "::text[]) AS u(id)) want"
}

// listedSQL holds for a want row whose state the profile ($1 user, $2 profile)
// has in table. OFFSET 0 keeps it one index probe for each ID, however many rows
// the profile has there.
func listedSQL(table string) string {
	return `EXISTS (SELECT 1 FROM ` + table + ` l
		WHERE l.user_id = $1 AND l.profile_id = $2 AND l.media_item_id = want.state_id OFFSET 0)`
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

// lockBookState locks the books and editions in ids until tx ends and returns
// the item that keeps the state of each ID that is not its own. Statements that
// follow in tx see what was linked before. It locks in ID order, as every
// writer of several items does.
func lockBookState(ctx context.Context, tx pgx.Tx, ids []string) (bookState, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, state_id FROM (
			SELECT u.id, public.lock_book_state(u.id) AS state_id
			FROM (SELECT DISTINCT id FROM unnest($1::text[]) AS ids(id) ORDER BY id) u
		) locked WHERE state_id <> id`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding the books of items: %w", err)
	}
	moved := bookState{}
	var id, stateID string
	if _, err := pgx.ForEachRow(rows, []any{&id, &stateID}, func() error {
		moved[id] = stateID
		return nil
	}); err != nil {
		return nil, fmt.Errorf("finding the books of items: %w", err)
	}
	return moved, nil
}

// bookState maps the IDs whose state another item keeps to that item.
type bookState map[string]string

func (b bookState) of(id string) string {
	if stateID, ok := b[id]; ok {
		return stateID
	}
	return id
}

// all maps ids and drops repeats, keeping the first of each: two editions of
// one book are one entry.
func (b bookState) all(ids []string) []string {
	if len(b) == 0 {
		return ids
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = b.of(id)
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// named returns the IDs of requested whose state is on one of the items in
// changed, so a caller hears about the IDs it used.
func (b bookState) named(requested, changed []string) []string {
	if len(b) == 0 {
		return changed
	}
	in := make(map[string]struct{}, len(changed))
	for _, id := range changed {
		in[id] = struct{}{}
	}
	var out []string
	for _, id := range requested {
		if _, ok := in[b.of(id)]; ok {
			out = append(out, id)
		}
	}
	return out
}

// isNativeCollectionSQL holds unless the collection is one of Audiobookshelf's
// collections or playlists, whose members are the editions its clients know.
// user and id are the parameters of the account and the collection.
func isNativeCollectionSQL(user, id string) string {
	return `NOT EXISTS (SELECT 1 FROM user_personal_collections c WHERE c.user_id = ` + user + ` AND c.id = ` + id + ` AND NOT c.native)`
}

// lockCollectionMembers is lockBookState for IDs about to be written to a
// collection. It maps nothing for one of Audiobookshelf's. Call it before
// locking the collection's row: a link holds a book while it changes the
// collections that have it.
func (s *PostgresUserStore) lockCollectionMembers(ctx context.Context, tx pgx.Tx, collectionID string, ids []string) (bookState, error) {
	state, err := lockBookState(ctx, tx, ids)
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

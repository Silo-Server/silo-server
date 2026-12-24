package userdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// BookMoves answers from PostgreSQL which item keeps a profile's favorite,
// watchlist entry, Not Interested mark and collection membership: a book, not
// its editions. bookworks.Service implements it.
type BookMoves interface {
	// StateItems returns the item that keeps the state of each of ids that is
	// not its own, and the number of the last move before that answer.
	StateItems(ctx context.Context, ids []string) (map[string]string, int64, error)
	// StateMoves returns where the state on each of ids went with the moves
	// after the given one, and the number of the last move.
	StateMoves(ctx context.Context, ids []string, after int64) (map[string]string, int64, error)
}

// When a book is linked, renamed or merged, PostgreSQL moves the state it holds
// in the same transaction. This account's lists are in its own file, so that
// transaction notes the move instead, and the file applies it before the next
// read or write of a list (syncBooks). The file remembers the last move it
// applied, book_state_cursor, and advances it in the transaction that applies
// the moves. A crash in between leaves both undone, a second server finds the
// cursor advanced, and a failure is tried again with the next use.
//
// A write names its item by an ID that PostgreSQL resolved a moment ago. It
// checks the cursor in its own transaction: when it still matches that answer,
// a move made since is not applied yet and will take the write along.
// Otherwise the write starts over.

// errBooksMoved means the file applied moves after the IDs were resolved.
var errBooksMoved = errors.New("books moved during a write")

// bookSyncAttempts bounds how often a call starts over because books moved.
const bookSyncAttempts = 10

// WithBooks makes the stores keep lists on books, as moves tells them. Without
// it they store the IDs they are given.
func (p *SQLiteProvider) WithBooks(moves BookMoves) *SQLiteProvider {
	p.books = moves
	return p
}

// syncBooks applies the moves this file has not seen, and returns the item that
// keeps the state of each of ids, with the cursor for which that holds.
func (s *SQLiteUserStore) syncBooks(ctx context.Context, ids ...string) (userstore.BookState, int64, error) {
	if s.books == nil {
		return nil, 0, nil
	}
	for range bookSyncAttempts {
		state, last, err := s.books.StateItems(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
		cursor, err := bookStateCursor(ctx, s.db)
		if err != nil {
			return nil, 0, err
		}
		if cursor == last {
			return state, cursor, nil
		}
		if err := s.applyBookMoves(ctx, cursor); err != nil && !errors.Is(err, errBooksMoved) {
			return nil, 0, err
		}
	}
	return nil, 0, errBooksMoved
}

// writeOnBooks runs a write to the lists in one transaction, with the item that
// keeps the state of each of ids. It runs write again when books moved
// meanwhile, so write must set its results anew each time.
func (s *SQLiteUserStore) writeOnBooks(ctx context.Context, ids []string, write func(preferenceSettingsExecutor, userstore.BookState) error) error {
	var err error
	for range bookSyncAttempts {
		var state userstore.BookState
		var cursor int64
		if state, cursor, err = s.syncBooks(ctx, ids...); err != nil {
			return err
		}
		err = s.withImmediateSettingsTransaction(ctx, func(tx preferenceSettingsExecutor) error {
			if err := s.checkBookStateCursor(ctx, tx, cursor); err != nil {
				return err
			}
			return write(tx, state)
		})
		if !errors.Is(err, errBooksMoved) {
			return err
		}
	}
	return err
}

// changeOnBook is writeOnBooks for one item and a write that reports whether it
// changed a row.
func (s *SQLiteUserStore) changeOnBook(ctx context.Context, id string, write func(tx preferenceSettingsExecutor, stateID string) (bool, error)) (changed bool, err error) {
	err = s.writeOnBooks(ctx, []string{id}, func(tx preferenceSettingsExecutor, state userstore.BookState) error {
		var err error
		changed, err = write(tx, state.Of(id))
		return err
	})
	return changed, err
}

// listedOnBooks answers for ids which of them a list has, where read answers
// that for the items that keep their state.
func (s *SQLiteUserStore) listedOnBooks(ctx context.Context, ids []string, read func(stateIDs []string) (map[string]bool, error)) (map[string]bool, error) {
	state, _, err := s.syncBooks(ctx, ids...)
	if err != nil {
		return nil, err
	}
	found, err := read(state.All(ids))
	if err != nil || len(state) == 0 {
		return found, err
	}
	listed := make(map[string]bool, len(found))
	for _, id := range ids {
		if found[state.Of(id)] {
			listed[id] = true
		}
	}
	return listed, nil
}

// updateListBatch adds and removes items of one profile's list in one
// transaction and returns the IDs it was given that changed. insert takes the
// profile, the item and the time, and remove the profile and the item.
func (s *SQLiteUserStore) updateListBatch(ctx context.Context, profileID string, addIDs, removeIDs []string, addedAt time.Time, insert, remove string) (added, removed []string, err error) {
	addIDs, removeIDs = compactText(addIDs), compactText(removeIDs)
	if len(addIDs) == 0 && len(removeIDs) == 0 {
		return nil, nil, nil
	}
	if addedAt.IsZero() {
		addedAt = time.Now()
	}
	at := addedAt.UTC().Format(time.RFC3339)
	err = s.writeOnBooks(ctx, slices.Concat(addIDs, removeIDs), func(tx preferenceSettingsExecutor, state userstore.BookState) error {
		// change runs sql for each item and returns the IDs of ids it changed.
		change := func(ids []string, sql string, args ...any) ([]string, error) {
			var changed []string
			for _, id := range state.All(ids) {
				result, err := tx.ExecContext(ctx, sql, append([]any{profileID, id}, args...)...)
				if err != nil {
					return nil, fmt.Errorf("updating %s in a list: %w", id, err)
				}
				if n, _ := result.RowsAffected(); n > 0 {
					changed = append(changed, id)
				}
			}
			return state.Named(ids, changed), nil
		}
		var err error
		if added, err = change(addIDs, insert, at); err != nil {
			return err
		}
		removed, err = change(removeIDs, remove)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return added, removed, nil
}

func bookStateCursor(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int64, error) {
	var cursor int64
	if err := q.QueryRowContext(ctx, `SELECT last_move FROM book_state_cursor WHERE singleton = 1`).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("reading the last applied book move: %w", err)
	}
	return cursor, nil
}

func (s *SQLiteUserStore) checkBookStateCursor(ctx context.Context, tx preferenceSettingsExecutor, want int64) error {
	if s.books == nil {
		return nil
	}
	cursor, err := bookStateCursor(ctx, tx)
	if err == nil && cursor != want {
		return errBooksMoved
	}
	return err
}

// bookStateTable is a table with one row for each item in a list. least are the
// columns of which one row keeps the smaller value when two become one: the
// earliest date and the first place, as in PostgreSQL.
type bookStateTable struct {
	name, owner, columns string
	least                []string
}

var bookStateTables = []bookStateTable{
	{"favorites", "profile_id", "added_at", []string{"added_at"}},
	{"watchlist", "profile_id", "added_at, sort_index, entry_version", []string{"added_at", "sort_index"}},
	{"not_interested", "profile_id", "added_at", []string{"added_at"}},
	{"personal_collection_items", "collection_id", "position, added_at", []string{"position", "added_at"}},
}

// movingMark starts the ID of a row on its way. No content ID has a space.
const movingMark = " "

// move rewrites the table's rows for every ID in moved, a JSON object of old ID
// to new. An ID can be both: one book gave it up and another has it now. So the
// rows first leave all old IDs together, and only then arrive at the new ones,
// where they join what is there.
func (t bookStateTable) move(ctx context.Context, tx preferenceSettingsExecutor, moved string) error {
	set := make([]string, len(t.least))
	for i, col := range t.least {
		set[i] = fmt.Sprintf("%[1]s = CASE WHEN excluded.%[1]s < %[2]s.%[1]s OR %[2]s.%[1]s IS NULL THEN excluded.%[1]s ELSE %[2]s.%[1]s END", col, t.name)
	}
	// insert copies rows under another ID and joins those that then share a key.
	insert := func(item, from string) string {
		return `INSERT INTO ` + t.name + ` (` + t.owner + `, media_item_id, ` + t.columns + `)
			SELECT ` + t.owner + `, ` + item + `, ` + t.columns + ` FROM ` + t.name + ` ` + from + `
			ON CONFLICT (` + t.owner + `, media_item_id) DO UPDATE SET ` + strings.Join(set, ", ")
	}
	const onTheWay = `WHERE media_item_id >= '` + movingMark + `' AND media_item_id < '!'`
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{insert(`'`+movingMark+`' || m.value`, `JOIN json_each(?) m ON m.key = media_item_id WHERE true`), []any{moved}},
		{`DELETE FROM ` + t.name + ` WHERE media_item_id IN (SELECT key FROM json_each(?))`, []any{moved}},
		{insert(`substr(media_item_id, 2)`, onTheWay), nil},
		{`DELETE FROM ` + t.name + ` ` + onTheWay, nil},
	} {
		if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
			return fmt.Errorf("moving %s to their books: %w", t.name, err)
		}
	}
	return nil
}

// applyBookMoves applies the moves after cursor to every list in the file and
// advances the cursor, in one transaction. It returns errBooksMoved when
// another call did so first.
func (s *SQLiteUserStore) applyBookMoves(ctx context.Context, cursor int64) error {
	ids, err := listedItems(ctx, s.db)
	if err != nil {
		return err
	}
	moved, last, err := s.books.StateMoves(ctx, ids, cursor)
	if err != nil {
		return err
	}
	return s.withImmediateSettingsTransaction(ctx, func(tx preferenceSettingsExecutor) error {
		if err := s.checkBookStateCursor(ctx, tx, cursor); err != nil {
			return err
		}
		// An item listed since then may have moved too, and moved does not say.
		now, err := listedItems(ctx, tx)
		if err != nil {
			return err
		}
		for _, id := range now {
			if _, known := slices.BinarySearch(ids, id); !known {
				return errBooksMoved
			}
		}
		if len(moved) > 0 {
			asJSON, err := json.Marshal(moved)
			if err != nil {
				return fmt.Errorf("encoding book moves: %w", err)
			}
			for _, table := range bookStateTables {
				if err := table.move(ctx, tx, string(asJSON)); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE book_state_cursor SET last_move = ? WHERE singleton = 1`, last); err != nil {
			return fmt.Errorf("noting the last applied book move: %w", err)
		}
		return nil
	})
}

// listedItems returns every item in a list of this file, in ID order.
func listedItems(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]string, error) {
	query := ""
	for i, table := range bookStateTables {
		if i > 0 {
			query += " UNION "
		}
		query += "SELECT media_item_id FROM " + table.name
	}
	rows, err := q.QueryContext(ctx, query+" ORDER BY 1")
	if err != nil {
		return nil, fmt.Errorf("listing items with book state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("listing items with book state: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

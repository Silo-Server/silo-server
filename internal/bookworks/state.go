package bookworks

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The user store in files (userdb.backend=sqlite) keeps favorites, the
// watchlist and collections where no transaction here can change them. It asks
// these two where the state of an item belongs. The answers come with the
// number of the last move in book_state_moves, so a file that has worked off
// the moves up to that one knows it agrees with the answer.

// stateItemsSQL pairs each ID of $1 whose state another item keeps with that
// item, item being the database's answer for u.id, and adds the number of the
// last move. It returns one row at least. All of it is one snapshot.
func stateItemsSQL(item string) string {
	return `
		SELECT last.id, COALESCE(kept.id, ''), COALESCE(kept.state_id, '')
		FROM (SELECT COALESCE(max(id), 0) AS id FROM book_state_moves) last
		LEFT JOIN (
			SELECT u.id, ` + item + ` AS state_id FROM (SELECT DISTINCT unnest($1::text[]) AS id) u
		) kept ON kept.state_id <> kept.id`
}

// StateItems returns the item that keeps the state of each of ids that is not
// its own, and the last move before this answer.
func (s *Service) StateItems(ctx context.Context, ids []string) (map[string]string, int64, error) {
	return readStateItems(ctx, s.pool, stateItemsSQL("public.book_state_item(u.id)"), ids)
}

// StateMoves returns where the state on each of held went with the moves made
// after the given one, leaving out those whose state stays. With it come what
// StateItems returns for ids, and the last move, for which both hold.
func (s *Service) StateMoves(ctx context.Context, held []string, after int64, ids []string) (moved, state map[string]string, last int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// A move can commit after one with a higher number. This waits for every
		// transaction that has noted one, so there is no gap below the last, and
		// keeps others from noting one between the two reads.
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
			return fmt.Errorf("limiting the wait for book moves: %w", err)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE book_state_moves IN SHARE MODE`); err != nil {
			return fmt.Errorf("waiting for book moves: %w", err)
		}
		if moved, last, err = readStateItems(ctx, tx, stateItemsSQL("public.book_state_item(u.id, $2)"), held, after); err != nil {
			return err
		}
		state, _, err = readStateItems(ctx, tx, stateItemsSQL("public.book_state_item(u.id)"), ids)
		return err
	})
	return moved, state, last, err
}

func readStateItems(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, sql string, ids []string, args ...any) (map[string]string, int64, error) {
	if ids == nil {
		ids = []string{}
	}
	rows, err := q.Query(ctx, sql, append([]any{ids}, args...)...)
	if err != nil {
		return nil, 0, fmt.Errorf("finding where book state is kept: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Last        int64
		ID, StateID string
	}])
	if err != nil {
		return nil, 0, fmt.Errorf("finding where book state is kept: %w", err)
	}
	var last int64
	items := make(map[string]string)
	for _, row := range found {
		last = row.Last
		if row.ID != "" {
			items[row.ID] = row.StateID
		}
	}
	return items, last, nil
}

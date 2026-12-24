package bookworks

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// The user store in files (userdb.backend=sqlite) keeps favorites, the
// watchlist and collections where no transaction here can change them. It asks
// these two where the state of an item belongs. The answers come with the
// number of the last move in book_state_moves, so a file that has worked off
// the moves up to that one knows it agrees with the answer.

// stateItemSQL returns a query of (id, state_id): for each row (id, item) of
// the query rows, the item that keeps the state of item now. An ID that left the
// catalog is followed to where its book went, and an edition to its book, as
// lock_book_state does for the tables of this database.
func stateItemSQL(rows string) string {
	return `
		WITH RECURSIVE hop AS (
			SELECT id, item, 0 AS hops FROM (` + rows + `) start
			UNION ALL
			SELECT hop.id, next.to_id, hop.hops + 1
			FROM hop CROSS JOIN LATERAL (
				SELECT m.to_id FROM book_state_moves m WHERE m.from_id = hop.item ORDER BY m.id DESC LIMIT 1
			) next
			WHERE hop.hops < 32 AND next.to_id <> hop.item
			  AND NOT EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = hop.item)
		), settled AS (
			SELECT DISTINCT ON (id) id, item FROM hop ORDER BY id, hops DESC
		)
		SELECT id, ` + catalog.BookIDSQL("settled.item") + ` AS state_id FROM settled`
}

// withLastMove adds the number of the last move to the rows of a (id, state_id)
// query whose IDs differ. It returns one row at least.
func withLastMove(query string) string {
	return `SELECT last.id, COALESCE(moved.id, ''), COALESCE(moved.state_id, '')
		FROM (SELECT COALESCE(max(id), 0) AS id FROM book_state_moves) last
		LEFT JOIN (SELECT * FROM (` + query + `) states WHERE state_id <> id) moved ON true`
}

var (
	stateItemsSQL = withLastMove(stateItemSQL(`SELECT DISTINCT u.id, u.id COLLATE "C" AS item FROM unnest($1::text[]) AS u(id)`))
	// Moves are followed in the order they were made, each from where the one
	// before it led. An ID that a new book took over later is left alone.
	stateMovesSQL = withLastMove(stateItemSQL(`
		WITH RECURSIVE step AS (
			SELECT DISTINCT u.id, u.id COLLATE "C" AS item, $2::bigint AS move FROM unnest($1::text[]) AS u(id)
			UNION ALL
			SELECT step.id, next.to_id, next.id
			FROM step CROSS JOIN LATERAL (
				SELECT m.id, m.to_id FROM book_state_moves m WHERE m.from_id = step.item AND m.id > step.move ORDER BY m.id LIMIT 1
			) next
		)
		SELECT DISTINCT ON (id) id, item FROM step ORDER BY id, move DESC`))
)

// StateItems returns the item that keeps the state of each of ids that is not
// its own, and the last move before this answer.
func (s *Service) StateItems(ctx context.Context, ids []string) (map[string]string, int64, error) {
	return readStateItems(ctx, s.pool, stateItemsSQL, ids)
}

// StateMoves returns where the state on each of ids went with the moves made
// after the given one, and the last move. IDs whose state stays are left out.
func (s *Service) StateMoves(ctx context.Context, ids []string, after int64) (moved map[string]string, last int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// A move can commit after one with a higher number. This waits for every
		// transaction that has noted one, so there is no gap below the last.
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
			return fmt.Errorf("limiting the wait for book moves: %w", err)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE book_state_moves IN SHARE MODE`); err != nil {
			return fmt.Errorf("waiting for book moves: %w", err)
		}
		moved, last, err = readStateItems(ctx, tx, stateMovesSQL, ids, after)
		return err
	})
	return moved, last, err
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

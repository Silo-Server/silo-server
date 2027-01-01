package watchlist

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/requests/titlelock"
)

// tmdbAliases returns every TMDB ID the titles hold, current and former.
func tmdbAliases(ctx context.Context, tx pgx.Tx, titleIDs ...int64) ([]int, error) {
	rows, err := tx.Query(ctx, `
		SELECT provider_id::int FROM watchlist_title_aliases
		WHERE title_id = ANY($1) AND provider = 'tmdb'`, titleIDs)
	if err != nil {
		return nil, fmt.Errorf("reading watchlist title tmdb ids: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("reading watchlist title tmdb ids: %w", err)
	}
	return ids, nil
}

// lockRequestIDs takes the request locks of every TMDB ID the titles hold and
// of the added ones, and returns the IDs it locked. It runs before the titles
// are locked, so the caller checks with holdsRequestIDs afterwards.
func lockRequestIDs(ctx context.Context, tx pgx.Tx, mediaType string, titleIDs []int64, added ...int) ([]int, error) {
	ids, err := tmdbAliases(ctx, tx, titleIDs...)
	if err != nil {
		return nil, err
	}
	ids = append(ids, added...)
	if err := titlelock.Lock(ctx, tx, mediaType, ids); err != nil {
		return nil, fmt.Errorf("locking requests of watchlist title: %w", err)
	}
	return ids, nil
}

// holdsRequestIDs reports whether held covers every TMDB ID the titles have
// now. With the title rows locked, that stays true until tx ends. When a title
// gained an ID before they were, the caller rolls back and starts over: taking
// the missing lock now would break the lock order.
func holdsRequestIDs(ctx context.Context, tx pgx.Tx, held []int, titleIDs ...int64) (bool, error) {
	current, err := tmdbAliases(ctx, tx, titleIDs...)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(current, func(id int) bool { return !slices.Contains(held, id) }), nil
}

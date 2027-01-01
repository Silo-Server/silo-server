// Package titlelock holds the advisory locks that order request creation and
// unfollows with each other and with changes to the TMDB IDs a title is known
// under. The requests and watchlist packages both take them and neither
// imports the other.
//
// Lock order: a transaction takes the title locks before any row lock and
// before the request quota lock, in one Lock call. A transaction waiting here
// then holds nothing another one could be waiting for.
package titlelock

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Lock takes the lock of every given TMDB ID until tx ends. IDs are locked in
// ascending order, so two transactions with overlapping IDs cannot deadlock.
func Lock(ctx context.Context, tx pgx.Tx, mediaType string, tmdbIDs []int) error {
	for _, id := range slices.Compact(slices.Sorted(slices.Values(tmdbIDs))) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(
			hashtextextended('request-title:' || $1::text || ':' || $2::int::text, 0))`, mediaType, id); err != nil {
			return fmt.Errorf("acquire request title lock: %w", err)
		}
	}
	return nil
}

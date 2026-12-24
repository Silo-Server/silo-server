package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ItemFieldLocks is an item's field locks as its row stores them, with the
// images the row shows: a slot with its own lock keeps its image, while an
// empty one may still be filled.
type ItemFieldLocks struct {
	Fields       []int
	PosterPath   string
	BackdropPath string
	LogoPath     string
}

// WithFieldLocks runs write in a transaction that holds the item's row lock
// and commits it. The locks passed to write are read under that row lock, so
// they include an edit saved while the caller was still collecting the values
// it is about to write. Returns ErrItemNotFound if no row matches contentID.
func (r *ItemRepository) WithFieldLocks(ctx context.Context, contentID string, write func(tx pgx.Tx, locks ItemFieldLocks) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin locked item write tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed

	var locks ItemFieldLocks
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(locked_fields, '{}'::integer[]),
			COALESCE(poster_path, ''), COALESCE(backdrop_path, ''), COALESCE(logo_path, '')
		FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, contentID,
	).Scan(&locks.Fields, &locks.PosterPath, &locks.BackdropPath, &locks.LogoPath)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrItemNotFound
	}
	if err != nil {
		return fmt.Errorf("reading item field locks: %w", err)
	}
	if err := write(tx, locks); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit locked item write tx: %w", err)
	}
	return nil
}

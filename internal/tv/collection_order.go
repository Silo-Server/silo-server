package tv

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
)

func (r *Repository) lockCollectionCreation(ctx context.Context) error {
	return exec(ctx, r.db, `SELECT pg_advisory_xact_lock(hashtextextended('tv_collections:create', 0))`)
}

// CollectionOrder is the server-wide order, before viewer filtering.
func (r *Repository) CollectionOrder(ctx context.Context) ([]string, error) {
	return queryAll(ctx, r.db, pgx.RowTo[string], `SELECT id FROM tv_collections ORDER BY sort_order, created_at, id`)
}

// ReplaceCollectionOrder accepts only a permutation of the list the administrator read.
// It returns the IDs whose stored positions changed.
func (r *Repository) ReplaceCollectionOrder(ctx context.Context, expected, ids []string) ([]string, error) {
	var changed []string
	err := r.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockCollectionCreation(ctx); err != nil {
			return err
		}
		// Use the same lock order as collection content edits. A move never
		// changes IDs, so grant inserts can still take their foreign-key locks.
		if err := exec(ctx, tx.db, `SELECT id FROM tv_collections ORDER BY id FOR NO KEY UPDATE`); err != nil {
			return err
		}
		// Reread after waiting for any concurrent PATCH or deletion.
		current, err := tx.CollectionOrder(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(current, expected) {
			return ErrStaleRevision
		}
		if slices.Equal(current, ids) {
			return nil
		}
		if !slices.Equal(slices.Sorted(slices.Values(current)), slices.Sorted(slices.Values(ids))) {
			return &FieldError{Field: "collection_ids", Detail: "must list every collection exactly once"}
		}

		// Reuse the existing slots wherever possible. Spread ties backwards
		// from zero so a new collection with the default order still appends.
		slots, err := queryAll(ctx, tx.db, pgx.RowTo[int], `SELECT sort_order FROM tv_collections ORDER BY sort_order`)
		if err != nil {
			return err
		}
		ceiling := 0
		for i := len(slots) - 1; i >= 0; i-- {
			slots[i] = max(-MaxSortOrder+i, min(slots[i], ceiling))
			ceiling = slots[i] - 1
		}
		changed, err = queryAll(ctx, tx.db, pgx.RowTo[string], `
			UPDATE tv_collections c SET sort_order = s.position, revision = c.revision + 1, updated_at = now()
			FROM unnest($1::text[], $2::int[]) AS s(id, position)
			WHERE c.id = s.id AND c.sort_order <> s.position
			RETURNING c.id`, ids, slots)
		return err
	})
	if err != nil {
		return nil, err
	}
	return changed, nil
}

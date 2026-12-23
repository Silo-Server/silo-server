package catalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

// ManualItemsReplaceResult summarizes a guarded manual collection replacement.
type ManualItemsReplaceResult struct {
	Revision  int64
	ItemCount int
	Matched   int
	Dropped   int
	Removed   int
}

// ManualItemsPatchResult summarizes an incremental manual collection delta.
type ManualItemsPatchResult struct {
	ItemCount      int
	Matched        int
	Added          int
	AlreadyPresent int
	Removed        int
	Dropped        int
}

// ManualItemLookup resolves references in the locked collection's current
// scope. It is valid only for the duration of the mutation callback.
type ManualItemLookup struct {
	tx           pgx.Tx
	collectionID string
	libraryIDs   []int
}

func manualItemLookup(ctx context.Context, tx pgx.Tx, id string, legacyLibraryID int) (ManualItemLookup, error) {
	var ids []int
	err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT library_id FROM library_collection_libraries WHERE collection_id=$1)`, id).Scan(&ids)
	if len(ids) == 0 {
		ids = []int{legacyLibraryID}
	}
	return ManualItemLookup{tx: tx, collectionID: id, libraryIDs: ids}, err
}

func (l ManualItemLookup) AccessibleIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	return ensureAccessibleIDs(ctx, l.tx, ids, AccessFilter{AllowedLibraryIDs: l.libraryIDs}, false)
}

// ReplaceableIDs returns the ids a replacement may list: titles in the
// collection's libraries and the collection's current members, which include
// the episodes and seasons of a synced list converted to manual.
func (l ManualItemLookup) ReplaceableIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	found, err := l.AccessibleIDs(ctx, ids)
	if err != nil || len(ids) == 0 {
		return found, err
	}
	rows, err := l.tx.Query(ctx, `
		SELECT member_id FROM library_collection_items
		WHERE collection_id = $1 AND member_id = ANY($2::text[])
	`, l.collectionID, ids)
	if err != nil {
		return nil, fmt.Errorf("finding current collection members: %w", err)
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading current collection members: %w", err)
	}
	for _, id := range members {
		found[id] = true
	}
	return found, nil
}

func (l ManualItemLookup) ResolveExternalRefs(ctx context.Context, req overlays.ExternalRefBatch) (overlays.ExternalRefMatches, error) {
	return (&OverlayRefResolver{db: l.tx}).ResolveExternalRefsInLibraries(ctx, req, l.libraryIDs)
}

// eligibleManualItemsInTx keeps the requested IDs a replacement can store, as
// ManualItemLookup.ReplaceableIDs has them, with their dense positions.
func eligibleManualItemsInTx(ctx context.Context, tx pgx.Tx, collectionID string, legacyLibraryID int, orderedIDs []string) ([]string, []int, error) {
	if len(orderedIDs) == 0 {
		return []string{}, []int{}, nil
	}
	rows, err := tx.Query(ctx, `
		WITH wanted AS (
			SELECT id, ord FROM unnest($2::text[]) WITH ORDINALITY AS w(id, ord)
		)
		SELECT w.id
		FROM wanted w
		WHERE EXISTS (
			SELECT 1 FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE mil.content_id = w.id AND (
				EXISTS (SELECT 1 FROM library_collection_libraries l WHERE l.collection_id = $1 AND l.library_id = mil.media_folder_id)
				OR (NOT EXISTS (SELECT 1 FROM library_collection_libraries l WHERE l.collection_id = $1) AND mil.media_folder_id = $3)
			)
		) OR EXISTS (
			SELECT 1 FROM library_collection_items i WHERE i.collection_id = $1 AND i.member_id = w.id
		)
		ORDER BY w.ord
	`, collectionID, orderedIDs, legacyLibraryID)
	if err != nil {
		return nil, nil, fmt.Errorf("validating collection items: %w", err)
	}
	defer rows.Close()
	eligibleIDs := make([]string, 0, len(orderedIDs))
	eligiblePositions := make([]int, 0, len(orderedIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("scanning eligible collection item: %w", err)
		}
		eligiblePositions = append(eligiblePositions, len(eligibleIDs))
		eligibleIDs = append(eligibleIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating eligible collection items: %w", err)
	}
	return eligibleIDs, eligiblePositions, nil
}

// ReplaceManualItems declaratively replaces every manual membership on
// collectionID in requested order under the parent collection lock and sorted
// member locks. When expected is non-nil, the collection revision must match
// (or *expected == -1 for an explicit wildcard overwrite). Eligibility against
// the collection's current libraries is revalidated inside the transaction.
// A listed member of any kind stays; only titles can be new.
func (r *LibraryCollectionRepository) ReplaceManualItems(ctx context.Context, collectionID string, expected *int64, resolve func(ManualItemLookup) ([]string, error)) (ManualItemsReplaceResult, error) {
	var out ManualItemsReplaceResult
	mutation := libraryCollectionMutation{pool: r.pool, collectionID: collectionID, committedRevision: &out.Revision}
	err := mutation.run(ctx, expected, func(tx pgx.Tx) error {
		out = ManualItemsReplaceResult{}
		legacyLibraryID, err := lockManualLibraryCollection(ctx, tx, collectionID)
		if err != nil {
			return err
		}
		lookup, err := manualItemLookup(ctx, tx, collectionID, legacyLibraryID)
		if err != nil {
			return err
		}
		orderedIDs, err := resolve(lookup)
		if err != nil {
			return err
		}

		// Lock existing member rows in sorted order before the first write to
		// prevent lock-order inversions with concurrent item deletions.
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM library_collection_items
			WHERE collection_id = $1
			ORDER BY member_id
			FOR UPDATE
		`, collectionID); err != nil {
			return fmt.Errorf("locking collection items: %w", err)
		}

		eligibleIDs, eligiblePositions, err := eligibleManualItemsInTx(ctx, tx, collectionID, legacyLibraryID, orderedIDs)
		if err != nil {
			return err
		}

		// A scanner can unlink every resolved title before this transaction.
		// Only an explicitly empty replacement may clear the collection.
		if len(orderedIDs) != 0 && len(eligibleIDs) == 0 {
			return ErrLibraryCollectionItemNotFound
		}

		// A synced collection converted to manual can hold episodes and seasons.
		if err := AllowCollectionMemberDeletes(ctx, tx); err != nil {
			return err
		}
		deleted, err := tx.Exec(ctx, `
			DELETE FROM library_collection_items t
			WHERE t.collection_id = $1
			  AND NOT EXISTS (
				SELECT 1 FROM unnest($2::text[]) AS desired(member_id)
				WHERE desired.member_id = t.member_id
			  )
		`, collectionID, eligibleIDs)
		if err != nil {
			return fmt.Errorf("deleting removed collection items: %w", err)
		}

		updated, err := tx.Exec(ctx, `
			UPDATE library_collection_items t
			SET position = desired.position, source_rank = 0, updated_at = NOW()
			FROM unnest($2::text[], $3::int[]) AS desired(member_id, position)
			WHERE t.collection_id = $1 AND t.member_id = desired.member_id
			  AND (t.position, t.source_rank) IS DISTINCT FROM (desired.position, 0)
		`, collectionID, eligibleIDs, eligiblePositions)
		if err != nil {
			return fmt.Errorf("repositioning collection items: %w", err)
		}

		inserted, err := tx.Exec(ctx, `
			INSERT INTO library_collection_items (collection_id, media_item_id, position, source_rank)
			SELECT $1, desired.media_item_id, desired.position, 0
			FROM unnest($2::text[], $3::int[]) AS desired(media_item_id, position)
			JOIN media_items mi ON mi.content_id = desired.media_item_id
			ON CONFLICT DO NOTHING -- no target, as in replaceItemsWithCounts
		`, collectionID, eligibleIDs, eligiblePositions)
		if err != nil {
			return fmt.Errorf("inserting collection items: %w", err)
		}

		if deleted.RowsAffected() > 0 || updated.RowsAffected() > 0 || inserted.RowsAffected() > 0 {
			if _, err := tx.Exec(ctx, `UPDATE library_collections SET updated_at = NOW() WHERE id = $1`, collectionID); err != nil {
				return fmt.Errorf("touching library collection: %w", err)
			}
		}

		var itemCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM library_collection_items WHERE collection_id = $1`, collectionID).Scan(&itemCount); err != nil {
			return fmt.Errorf("counting collection items: %w", err)
		}
		out = ManualItemsReplaceResult{
			ItemCount: itemCount,
			Matched:   len(eligibleIDs),
			Dropped:   max(0, len(orderedIDs)-len(eligibleIDs)),
			Removed:   int(deleted.RowsAffected()),
		}
		return nil
	})
	return out, err
}

// PatchManualItems incrementally adds and removes manual memberships on
// collectionID in one transaction under the parent lock and sorted member locks.
// Additions are validated against current library bindings under the parent
// lock and appended after existing items in requested order; existing items
// keep their positions. Absent removals are idempotent no-ops.
func (r *LibraryCollectionRepository) PatchManualItems(ctx context.Context, collectionID string, resolve func(ManualItemLookup) (addIDs, removeIDs []string, err error)) (ManualItemsPatchResult, error) {
	var out ManualItemsPatchResult
	err := (libraryCollectionMutation{pool: r.pool, collectionID: collectionID}).run(ctx, nil, func(tx pgx.Tx) error {
		out = ManualItemsPatchResult{}
		legacyLibraryID, err := lockManualLibraryCollection(ctx, tx, collectionID)
		if err != nil {
			return err
		}

		lookup, err := manualItemLookup(ctx, tx, collectionID, legacyLibraryID)
		if err != nil {
			return err
		}
		addIDs, removeIDs, err := resolve(lookup)
		if err != nil {
			return err
		}

		if err := lockPatchedMembers(ctx, tx, collectionID, slices.Concat(addIDs, removeIDs)); err != nil {
			return err
		}

		var removedCount int64
		if len(removeIDs) > 0 {
			if err := AllowCollectionMemberDeletes(ctx, tx); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				DELETE FROM library_collection_items
				WHERE collection_id = $1 AND member_id = ANY($2::text[])
			`, collectionID, removeIDs)
			if err != nil {
				return fmt.Errorf("removing manual collection items: %w", err)
			}
			removedCount = tag.RowsAffected()
		}

		var eligibleCount, insertedCount, alreadyPresent int
		if len(addIDs) > 0 {
			if err := tx.QueryRow(ctx, `
				WITH wanted AS (
					SELECT id, ord FROM unnest($2::text[]) WITH ORDINALITY AS w(id, ord)
				), eligible AS MATERIALIZED (
					SELECT w.id, w.ord
					FROM wanted w
					WHERE EXISTS (
						SELECT 1 FROM media_item_libraries mil
						JOIN media_items mi ON mi.content_id = mil.content_id
						WHERE mil.content_id = w.id AND (
							EXISTS (SELECT 1 FROM library_collection_libraries l WHERE l.collection_id = $1 AND l.library_id = mil.media_folder_id)
							OR (NOT EXISTS (SELECT 1 FROM library_collection_libraries l WHERE l.collection_id = $1) AND mil.media_folder_id = $3)
						)
					)
				), existing AS MATERIALIZED (
					SELECT e.id
					FROM eligible e
					JOIN library_collection_items i ON i.collection_id = $1 AND i.media_item_id = e.id
				), to_insert AS (
					SELECT e.id, e.ord
					FROM eligible e
					WHERE NOT EXISTS (SELECT 1 FROM existing ex WHERE ex.id = e.id)
				), base AS (
					SELECT COALESCE(MAX(position), -1) AS last FROM library_collection_items WHERE collection_id = $1
				), inserted AS (
					INSERT INTO library_collection_items (collection_id, media_item_id, position, source_rank)
					SELECT $1, ti.id, base.last + row_number() OVER (ORDER BY ti.ord), 0
					FROM to_insert ti CROSS JOIN base
					ON CONFLICT DO NOTHING -- no target, as in replaceItemsWithCounts
					RETURNING 1
				)
				SELECT
					(SELECT count(*) FROM eligible),
					(SELECT count(*) FROM inserted),
					(SELECT count(*) FROM existing)
			`, collectionID, addIDs, legacyLibraryID).Scan(&eligibleCount, &insertedCount, &alreadyPresent); err != nil {
				return fmt.Errorf("adding manual collection items: %w", err)
			}
		}

		if removedCount > 0 || insertedCount > 0 {
			if _, err := tx.Exec(ctx, `UPDATE library_collections SET updated_at = NOW() WHERE id = $1`, collectionID); err != nil {
				return fmt.Errorf("touching library collection: %w", err)
			}
		}

		var itemCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM library_collection_items WHERE collection_id = $1`, collectionID).Scan(&itemCount); err != nil {
			return fmt.Errorf("counting collection items: %w", err)
		}
		out = ManualItemsPatchResult{
			ItemCount:      itemCount,
			Matched:        eligibleCount,
			Added:          insertedCount,
			AlreadyPresent: alreadyPresent,
			Removed:        int(removedCount),
			Dropped:        max(0, len(addIDs)-eligibleCount),
		}
		return nil
	})
	return out, err
}

// The query locks each matching row once, in a stable order across edits.
func lockPatchedMembers(ctx context.Context, tx pgx.Tx, collectionID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
        SELECT 1 FROM library_collection_items
        WHERE collection_id = $1 AND member_id = ANY($2::text[])
        ORDER BY member_id
        FOR UPDATE
    `, collectionID, ids); err != nil {
		return fmt.Errorf("locking patched collection items: %w", err)
	}
	return nil
}

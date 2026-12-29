package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// RenameContentIDsTx moves each content ID in from to the free ID at the same
// place in to, in the caller's transaction, and queues the search index
// rename of the first pair, the item the others belong to. Foreign keys follow
// through ON UPDATE CASCADE, and silo_rename_content_ids sweeps the soft
// references. The caller holds the item's lock and has checked that the
// targets are free. It returns how many history cutoffs it raised on rows a
// target already had: those can change what counts as watched.
func RenameContentIDsTx(ctx context.Context, tx pgx.Tx, from, to []string) (int, error) {
	if len(from) == 0 || len(from) != len(to) {
		return 0, fmt.Errorf("rename content ids: %d sources but %d targets", len(from), len(to))
	}
	// Move session records while the original profile cutoffs still exist.
	if _, err := reattribute.MovePlaybackHistory(ctx, tx, from, to, nil); err != nil {
		return 0, fmt.Errorf("rename content_id %s -> %s: %w", from[0], to[0], err)
	}
	// The rename drops a source cutoff row that collides with a leftover one
	// on the new id, and the source's history moves either way, so merge the
	// cutoffs first or an unmarked play would count as watched again.
	mergedCutoffs, err := reattribute.MergeHistoryCutoffPairs(ctx, tx, from, to)
	if err != nil {
		return 0, fmt.Errorf("rename content_id %s -> %s: %w", from[0], to[0], err)
	}
	// It also keeps a leftover rating or dismissal over a newer one.
	if err := reattribute.DropOlderPairs(ctx, tx, from, to); err != nil {
		return 0, fmt.Errorf("rename content_id %s -> %s: %w", from[0], to[0], err)
	}
	if _, err := tx.Exec(ctx, `SELECT silo_rename_content_ids($1, $2)`, from, to); err != nil {
		return 0, fmt.Errorf("rename content_id %s -> %s: %w", from[0], to[0], err)
	}
	if err := EnqueueSearchIndexRename(ctx, tx, from[0], to[0]); err != nil {
		return 0, fmt.Errorf("enqueue catalog search rename %s -> %s: %w", from[0], to[0], err)
	}
	return mergedCutoffs, nil
}

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

type SmartCountRefresher struct {
	Pool     *pgxpool.Pool
	Executor *QueryExecutor
}

func (r *SmartCountRefresher) RefreshAll(ctx context.Context) (refreshed int, errs int) {
	refreshed, errs = r.refreshMatching(ctx, nil)
	if r != nil && r.Pool != nil {
		if _, err := r.Pool.Exec(ctx, `
			DELETE FROM library_collection_smart_members sm
			WHERE NOT EXISTS (
				SELECT 1 FROM library_collections lc
				WHERE lc.id = sm.collection_id AND lc.collection_type = 'smart'
				  AND EXISTS (SELECT 1 FROM profile_server_collection_allowances sca WHERE sca.collection_id = lc.id)
			)`); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: prune stale smart members failed", "component", "catalog", "error", err)
		}
	}
	return refreshed, errs
}

// RefreshLibraries refreshes the smart collections whose rules draw from any
// of libraryIDs, including those that draw from every library. A scan that
// adds or removes a library's titles calls it through SmartCountScheduler.
func (r *SmartCountRefresher) RefreshLibraries(ctx context.Context, libraryIDs []int) (refreshed int, errs int) {
	if len(libraryIDs) == 0 {
		return 0, 0
	}
	return r.refreshMatching(ctx, libraryIDs)
}

// refreshMatching refreshes every smart collection when libraryIDs is nil,
// and otherwise only those drawing from one of them.
func (r *SmartCountRefresher) refreshMatching(ctx context.Context, libraryIDs []int) (refreshed int, errs int) {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return 0, 0
	}
	rows, err := r.Pool.Query(ctx, `
		SELECT id, query_definition
		FROM library_collections
		WHERE collection_type = 'smart'
	`)
	if err != nil {
		slog.WarnContext(ctx, "smart-count refresher: list query failed", "component", "catalog", "error", err)
		return 0, 1
	}
	defer rows.Close()

	type entry struct {
		id  string
		def []byte
	}
	var batch []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.def); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: scan failed", "component", "catalog", "error", err)
			return refreshed, errs + 1
		}
		if libraryIDs != nil && !smartDefinitionDrawsFrom(e.def, libraryIDs) {
			continue
		}
		batch = append(batch, e)
	}
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "smart-count refresher: row iter failed", "component", "catalog", "error", err)
		return refreshed, errs + 1
	}

	for _, e := range batch {
		if err := r.refreshOne(ctx, e.id, e.def); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: collection failed", "component", "catalog", "collection_id", e.id, "error", err)
			errs++
			continue
		}
		refreshed++
	}
	return refreshed, errs
}

func (r *SmartCountRefresher) RefreshOne(ctx context.Context, collectionID string) error {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return nil
	}
	var def []byte
	var typ string
	if err := r.Pool.QueryRow(ctx, `
		SELECT collection_type, query_definition
		FROM library_collections
		WHERE id = $1
	`, collectionID).Scan(&typ, &def); err != nil {
		return fmt.Errorf("loading collection: %w", err)
	}
	if typ != "smart" {
		return r.clearSmartMembers(ctx, collectionID)
	}
	return r.refreshOne(ctx, collectionID, def)
}

func (r *SmartCountRefresher) refreshOne(ctx context.Context, id string, defJSON []byte) error {
	var def QueryDefinition
	if err := json.Unmarshal(defJSON, &def); err != nil {
		return fmt.Errorf("unmarshal query_definition: %w", err)
	}
	def = ApplySmartCollectionItemLimit(def.Normalize())
	queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, total, err := r.Executor.Preview(queryCtx, def, AccessFilter{}, 1)
	if err != nil {
		return fmt.Errorf("preview: %w", err)
	}
	// Any write to the row advances the collection's revision, which ends open
	// catalog cursors and fails editor saves, so an unchanged count is left
	// alone. Scans recount often, mostly finding the same number.
	if _, err := r.Pool.Exec(ctx, `
		UPDATE library_collections
		SET item_count_cached = $1, item_count_cached_at = NOW()
		WHERE id = $2 AND item_count_cached IS DISTINCT FROM $1
	`, total, id); err != nil {
		return fmt.Errorf("update cache: %w", err)
	}
	if err := r.refreshSmartMembers(queryCtx, id, def); err != nil {
		return fmt.Errorf("refresh smart members: %w", err)
	}
	return nil
}

// refreshSmartMembers updates library_collection_smart_members when at least
// one profile allows this smart server collection, or clears any stale rows
// when none does.
func (r *SmartCountRefresher) refreshSmartMembers(ctx context.Context, collectionID string, def QueryDefinition) error {
	var allowed bool
	if err := r.Pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM profile_server_collection_allowances WHERE collection_id = $1)
	`, collectionID).Scan(&allowed); err != nil {
		return fmt.Errorf("checking server collection allowances: %w", err)
	}
	if !allowed {
		return r.clearSmartMembers(ctx, collectionID)
	}
	ids, err := r.Executor.MatchTitleIDs(ctx, def, AccessFilter{}, userstore.LiveEntryScanLimit)
	if err != nil {
		return fmt.Errorf("matching smart title ids: %w", err)
	}
	return r.syncSmartMembers(ctx, collectionID, ids)
}

func (r *SmartCountRefresher) syncSmartMembers(ctx context.Context, collectionID string, mediaItemIDs []string) error {
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning smart member sync: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('smart_members:' || $1, 0))`, collectionID); err != nil {
		return fmt.Errorf("locking smart collection members: %w", err)
	}
	var active bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM library_collections lc
			WHERE lc.id = $1 AND lc.collection_type = 'smart'
			  AND EXISTS (SELECT 1 FROM profile_server_collection_allowances sca WHERE sca.collection_id = lc.id)
		)`, collectionID).Scan(&active); err != nil {
		return fmt.Errorf("checking smart collection allowance state: %w", err)
	}
	if !active || len(mediaItemIDs) == 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM library_collection_smart_members WHERE collection_id = $1`, collectionID); err != nil {
			return fmt.Errorf("clearing smart collection members: %w", err)
		}
		return tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM library_collection_smart_members
		WHERE collection_id = $1 AND NOT (media_item_id = ANY($2))`, collectionID, mediaItemIDs); err != nil {
		return fmt.Errorf("deleting stale smart collection members: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO library_collection_smart_members (collection_id, media_item_id)
		SELECT $1, mi.content_id
		FROM media_items mi
		WHERE mi.content_id = ANY($2) AND mi.type = ANY($3)
		ON CONFLICT DO NOTHING`, collectionID, mediaItemIDs, userstore.AllowanceTitleTypes); err != nil {
		return fmt.Errorf("inserting smart collection members: %w", err)
	}
	return tx.Commit(ctx)
}

func (r *SmartCountRefresher) clearSmartMembers(ctx context.Context, collectionID string) error {
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning smart member cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('smart_members:' || $1, 0))`, collectionID); err != nil {
		return fmt.Errorf("locking smart collection members: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM library_collection_smart_members
		WHERE collection_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM library_collections lc
			WHERE lc.id = $1 AND lc.collection_type = 'smart'
			  AND EXISTS (SELECT 1 FROM profile_server_collection_allowances sca WHERE sca.collection_id = lc.id)
		  )`, collectionID); err != nil {
		return fmt.Errorf("clearing smart collection members: %w", err)
	}
	return tx.Commit(ctx)
}

// smartDefinitionDrawsFrom reports whether a stored smart rule counts titles
// from one of libraryIDs. A rule naming no library draws from all of them. A
// rule that does not parse is left to RefreshAll, which logs it.
func smartDefinitionDrawsFrom(defJSON []byte, libraryIDs []int) bool {
	var def QueryDefinition
	if err := json.Unmarshal(defJSON, &def); err != nil {
		return false
	}
	def = def.Normalize()
	if len(def.LibraryIDs) == 0 {
		return true
	}
	for _, id := range def.LibraryIDs {
		if slices.Contains(libraryIDs, id) {
			return true
		}
	}
	return false
}

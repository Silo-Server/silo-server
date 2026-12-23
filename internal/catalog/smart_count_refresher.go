package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type SmartCountRefresher struct {
	Pool     *pgxpool.Pool
	Executor *QueryExecutor
}

func (r *SmartCountRefresher) RefreshAll(ctx context.Context) (refreshed int, errs int) {
	refreshed, errs = r.refreshMatching(ctx, nil)
	if r != nil && r.Pool != nil {
		if err := r.pruneOrphanedSmartMembers(ctx); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: prune stale smart members failed", "component", "catalog", "error", err)
		}
	}
	return refreshed, errs
}

func (r *SmartCountRefresher) pruneOrphanedSmartMembers(ctx context.Context) error {
	rows, err := r.Pool.Query(ctx, `
		SELECT DISTINCT sm.collection_id
		FROM library_collection_smart_members sm
		WHERE NOT EXISTS (
			SELECT 1 FROM library_collections lc
			WHERE lc.id = sm.collection_id AND lc.collection_type = 'smart'
			  AND lc.smart_rule_generation = sm.rule_generation
			  AND EXISTS (SELECT 1 FROM profile_server_collection_allowances sca WHERE sca.collection_id = lc.id)
		)`)
	if err != nil {
		return fmt.Errorf("listing orphaned smart member collections: %w", err)
	}
	var orphaned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scanning orphaned smart member collection: %w", err)
		}
		orphaned = append(orphaned, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterating orphaned smart member collections: %w", err)
	}
	rows.Close()
	for _, id := range orphaned {
		if err := r.clearSmartMembers(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// RefreshLibraries refreshes the smart collections whose rules draw from any
// of libraryIDs, including those that draw from every library. A scan that
// adds or removes a library's titles calls it through SmartCountScheduler.
func (r *SmartCountRefresher) RefreshLibraries(ctx context.Context, libraryIDs []int) (refreshed int, errs int) {
	if len(libraryIDs) == 0 {
		return 0, 0
	}
	return r.refreshMatching(ctx, r.withSharedTitles(ctx, libraryIDs))
}

// withSharedTitles adds to the scanned libraryIDs those that hold one of the
// same titles. A 1080p copy added to one library changes which movies of
// another play under a playback-quality ceiling.
func (r *SmartCountRefresher) withSharedTitles(ctx context.Context, libraryIDs []int) []int {
	if r == nil || r.Pool == nil {
		return libraryIDs
	}
	rows, err := r.Pool.Query(ctx, `
		SELECT f.id FROM media_folders f
		WHERE f.id = ANY($1) OR EXISTS (
			SELECT 1 FROM media_item_libraries scanned
			JOIN media_item_libraries other ON other.content_id = scanned.content_id
			WHERE scanned.media_folder_id = ANY($1) AND other.media_folder_id = f.id)`, libraryIDs)
	if err == nil {
		var ids []int
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[int]); err == nil {
			return ids
		}
	}
	slog.WarnContext(ctx, "smart-count refresher: finding libraries with shared titles failed", "component", "catalog", "error", err)
	return libraryIDs
}

// refreshMatching refreshes every smart collection when libraryIDs is nil,
// and otherwise only those drawing from one of them.
func (r *SmartCountRefresher) refreshMatching(ctx context.Context, libraryIDs []int) (refreshed int, errs int) {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return 0, 0
	}
	// The counts below read the quality stored on library memberships. Finish
	// the updates that writers had to leave (movie_quality_retries) first.
	err := pgx.BeginTxFunc(ctx, r.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT public.retry_movie_quality_libraries()`)
		return err
	})
	if err != nil {
		slog.WarnContext(ctx, "smart-count refresher: updating stored movie quality failed", "component", "catalog", "error", err)
	}
	rows, err := r.Pool.Query(ctx, `
		SELECT id, query_definition, smart_rule_generation
		FROM library_collections
		WHERE collection_type = 'smart'
	`)
	if err != nil {
		slog.WarnContext(ctx, "smart-count refresher: list query failed", "component", "catalog", "error", err)
		return 0, 1
	}
	defer rows.Close()

	type entry struct {
		id         string
		def        []byte
		generation int64
	}
	var batch []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.def, &e.generation); err != nil {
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
		if err := r.refreshOne(ctx, e.id, e.def, e.generation, true); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: collection failed", "component", "catalog", "collection_id", e.id, "error", err)
			errs++
			continue
		}
		refreshed++
	}
	return refreshed, errs
}

func (r *SmartCountRefresher) RefreshOne(ctx context.Context, collectionID string) error {
	return r.refreshByID(ctx, collectionID, true)
}

// RefreshCountOnly updates collectionID's cached item count without re-running
// smart-member materialization, used when the caller already refreshed members
// synchronously.
func (r *SmartCountRefresher) RefreshCountOnly(ctx context.Context, collectionID string) error {
	return r.refreshByID(ctx, collectionID, false)
}

func (r *SmartCountRefresher) refreshByID(ctx context.Context, collectionID string, includeMembers bool) error {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return nil
	}
	var def []byte
	var typ string
	var generation int64
	if err := r.Pool.QueryRow(ctx, `
		SELECT collection_type, query_definition, smart_rule_generation
		FROM library_collections
		WHERE id = $1
	`, collectionID).Scan(&typ, &def, &generation); err != nil {
		return fmt.Errorf("loading collection: %w", err)
	}
	if typ != "smart" {
		if includeMembers {
			return r.clearSmartMembersIfAny(ctx, collectionID)
		}
		return nil
	}
	return r.refreshOne(ctx, collectionID, def, generation, includeMembers)
}

// RefreshSmartMembers refreshes only collectionID's materialized rows in
// library_collection_smart_members. Evaluation and write run inside one
// advisory-locked transaction so concurrent refreshes execute strictly in
// order and an older catalog snapshot cannot overwrite a newer one.
func (r *SmartCountRefresher) RefreshSmartMembers(ctx context.Context, collectionID string) error {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return nil
	}
	var allowed bool
	if err := r.Pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM profile_server_collection_allowances WHERE collection_id = $1)
	`, collectionID).Scan(&allowed); err != nil {
		return fmt.Errorf("checking server collection allowances: %w", err)
	}
	if !allowed {
		return r.clearSmartMembersIfAny(ctx, collectionID)
	}
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("beginning smart member refresh: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := r.RefreshSmartMembersInTx(ctx, tx, collectionID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RefreshSmartMembersInTx locks library_collections FOR KEY SHARE before
// acquiring collectionID's smart-members advisory lock (matching the global
// lock order: account/profile -> library_collections -> allowance -> advisory
// -> smart_members), then reads the latest committed rule and
// smart_rule_generation under READ COMMITTED, evaluates matching titles inside
// tx, and writes library_collection_smart_members tagged with that generation.
// Callers must invoke this on a READ COMMITTED transaction and may run it
// inside the allowance-insert transaction so a failed evaluation rolls back
// the allowance cleanly.
func (r *SmartCountRefresher) RefreshSmartMembersInTx(ctx context.Context, tx pgx.Tx, collectionID string) error {
	if r == nil || r.Executor == nil {
		return errors.New("smart member refresher requires a query executor")
	}
	var exists int
	err := tx.QueryRow(ctx, `SELECT 1 FROM library_collections WHERE id = $1 FOR KEY SHARE`, collectionID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("locking smart collection: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('smart_members:' || $1, 0))`, collectionID); err != nil {
		return fmt.Errorf("locking smart collection members: %w", err)
	}
	var isSmart, hasAllowance bool
	var defJSON []byte
	var generation int64
	err = tx.QueryRow(ctx, `
		SELECT lc.collection_type = 'smart',
		       lc.query_definition,
		       lc.smart_rule_generation,
		       EXISTS (SELECT 1 FROM profile_server_collection_allowances sca WHERE sca.collection_id = lc.id)
		FROM library_collections lc
		WHERE lc.id = $1`, collectionID).Scan(&isSmart, &defJSON, &generation, &hasAllowance)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!isSmart || !hasAllowance)) {
		return deleteSmartMembersIfAnyInTx(ctx, tx, collectionID)
	}
	if err != nil {
		return fmt.Errorf("loading smart collection state: %w", err)
	}
	def, err := ParseCatalogCollectionQueryDefinition(defJSON)
	if err != nil {
		return fmt.Errorf("parse query_definition: %w", err)
	}
	matchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	ids, err := r.Executor.MatchTitleIDsWith(matchCtx, tx, def, AccessFilter{}, userstore.LiveEntryScanLimit)
	cancel()
	if err != nil {
		return fmt.Errorf("matching smart title ids: %w", err)
	}
	if len(ids) == 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM library_collection_smart_members WHERE collection_id = $1`, collectionID); err != nil {
			return fmt.Errorf("clearing smart collection members: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM library_collection_smart_members
		WHERE collection_id = $1 AND (rule_generation <> $2 OR NOT (media_item_id = ANY($3)))`, collectionID, generation, ids); err != nil {
		return fmt.Errorf("deleting stale smart collection members: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO library_collection_smart_members (collection_id, media_item_id, rule_generation)
		SELECT $1, mi.content_id, $2
		FROM media_items mi
		WHERE mi.content_id = ANY($3) AND mi.type = ANY($4)
		ON CONFLICT (collection_id, media_item_id) DO UPDATE
		SET rule_generation = EXCLUDED.rule_generation`, collectionID, generation, ids, userstore.AllowanceTitleTypes); err != nil {
		return fmt.Errorf("inserting smart collection members: %w", err)
	}
	return nil
}

func deleteSmartMembersIfAnyInTx(ctx context.Context, tx pgx.Tx, collectionID string) error {
	var hasRows bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM library_collection_smart_members WHERE collection_id = $1)`, collectionID).Scan(&hasRows); err != nil {
		return fmt.Errorf("checking smart collection members: %w", err)
	}
	if !hasRows {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM library_collection_smart_members WHERE collection_id = $1`, collectionID); err != nil {
		return fmt.Errorf("clearing smart collection members: %w", err)
	}
	return nil
}

func (r *SmartCountRefresher) refreshOne(ctx context.Context, id string, defJSON []byte, generation int64, includeMembers bool) error {
	countErr := r.refreshCount(ctx, id, defJSON, generation)
	var memberErr error
	if includeMembers {
		if err := r.RefreshSmartMembers(ctx, id); err != nil {
			memberErr = fmt.Errorf("refresh smart members: %w", err)
		}
	}
	return errors.Join(countErr, memberErr)
}

// ceilingsInUse reads which playback-quality ceilings an account, a profile or
// an access group sets.
func (r *SmartCountRefresher) ceilingsInUse(ctx context.Context) (map[string]bool, error) {
	rows, err := r.Pool.Query(ctx, `
		SELECT max_playback_quality FROM users WHERE max_playback_quality <> ''
		UNION SELECT max_playback_quality FROM user_profiles WHERE max_playback_quality <> ''
		UNION SELECT max_playback_quality FROM access_groups WHERE max_playback_quality <> ''`)
	if err != nil {
		return nil, fmt.Errorf("reading playback-quality limits: %w", err)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading playback-quality limits: %w", err)
	}
	inUse := make(map[string]bool, 2)
	for _, value := range values {
		inUse[access.NormalizePlaybackQuality(value)] = true
	}
	return inUse, nil
}

// refreshCount stores how many members the rules defJSON, of generation, match
// for a viewer without limits and for one with each playback-quality ceiling in
// use.
func (r *SmartCountRefresher) refreshCount(ctx context.Context, id string, defJSON []byte, generation int64) error {
	def, err := ParseCatalogCollectionQueryDefinition(defJSON)
	if err != nil {
		return fmt.Errorf("parse query_definition: %w", err)
	}
	previewDef := ApplySmartCollectionItemLimit(def.Normalize())
	count := func(access AccessFilter) (int, error) {
		previewCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, total, err := r.Executor.Preview(previewCtx, previewDef, access, 1)
		if err != nil {
			return 0, fmt.Errorf("preview: %w", err)
		}
		return total, nil
	}
	total, err := count(AccessFilter{})
	if err != nil {
		return err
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

	inUse, err := r.ceilingsInUse(ctx)
	if err != nil {
		return err
	}
	// NULL for a ceiling nobody has, which spares a count of the catalog.
	within := func(quality string) (*int, error) {
		if !inUse[quality] {
			return nil, nil
		}
		if total == 0 || !MediaScopeMatchesItemType(previewDef.MediaScope, "movie") {
			return &total, nil
		}
		n, err := count(AccessFilter{MaxPlaybackQuality: quality})
		return &n, err
	}
	within1080p, err := within(access.PlaybackQualityStandard)
	if err != nil {
		return err
	}
	within2160p, err := within(access.PlaybackQuality4K)
	if err != nil {
		return err
	}
	// A recount that read older rules must not replace the current ones' row.
	if _, err := r.Pool.Exec(ctx, `
		INSERT INTO library_collection_quality_counts AS qc (collection_id, rule_generation, total, within_1080p, within_2160p)
		SELECT lc.id, $2, $3, $4, $5 FROM library_collections lc WHERE lc.id = $1
		ON CONFLICT (collection_id) DO UPDATE
		SET rule_generation = EXCLUDED.rule_generation, total = EXCLUDED.total,
		    within_1080p = EXCLUDED.within_1080p, within_2160p = EXCLUDED.within_2160p
		WHERE qc.rule_generation <= EXCLUDED.rule_generation
	`, id, generation, total, within1080p, within2160p); err != nil {
		return fmt.Errorf("update counts by quality: %w", err)
	}
	return nil
}

func (r *SmartCountRefresher) clearSmartMembersIfAny(ctx context.Context, collectionID string) error {
	var hasRows bool
	if err := r.Pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM library_collection_smart_members WHERE collection_id = $1)
	`, collectionID).Scan(&hasRows); err != nil {
		return fmt.Errorf("checking smart collection members: %w", err)
	}
	if !hasRows {
		return nil
	}
	return r.clearSmartMembers(ctx, collectionID)
}

func (r *SmartCountRefresher) clearSmartMembers(ctx context.Context, collectionID string) error {
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("beginning smart member cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var exists int
	err = tx.QueryRow(ctx, `SELECT 1 FROM library_collections WHERE id = $1 FOR KEY SHARE`, collectionID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("locking smart collection for cleanup: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('smart_members:' || $1, 0))`, collectionID); err != nil {
		return fmt.Errorf("locking smart collection members: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM library_collection_smart_members sm
		WHERE sm.collection_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM library_collections lc
			WHERE lc.id = $1 AND lc.collection_type = 'smart'
			  AND lc.smart_rule_generation = sm.rule_generation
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
	def, err := ParseCatalogCollectionQueryDefinition(defJSON)
	if err != nil {
		return false
	}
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

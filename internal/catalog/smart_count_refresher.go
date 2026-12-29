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
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type SmartCountRefresher struct {
	Pool     *pgxpool.Pool
	Executor *QueryExecutor
}

// RefreshAll repairs the movie quality stored on library memberships, which
// the counts read, and then refreshes every smart collection.
func (r *SmartCountRefresher) RefreshAll(ctx context.Context) (refreshed int, errs int) {
	if r != nil && r.Pool != nil {
		if err := repairMovieQuality(ctx, r.Pool); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: repairing stored movie quality failed", "component", "catalog", "error", err)
		}
	}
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
	return r.refreshMatching(ctx, libraryIDs)
}

// refreshMatching refreshes every smart collection when libraryIDs is nil, and
// otherwise only those drawing from one of libraryIDs. A 1080p copy added to one
// library lets a movie of another play, so after a scan of a library that can hold
// movies, it still recounts for the other movie collections what a viewer with a playback-quality ceiling can open.
func (r *SmartCountRefresher) refreshMatching(ctx context.Context, libraryIDs []int) (refreshed int, errs int) {
	if r == nil || r.Pool == nil || r.Executor == nil {
		return 0, 0
	}
	ceilings, err := r.dropUnusedCeilings(ctx)
	if err != nil {
		slog.WarnContext(ctx, "smart-count refresher: reading playback-quality limits failed", "component", "catalog", "error", err)
		errs++
	}
	playableChanged := len(ceilings) > 0 && libraryIDs != nil && r.mayHoldMovies(ctx, libraryIDs)
	// After a rule edit, the total may still belong to the old rule. An
	// unrelated scan can reuse it only once a full recount has recorded
	// a matching count for this generation. Otherwise keep counting live.
	rows, err := r.Pool.Query(ctx, `
		SELECT id, query_definition,
		       CASE WHEN smart_rule_generation = 0 OR EXISTS (
		           SELECT 1 FROM library_collection_quality_counts kept
		           WHERE kept.collection_id = lc.id AND kept.rule_generation = lc.smart_rule_generation
		             AND kept.total = lc.item_count_cached
		       ) THEN item_count_cached ELSE 0 END
		FROM library_collections lc
		WHERE collection_type = 'smart'
	`)
	if err != nil {
		slog.WarnContext(ctx, "smart-count refresher: list query failed", "component", "catalog", "error", err)
		return 0, errs + 1
	}
	defer rows.Close()

	type entry struct {
		id           string
		def          []byte
		total        int
		playableOnly bool // total still holds
	}
	var batch []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.def, &e.total); err != nil {
			slog.WarnContext(ctx, "smart-count refresher: scan failed", "component", "catalog", "error", err)
			return refreshed, errs + 1
		}
		if libraryIDs != nil && !smartDefinitionDrawsFrom(e.def, libraryIDs) {
			// Without a total, nothing says yet whether members are hidden.
			if !playableChanged || e.total == 0 || !smartDefinitionListsMovies(e.def) {
				continue
			}
			e.playableOnly = true
		}
		batch = append(batch, e)
	}
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "smart-count refresher: row iter failed", "component", "catalog", "error", err)
		return refreshed, errs + 1
	}

	for _, e := range batch {
		var err error
		if e.playableOnly {
			err = r.refreshPlayableCounts(ctx, e.id, e.def, ceilings, e.total)
		} else {
			err = r.refreshOne(ctx, e.id, e.def, ceilings, true)
		}
		if err != nil {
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
	if err := r.Pool.QueryRow(ctx, `
		SELECT collection_type, query_definition
		FROM library_collections
		WHERE id = $1
	`, collectionID).Scan(&typ, &def); err != nil {
		return fmt.Errorf("loading collection: %w", err)
	}
	if typ != "smart" {
		if includeMembers {
			return r.clearSmartMembersIfAny(ctx, collectionID)
		}
		return nil
	}
	ceilings, err := r.dropUnusedCeilings(ctx)
	return errors.Join(err, r.refreshOne(ctx, collectionID, def, ceilings, includeMembers))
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

func (r *SmartCountRefresher) refreshOne(ctx context.Context, id string, defJSON []byte, ceilings []string, includeMembers bool) error {
	countErr := r.refreshCount(ctx, id, defJSON, ceilings)
	var memberErr error
	if includeMembers {
		if err := r.RefreshSmartMembers(ctx, id); err != nil {
			memberErr = fmt.Errorf("refresh smart members: %w", err)
		}
	}
	return errors.Join(countErr, memberErr)
}

// dropUnusedCeilings returns the playback-quality ceilings that an account, a
// profile or an access group sets, and drops the kept counts of any other:
// nothing recounts those, so they would be wrong once somebody has that ceiling
// again.
func (r *SmartCountRefresher) dropUnusedCeilings(ctx context.Context) ([]string, error) {
	rows, err := r.Pool.Query(ctx, `
		SELECT max_playback_quality FROM users WHERE max_playback_quality <> ''
		UNION SELECT max_playback_quality FROM user_profiles WHERE max_playback_quality <> ''
		UNION SELECT max_playback_quality FROM access_groups WHERE max_playback_quality <> ''`)
	if err != nil {
		return nil, fmt.Errorf("reading playback-quality limits: %w", err)
	}
	ceilings, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading playback-quality limits: %w", err)
	}
	for i, ceiling := range ceilings {
		ceilings[i] = access.NormalizePlaybackQuality(ceiling)
	}
	slices.Sort(ceilings)
	ceilings = slices.Compact(ceilings)
	if _, err := r.Pool.Exec(ctx, `DELETE FROM library_collection_quality_counts WHERE quality <> ALL($1)`, ceilings); err != nil {
		return nil, fmt.Errorf("dropping counts of unused playback-quality limits: %w", err)
	}
	return ceilings, nil
}

// refreshCount stores how many members the rules defJSON match for a viewer
// without limits, and for one with each of ceilings.
func (r *SmartCountRefresher) refreshCount(ctx context.Context, id string, defJSON []byte, ceilings []string) error {
	total, err := r.countMatches(ctx, defJSON, AccessFilter{})
	if err != nil {
		return err
	}
	// Any write to the row advances the collection's revision, which ends open
	// catalog cursors and fails editor saves, so an unchanged count is left
	// alone. Scans recount often, mostly finding the same number.
	if _, err := r.Pool.Exec(ctx, `
		UPDATE library_collections
		SET item_count_cached = $1, item_count_cached_at = NOW()
		WHERE id = $2 AND collection_type = 'smart' AND query_definition = $3 AND item_count_cached IS DISTINCT FROM $1
	`, total, id, string(defJSON)); err != nil {
		return fmt.Errorf("update cache: %w", err)
	}
	return r.refreshPlayableCounts(ctx, id, defJSON, ceilings, total)
}

// refreshPlayableCounts stores how many of the total members the rules defJSON
// match a viewer with each of ceilings can open.
func (r *SmartCountRefresher) refreshPlayableCounts(ctx context.Context, id string, defJSON []byte, ceilings []string, total int) error {
	for _, quality := range ceilings {
		playable := total
		if smartDefinitionListsMovies(defJSON) {
			var err error
			if playable, err = r.countMatches(ctx, defJSON, AccessFilter{MaxPlaybackQuality: quality}); err != nil {
				return err
			}
		}
		// A concurrent edit can keep the same total while changing every
		// playable title. Only tag a count with the rule we actually ran.
		if _, err := r.Pool.Exec(ctx, `
			INSERT INTO library_collection_quality_counts AS kept (collection_id, quality, total, playable, rule_generation)
			SELECT id, $2, $3, $4, smart_rule_generation FROM library_collections
			WHERE id = $1 AND collection_type = 'smart' AND query_definition = $5
			ON CONFLICT (collection_id, quality) DO UPDATE
			SET total = EXCLUDED.total, playable = EXCLUDED.playable, rule_generation = EXCLUDED.rule_generation
			WHERE kept.rule_generation IS NULL OR kept.rule_generation <= EXCLUDED.rule_generation
		`, id, quality, total, playable, string(defJSON)); err != nil {
			return fmt.Errorf("update count by quality: %w", err)
		}
	}
	return nil
}

// countMatches counts the titles the rules defJSON match for access.
func (r *SmartCountRefresher) countMatches(ctx context.Context, defJSON []byte, access AccessFilter) (int, error) {
	def, err := ParseCatalogCollectionQueryDefinition(defJSON)
	if err != nil {
		return 0, fmt.Errorf("parse query_definition: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return r.Executor.Count(ctx, ApplySmartCollectionItemLimit(def.Normalize()), access)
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

// mayHoldMovies reports whether any of libraryIDs can hold movies. A library
// that is gone, or cannot be read, may have.
func (r *SmartCountRefresher) mayHoldMovies(ctx context.Context, libraryIDs []int) bool {
	rows, err := r.Pool.Query(ctx, `SELECT type FROM media_folders WHERE id = ANY($1)`, libraryIDs)
	if err != nil {
		return true
	}
	types, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return err != nil || len(types) < len(libraryIDs) || slices.ContainsFunc(types, func(libraryType string) bool {
		return librarykind.IsMovie(libraryType) || librarykind.IsMixed(libraryType)
	})
}

// smartDefinitionListsMovies reports whether a stored smart rule can match
// movies, the only titles a playback-quality ceiling hides.
func smartDefinitionListsMovies(defJSON []byte) bool {
	def, err := ParseCatalogCollectionQueryDefinition(defJSON)
	return err == nil && MediaScopeMatchesItemType(def.MediaScope, playableTypeMovie)
}

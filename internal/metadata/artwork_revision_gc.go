package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	artworkRevisionGCBatchSize = 10000
	artworkRevisionGCLease     = catalog.ArtworkRevisionLease
	// artworkRevisionDormantRecheck is how often the sweep starts another pass
	// over the parked (referenced) revisions. Displacement triggers are the fast
	// path; the sweep guarantees a reference that disappears through an
	// untriggered surface still becomes collectible eventually.
	artworkRevisionDormantRecheck = 24 * time.Hour
)

// ArtworkRevisionDeleter is the object-storage surface used by revision GC.
type ArtworkRevisionDeleter interface {
	Delete(context.Context, []string) (int, error)
}

// ArtworkRevisionGCStats summarizes one bounded cleanup pass.
type ArtworkRevisionGCStats struct {
	Claimed         int `json:"claimed"`
	Deleted         int `json:"deleted"`
	Referenced      int `json:"referenced"`
	Retried         int `json:"retried"`
	DormantChecked  int `json:"dormant_checked"`
	DormantRequeued int `json:"dormant_requeued"`
	Healed          int `json:"healed"`
}

// ArtworkRevisionGarbageCollector deletes unpublished or displaced immutable
// revisions only after their grace period and while no catalog surface
// references them. Work is leased with SKIP LOCKED so multiple workers are safe.
type ArtworkRevisionGarbageCollector struct {
	pool *pgxpool.Pool
	s3   ArtworkRevisionDeleter
}

func NewArtworkRevisionGarbageCollector(pool *pgxpool.Pool, s3 ArtworkRevisionDeleter) *ArtworkRevisionGarbageCollector {
	if pool == nil || s3 == nil {
		return nil
	}
	return &ArtworkRevisionGarbageCollector{pool: pool, s3: s3}
}

// Run processes one bounded batch. Failed deletions are retried with
// exponential backoff; an expired lease is recoverable by another worker.
func (g *ArtworkRevisionGarbageCollector) Run(ctx context.Context) (ArtworkRevisionGCStats, error) {
	stats := ArtworkRevisionGCStats{}
	if g == nil || g.pool == nil || g.s3 == nil {
		return stats, fmt.Errorf("artwork revision GC is not configured")
	}

	workerID := uuid.NewString()
	candidates, err := g.claim(ctx, workerID, artworkRevisionGCBatchSize)
	if err != nil {
		return stats, err
	}

	// Park referenced candidates with one batched reference check instead of a
	// per-candidate transaction. The batch below re-verifies under row locks
	// before deleting, so a stale answer from this pre-check can only cost
	// extra work, never a wrong deletion.
	due := candidates
	if len(candidates) > 0 {
		if referenced, refErr := g.referencedPaths(ctx, candidatePaths(candidates)); refErr == nil {
			var parked []int64
			due = due[:0]
			for _, candidate := range candidates {
				// Rows whose objects were already deleted must finish their
				// pending heal; a reference to them is broken, not live.
				if _, ok := referenced[candidate.originalPath]; ok && candidate.deletedAt == nil {
					parked = append(parked, candidate.id)
					continue
				}
				due = append(due, candidate)
			}
			if len(parked) > 0 {
				if parkErr := g.parkClaimed(ctx, parked, workerID); parkErr != nil {
					return stats, parkErr
				}
				stats.Referenced += len(parked)
			}
		} else {
			slog.WarnContext(ctx, "artwork revision GC: batched reference pre-check failed; falling back to per-candidate checks",
				"component", "metadata", "error", refErr)
		}
	}

	pendingHeals, batchStats, batchErr := g.processCandidatesToHeal(ctx, due, workerID)
	if batchErr != nil {
		stats.Claimed = len(candidates)
		var firstRetryErr error
		for _, candidate := range due {
			if retryErr := g.retry(ctx, candidate, workerID, batchErr); retryErr != nil && firstRetryErr == nil {
				firstRetryErr = retryErr
			}
			stats.Retried++
		}
		return stats, errors.Join(batchErr, firstRetryErr)
	}
	stats.Claimed = len(candidates)
	stats.Deleted = batchStats.Deleted
	stats.Referenced += batchStats.Referenced
	stats.Retried = batchStats.Retried
	stats.Healed = batchStats.Healed
	if len(pendingHeals) > 0 {
		healResult, healErr := g.finishPendingHeals(ctx, pendingHeals, workerID)
		if healErr != nil {
			stats.Deleted += len(healResult.finalizedIDs)
			stats.Healed += len(healResult.healedPaths)
			for _, pending := range pendingHeals {
				retried, retryErr := g.retryDeletedCandidate(ctx, pending, workerID, healErr)
				if retried {
					stats.Retried++
				}
				if retryErr != nil && err == nil {
					err = retryErr
				}
			}
		} else {
			stats.Deleted += len(healResult.finalizedIDs)
			stats.Healed += len(healResult.healedPaths)
			stats.Retried += len(healResult.rearmedIDs)
		}
	}

	checked, requeued, sweepErr := g.sweepDormant(ctx, artworkRevisionGCBatchSize)
	stats.DormantChecked = checked
	stats.DormantRequeued = requeued
	if err == nil {
		err = sweepErr
	}
	return stats, err
}

type artworkRevisionGCCandidate struct {
	id           int64
	originalPath string
	imageType    string
	// objectKeys is an exact list of the revision's objects, or empty, when
	// they are publishedKeys and whatever an upload since may have left.
	objectKeys    []string
	publishedKeys []string
	attemptCount  int
	deletedAt     *time.Time
}

type artworkRevisionGCPendingHeal struct {
	candidate    artworkRevisionGCCandidate
	originalPath string
}

type artworkRevisionGCHealResult struct {
	healedPaths  map[string]struct{}
	finalizedIDs map[int64]struct{}
	rearmedIDs   map[int64]struct{}
}

func newArtworkRevisionGCHealResult() artworkRevisionGCHealResult {
	return artworkRevisionGCHealResult{
		healedPaths:  make(map[string]struct{}),
		finalizedIDs: make(map[int64]struct{}),
		rearmedIDs:   make(map[int64]struct{}),
	}
}

func candidatePaths(candidates []artworkRevisionGCCandidate) []string {
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.originalPath)
	}
	return paths
}

func (g *ArtworkRevisionGarbageCollector) claim(ctx context.Context, workerID string, limit int) ([]artworkRevisionGCCandidate, error) {
	rows, err := g.pool.Query(ctx, `
		WITH due AS (
			SELECT id
			FROM artwork_revision_gc_candidates
			WHERE not_before <= NOW()
			  AND next_attempt_at <= NOW()
			  AND (locked_at IS NULL OR locked_at < NOW() - ($3 * interval '1 second'))
			ORDER BY next_attempt_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		)
		UPDATE artwork_revision_gc_candidates AS candidate
		SET locked_at = NOW(), locked_by = $2, updated_at = NOW()
		FROM due
		WHERE candidate.id = due.id
		RETURNING candidate.id, candidate.original_path, candidate.image_type, candidate.object_keys, COALESCE(candidate.published_keys, '{}'), candidate.attempt_count, candidate.deleted_at`,
		limit, workerID, int64(artworkRevisionGCLease/time.Second))
	if err != nil {
		return nil, fmt.Errorf("artwork revision GC: claim: %w", err)
	}
	defer rows.Close()

	var candidates []artworkRevisionGCCandidate
	for rows.Next() {
		var candidate artworkRevisionGCCandidate
		if err := rows.Scan(&candidate.id, &candidate.originalPath, &candidate.imageType, &candidate.objectKeys, &candidate.publishedKeys, &candidate.attemptCount, &candidate.deletedAt); err != nil {
			return nil, fmt.Errorf("artwork revision GC: scan claim: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork revision GC: claims: %w", err)
	}
	return candidates, nil
}

// parkClaimed releases claimed candidates back to the dormant state in one
// statement. Used when the batched pre-check already proved them referenced.
func (g *ArtworkRevisionGarbageCollector) parkClaimed(ctx context.Context, ids []int64, workerID string) error {
	_, err := g.pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET next_attempt_at = NULL,
			attempt_count = 0,
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			updated_at = NOW()
		WHERE id = ANY($1) AND locked_by = $2`, ids, workerID)
	if err != nil {
		return fmt.Errorf("artwork revision GC: park referenced revisions: %w", err)
	}
	return nil
}

// processCandidatesToHeal locks the current manifests before checking references
// and deleting objects in one storage call. Re-caching must wait until deletion
// and the durable tombstones commit.
func (g *ArtworkRevisionGarbageCollector) processCandidatesToHeal(
	ctx context.Context,
	candidates []artworkRevisionGCCandidate,
	workerID string,
) ([]artworkRevisionGCPendingHeal, ArtworkRevisionGCStats, error) {
	stats := ArtworkRevisionGCStats{}
	if len(candidates) == 0 {
		return nil, stats, nil
	}
	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return nil, stats, fmt.Errorf("artwork revision GC: begin deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ids := make([]int64, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.id)
	}
	rows, err := tx.Query(ctx, `
		SELECT id, original_path, image_type, object_keys, COALESCE(published_keys, '{}'), attempt_count, deleted_at
		FROM artwork_revision_gc_candidates
		WHERE id = ANY($1) AND locked_by = $2
		ORDER BY id
		FOR UPDATE`, ids, workerID)
	if err != nil {
		return nil, stats, fmt.Errorf("artwork revision GC: lock candidates: %w", err)
	}
	locked, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (artworkRevisionGCCandidate, error) {
		var candidate artworkRevisionGCCandidate
		err := row.Scan(&candidate.id, &candidate.originalPath, &candidate.imageType,
			&candidate.objectKeys, &candidate.publishedKeys, &candidate.attemptCount, &candidate.deletedAt)
		return candidate, err
	})
	if err != nil {
		return nil, stats, fmt.Errorf("artwork revision GC: read locked candidates: %w", err)
	}
	referenced, err := referencedArtworkPaths(ctx, tx, candidatePaths(locked))
	if err != nil {
		return nil, stats, err
	}

	var parked, deletedIDs []int64
	var keys []string
	pending := make([]artworkRevisionGCPendingHeal, 0, len(locked))
	for _, candidate := range locked {
		if _, live := referenced[candidate.originalPath]; live && candidate.deletedAt == nil {
			parked = append(parked, candidate.id)
			continue
		}
		objectKeys := candidate.objectKeys
		if len(objectKeys) == 0 {
			objectKeys = artworkkey.ObjectKeys(candidate.originalPath, candidate.imageType)
			for _, key := range candidate.publishedKeys {
				if !slices.Contains(objectKeys, key) {
					objectKeys = append(objectKeys, key)
				}
			}
		}
		candidate.objectKeys = objectKeys
		keys = append(keys, objectKeys...)
		deletedIDs = append(deletedIDs, candidate.id)
		pending = append(pending, artworkRevisionGCPendingHeal{
			candidate: candidate, originalPath: candidate.originalPath,
		})
	}
	if len(parked) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE artwork_revision_gc_candidates
			SET next_attempt_at = NULL, attempt_count = 0, locked_at = NULL,
				locked_by = '', last_error = '', updated_at = NOW()
			WHERE id = ANY($1) AND locked_by = $2`, parked, workerID); err != nil {
			return nil, stats, fmt.Errorf("artwork revision GC: park referenced revisions: %w", err)
		}
	}
	var deleteErr error
	if len(keys) > 0 {
		count, err := g.s3.Delete(ctx, keys)
		deleteErr = err
		if err == nil && count != len(keys) {
			deleteErr = fmt.Errorf("deleted %d of %d artwork objects", count, len(keys))
		}
	}
	// A partial response cannot identify which objects disappeared. Persist
	// every attempted revision so retries cannot park a broken reference.
	// Cancellation also needs a bounded opportunity to commit these tombstones.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if len(deletedIDs) > 0 {
		if _, err := tx.Exec(persistCtx, `
			UPDATE artwork_revision_gc_candidates
			SET deleted_at = COALESCE(deleted_at, NOW()), locked_at = NOW(), updated_at = NOW()
			WHERE id = ANY($1) AND locked_by = $2`, deletedIDs, workerID); err != nil {
			return nil, ArtworkRevisionGCStats{}, errors.Join(deleteErr, err)
		}
	}
	if err := tx.Commit(persistCtx); err != nil {
		return nil, ArtworkRevisionGCStats{}, errors.Join(deleteErr, err)
	}
	if deleteErr != nil {
		return nil, stats, deleteErr
	}
	stats.Referenced = len(parked)
	return pending, stats, nil
}

// finishPendingHeals uses one guarded, batched reference sweep to finalize the
// normal unreferenced paths immediately. Only survivors that raced back into
// use need the legacy one-path surface healing. Each required surface update
// stays in its own short transaction before one bounded confirmation sweep.
// Run caps the interval between object deletion and this guard at the fixed
// artworkRevisionGCBatchSize rather than accumulating an unbounded work list.
func (g *ArtworkRevisionGarbageCollector) finishPendingHeals(
	ctx context.Context,
	pending []artworkRevisionGCPendingHeal,
	workerID string,
) (artworkRevisionGCHealResult, error) {
	result := newArtworkRevisionGCHealResult()
	if len(pending) == 0 {
		return result, nil
	}

	ids := make([]int64, 0, len(pending))
	paths := make([]string, 0, len(pending))
	for _, item := range pending {
		ids = append(ids, item.candidate.id)
		paths = append(paths, item.originalPath)
	}
	finalizedIDs, rearmedIDs, err := g.finalizePendingHeals(ctx, ids, paths, workerID, false)
	if err != nil {
		return result, err
	}
	result.finalizedIDs = finalizedIDs

	// Heal paths that the finalization snapshot proved are still referenced,
	// then confirm once. A continuously changing path remains durably rearmed
	// instead of making this background task spin without a bound.
	if len(rearmedIDs) > 0 {
		survivors := make([]artworkRevisionGCPendingHeal, 0, len(rearmedIDs))
		for _, item := range pending {
			if _, ok := rearmedIDs[item.candidate.id]; ok {
				survivors = append(survivors, item)
			}
		}
		healedPaths, healErr := g.healDeletedReferences(ctx, g.pool, survivors, workerID)
		for path := range healedPaths {
			result.healedPaths[path] = struct{}{}
		}
		if healErr != nil {
			return result, fmt.Errorf("artwork revision GC: post-delete heal: %w", healErr)
		}
		survivorIDs := make([]int64, 0, len(survivors))
		survivorPaths := make([]string, 0, len(survivors))
		for _, item := range survivors {
			survivorIDs = append(survivorIDs, item.candidate.id)
			survivorPaths = append(survivorPaths, item.originalPath)
		}
		secondFinalized, secondRearmed, secondErr := g.finalizePendingHeals(
			ctx, survivorIDs, survivorPaths, workerID, true,
		)
		if secondErr != nil {
			return result, secondErr
		}
		for id := range secondFinalized {
			result.finalizedIDs[id] = struct{}{}
		}
		rearmedIDs = secondRearmed
	}
	result.rearmedIDs = rearmedIDs
	for path := range result.healedPaths {
		slog.WarnContext(ctx, "artwork revision GC: deleted revision was re-referenced concurrently; reset rows for re-cache",
			"component", "metadata", "original_path", path)
	}
	return result, nil
}

// artworkReferenceUnionSQL selects the paths in pathsParameter that any sweep
// surface references.
func artworkReferenceUnionSQL(pathsParameter string) string {
	surfaces := artworkSweepSurfaces()
	parts := make([]string, 0, len(surfaces))
	for _, surface := range surfaces {
		parts = append(parts, artworkReferenceSQL(surface, pathsParameter))
	}
	return strings.Join(parts, " UNION ALL ")
}

// artworkReferenceSQL selects the paths in pathsParameter that one surface
// references. Excluding the empty string matches the partial indexes on columns
// that hold it when empty and implies the IS NOT NULL predicate of the others,
// so every surface can use its path index even under a generic plan.
func artworkReferenceSQL(surface artworkSweepSurface, pathsParameter string) string {
	return fmt.Sprintf("SELECT %s AS path FROM %s WHERE %s = ANY(%s) AND %s <> ''",
		surface.pathCol, surface.table, surface.pathCol, pathsParameter, surface.pathCol)
}

// referencedPaths returns the subset of paths referenced by any catalog
// surface, using one query per run instead of one per candidate.
func (g *ArtworkRevisionGarbageCollector) referencedPaths(ctx context.Context, paths []string) (map[string]struct{}, error) {
	return referencedArtworkPaths(ctx, g.pool, paths)
}

func referencedArtworkPaths(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, paths []string) (map[string]struct{}, error) {
	referenced := make(map[string]struct{})
	if len(paths) == 0 {
		return referenced, nil
	}
	rows, err := q.Query(ctx, "SELECT DISTINCT path FROM ("+artworkReferenceUnionSQL("$1")+") refs", paths)
	if err != nil {
		return nil, fmt.Errorf("artwork revision GC: batch reference check: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("artwork revision GC: scan reference: %w", err)
		}
		referenced[path] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork revision GC: references: %w", err)
	}
	return referenced, nil
}

// sweepDormant re-verifies a bounded batch of parked revisions whose last
// change is older than the recheck interval, re-arming any that lost every
// reference through a surface without a displacement trigger. A persisted
// keyset cursor walks the parked rows in id order, so a still referenced row
// is read once per cycle but never rewritten. A new cycle starts at most once
// per recheck interval and covers only rows that last changed before it
// started, so rows that keep maturing above the cursor cannot hold it open.
func (g *ArtworkRevisionGarbageCollector) sweepDormant(ctx context.Context, limit int) (checked, requeued int, err error) {
	var afterID int64
	var cycleDue bool
	var cycleStartedAt *time.Time
	err = g.pool.QueryRow(ctx, `
		SELECT after_id, cycle_started_at <= NOW() - ($1 * interval '1 second'),
			CASE WHEN after_id > 0 THEN cycle_started_at END
		FROM artwork_revision_gc_dormant_cursor`,
		int64(artworkRevisionDormantRecheck/time.Second)).Scan(&afterID, &cycleDue, &cycleStartedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		afterID, cycleDue, cycleStartedAt, err = 0, true, nil, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("artwork revision GC: read dormant cursor: %w", err)
	}
	if afterID == 0 && !cycleDue {
		return 0, 0, nil
	}

	rows, err := g.pool.Query(ctx, `
		SELECT id, original_path
		FROM artwork_revision_gc_candidates
		WHERE next_attempt_at IS NULL AND id > $1
		  AND updated_at < LEAST(NOW() - ($3 * interval '1 second'), $4::timestamptz)
		ORDER BY id
		LIMIT $2`, afterID, limit, int64(artworkRevisionDormantRecheck/time.Second), cycleStartedAt)
	if err != nil {
		return 0, 0, fmt.Errorf("artwork revision GC: list dormant revisions: %w", err)
	}
	defer rows.Close()

	ids := make(map[string][]int64)
	var paths []string
	var checkedIDs []int64
	lastID := afterID
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return 0, 0, fmt.Errorf("artwork revision GC: scan dormant revision: %w", err)
		}
		if _, ok := ids[path]; !ok {
			paths = append(paths, path)
		}
		ids[path] = append(ids[path], id)
		checkedIDs = append(checkedIDs, id)
		lastID = id
		checked++
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("artwork revision GC: dormant revisions: %w", err)
	}

	if checked > 0 {
		referenced, err := g.referencedPaths(ctx, paths)
		if err != nil {
			return checked, 0, err
		}
		var requeue []int64
		for path, pathIDs := range ids {
			if _, ok := referenced[path]; !ok {
				requeue = append(requeue, pathIDs...)
			}
		}
		if len(requeue) > 0 {
			// A row that changed since it was read is being stored or
			// published again and waits for the next cycle.
			tag, err := g.pool.Exec(ctx, `
				UPDATE artwork_revision_gc_candidates
				SET next_attempt_at = GREATEST(not_before, NOW()),
					updated_at = NOW()
				WHERE id = ANY($1) AND next_attempt_at IS NULL
				  AND updated_at < NOW() - ($2 * interval '1 second')`,
				requeue, int64(artworkRevisionDormantRecheck/time.Second))
			if err != nil {
				return checked, 0, fmt.Errorf("artwork revision GC: requeue dormant revisions: %w", err)
			}
			requeued = int(tag.RowsAffected())
		}
	}

	// A short batch ends the cycle. The cursor only moves from the position
	// this sweep read, so a concurrent sweep of the same batch is harmless.
	nextID := lastID
	if checked < limit {
		nextID = 0
	}
	if _, err := g.pool.Exec(ctx, `
		INSERT INTO artwork_revision_gc_dormant_cursor AS c (singleton, after_id, cycle_started_at, updated_at)
		VALUES (true, $2, NOW(), NOW())
		ON CONFLICT (singleton) DO UPDATE SET
			after_id = EXCLUDED.after_id,
			cycle_started_at = CASE WHEN c.after_id = 0 THEN NOW() ELSE c.cycle_started_at END,
			updated_at = NOW()
		WHERE c.after_id = $1`, afterID, nextID); err != nil {
		return checked, requeued, fmt.Errorf("artwork revision GC: advance dormant cursor: %w", err)
	}
	// Last, so that a failure here never holds back the sweep.
	return checked, requeued, g.dropDuplicateKeyLists(ctx, checkedIDs)
}

// duplicateKeyListBatchSize is how many rows dropDuplicateKeyLists locks at
// once. A publication of one of them waits for the batch.
const duplicateKeyListBatchSize = 500

// dropDuplicateKeyLists clears object_keys on the parked revisions among ids
// whose published_keys is the same list, as rows tracked before the list was
// stored once are. The dormant sweep passes the rows it checked, and it covers
// every parked row in time, so this needs no cursor of its own. updated_at
// stays: the sweep reads it as the time of the revision's last change.
//
// Builds from before then read object_keys alone to tell whether artwork needs
// the current image sizes. That only matters while the size backfill runs, so
// rows wait until it is complete.
//
// A row in use is skipped until the next cycle: waiting for it while holding
// others can deadlock with a transaction that publishes several revisions.
func (g *ArtworkRevisionGarbageCollector) dropDuplicateKeyLists(ctx context.Context, ids []int64) error {
	for batch := range slices.Chunk(ids, duplicateKeyListBatchSize) {
		if _, err := g.pool.Exec(ctx, `
			WITH duplicates AS (
				SELECT id
				FROM artwork_revision_gc_candidates
				WHERE id = ANY($1)
				  AND next_attempt_at IS NULL AND deleted_at IS NULL
				  AND image_type <> '' AND cardinality(object_keys) > 0 AND object_keys = published_keys
				  AND EXISTS (SELECT 1 FROM image_ladder_backfill_state WHERE backfilled_version >= $2)
				ORDER BY id
				FOR UPDATE SKIP LOCKED
			)
			UPDATE artwork_revision_gc_candidates AS candidate
			SET object_keys = '{}'
			FROM duplicates
			WHERE candidate.id = duplicates.id`,
			batch, artworkkey.LadderVersion); err != nil {
			return fmt.Errorf("artwork revision GC: drop duplicate key lists: %w", err)
		}
	}
	return nil
}

type artworkRevisionGCTransactionBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

func artworkRevisionGCHealingSQL(surface artworkSweepSurface, set, predicate string) string {
	return fmt.Sprintf(`UPDATE %s AS target
		SET %s
		FROM artwork_revision_gc_candidates AS candidate
		WHERE target.%s = $1
		  AND candidate.id = $2
		  AND candidate.original_path = $1
		  AND candidate.deleted_at IS NOT NULL
		  AND candidate.locked_by IN ('', $3)
		  AND %s`, surface.table, set, surface.pathCol, predicate)
}

func healArtworkRevisionRows(
	ctx context.Context,
	db artworkRevisionGCTransactionBeginner,
	surface artworkSweepSurface,
	query string,
	pending artworkRevisionGCPendingHeal,
	workerID string,
	healed map[string]struct{},
) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("artwork revision GC: begin heal %s: %w", surface.name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, query, pending.originalPath, pending.candidate.id, workerID)
	if err != nil {
		return fmt.Errorf("artwork revision GC: heal %s: %w", surface.name, err)
	}
	healedRows := tag.RowsAffected()
	if healedRows > 0 {
		tag, err = tx.Exec(ctx, `
			UPDATE artwork_revision_gc_candidates AS candidate
			SET not_before = LEAST(candidate.not_before, NOW()),
				next_attempt_at = NOW(),
				locked_at = NOW(),
				locked_by = $3,
				updated_at = NOW()
			WHERE candidate.id = $1
			  AND candidate.original_path = $2
			  AND candidate.deleted_at IS NOT NULL
			  AND candidate.locked_by IN ('', $3)`, pending.candidate.id, pending.originalPath, workerID)
		if err != nil {
			return fmt.Errorf("artwork revision GC: restore %s heal lease: %w", surface.name, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("artwork revision GC: restore %s heal lease: candidate changed concurrently", surface.name)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("artwork revision GC: commit heal %s: %w", surface.name, err)
	}
	if healedRows > 0 {
		healed[pending.originalPath] = struct{}{}
	}
	return nil
}

// healDeletedReferences repairs paths that the guarded finalization sweep just
// proved are still referenced. The common path never calls this function.
// Exceptional paths are healed one at a time to retain the previous lock
// width: rows with a re-downloadable source are repointed; the rest are cleared.
func (g *ArtworkRevisionGarbageCollector) healDeletedReferences(
	ctx context.Context,
	db artworkRevisionGCTransactionBeginner,
	pending []artworkRevisionGCPendingHeal,
	workerID string,
) (map[string]struct{}, error) {
	healed := make(map[string]struct{})
	if len(pending) == 0 {
		return healed, nil
	}
	for _, item := range pending {
		for _, surface := range artworkSweepSurfaces() {
			if surface.sourceCol != "" {
				resetSQL := artworkRevisionGCHealingSQL(surface, surface.resetSet(), surface.remoteSourcePredicate())
				if err := healArtworkRevisionRows(ctx, db, surface, resetSQL, item, workerID, healed); err != nil {
					return healed, err
				}
			}
			clearSQL := artworkRevisionGCHealingSQL(surface, surface.clearSet, "NOT ("+surface.remoteSourcePredicate()+")")
			if err := healArtworkRevisionRows(ctx, db, surface, clearSQL, item, workerID, healed); err != nil {
				return healed, err
			}
		}
	}
	return healed, nil
}

func artworkRevisionGCFinalizeSQL() string {
	return `
		WITH referenced AS MATERIALIZED (` + artworkReferenceUnionSQL("$2") + `)
		DELETE FROM artwork_revision_gc_candidates AS candidate
		USING unnest($1::bigint[], $2::text[]) AS deleted(candidate_id, original_path)
		WHERE candidate.id = deleted.candidate_id
		  AND candidate.original_path = deleted.original_path
		  AND candidate.deleted_at IS NOT NULL
		  AND candidate.locked_by IN ('', $3)
		  AND NOT EXISTS (
			SELECT 1 FROM referenced WHERE referenced.path = deleted.original_path
		  )
		RETURNING candidate.id`
}

func (g *ArtworkRevisionGarbageCollector) finalizePendingHeals(
	ctx context.Context,
	candidateIDs []int64,
	originalPaths []string,
	workerID string,
	releaseSurvivors bool,
) (map[int64]struct{}, map[int64]struct{}, error) {
	finalizedIDs := make(map[int64]struct{})
	rearmedIDs := make(map[int64]struct{})
	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("artwork revision GC: begin finish: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, artworkRevisionGCFinalizeSQL(), candidateIDs, originalPaths, workerID)
	if err != nil {
		return nil, nil, fmt.Errorf("artwork revision GC: finish: %w", err)
	}
	for rows.Next() {
		var candidateID int64
		if err := rows.Scan(&candidateID); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("artwork revision GC: scan finished candidate: %w", err)
		}
		finalizedIDs[candidateID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("artwork revision GC: finished candidates: %w", err)
	}
	rows.Close()

	rows, err = tx.Query(ctx, `
		UPDATE artwork_revision_gc_candidates AS candidate
		SET not_before = LEAST(candidate.not_before, NOW()),
			next_attempt_at = NOW(),
			locked_at = CASE WHEN $4 THEN NULL ELSE NOW() END,
			locked_by = CASE WHEN $4 THEN '' ELSE $3 END,
			updated_at = NOW()
		FROM unnest($1::bigint[], $2::text[]) AS pending(candidate_id, original_path)
		WHERE candidate.id = pending.candidate_id
		  AND candidate.original_path = pending.original_path
		  AND candidate.deleted_at IS NOT NULL
		  AND candidate.locked_by IN ('', $3)
		RETURNING candidate.id`, candidateIDs, originalPaths, workerID, releaseSurvivors)
	if err != nil {
		return nil, nil, fmt.Errorf("artwork revision GC: rearm unfinished heals: %w", err)
	}
	for rows.Next() {
		var candidateID int64
		if err := rows.Scan(&candidateID); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("artwork revision GC: scan rearmed heal: %w", err)
		}
		rearmedIDs[candidateID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("artwork revision GC: rearmed heals: %w", err)
	}
	rows.Close()

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("artwork revision GC: commit finish: %w", err)
	}
	return finalizedIDs, rearmedIDs, nil
}

func (g *ArtworkRevisionGarbageCollector) retry(ctx context.Context, candidate artworkRevisionGCCandidate, workerID string, cause error) error {
	return retryArtworkRevisionCandidate(ctx, g.pool, candidate, workerID, cause)
}

func retryArtworkRevisionCandidate(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, candidate artworkRevisionGCCandidate, workerID string, cause error) error {
	delay := time.Minute << min(candidate.attemptCount, 10)
	_, err := q.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET attempt_count = attempt_count + 1,
			next_attempt_at = NOW() + ($3 * interval '1 second'),
			locked_at = NULL,
			locked_by = '',
			last_error = $4,
			updated_at = NOW()
		WHERE id = $1 AND locked_by = $2`, candidate.id, workerID, int64(delay/time.Second), cause.Error())
	if err != nil {
		return fmt.Errorf("artwork revision GC: schedule retry: %w", err)
	}
	return nil
}

// retryDeletedCandidate repairs the lease changes made by displacement
// triggers during a partially completed heal. It may reclaim an unlocked
// tombstone from this same batch, but never steals one from another worker or
// a true retrack (which clears deleted_at).
func (g *ArtworkRevisionGarbageCollector) retryDeletedCandidate(
	ctx context.Context,
	pending artworkRevisionGCPendingHeal,
	workerID string,
	cause error,
) (bool, error) {
	delay := time.Minute << min(pending.candidate.attemptCount, 10)
	tag, err := g.pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET not_before = LEAST(not_before, NOW()),
			attempt_count = attempt_count + 1,
			next_attempt_at = NOW() + ($4 * interval '1 second'),
			locked_at = NULL,
			locked_by = '',
			last_error = $5,
			updated_at = NOW()
		WHERE id = $1
		  AND original_path = $2
		  AND deleted_at IS NOT NULL
		  AND locked_by IN ('', $3)`, pending.candidate.id, pending.originalPath, workerID,
		int64(delay/time.Second), cause.Error())
	if err != nil {
		return false, fmt.Errorf("artwork revision GC: schedule heal retry: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s ArtworkRevisionGCStats) JSON() []byte {
	data, _ := json.Marshal(s)
	return data
}

package scanqueue

import (
	"context"
	"fmt"
	"time"
)

// TriggerAutoscan is the trigger of scan runs queued for an autoscan event.
const TriggerAutoscan = "autoscan"

// PruneCutoffs are the oldest request times a finished scan run may have and
// still be kept. Autoscan runs are listed in Admin > Autoscan > Scans and
// follow the autoscan event retention; every other run follows the task
// history retention.
type PruneCutoffs struct {
	Autoscan time.Time
	Other    time.Time
}

// PruneResult describes one bounded scan run cleanup. It is persisted
// verbatim as the cleanup step's result data.
type PruneResult struct {
	Deleted      int64 `json:"deleted"`
	LimitReached bool  `json:"limit_reached"`
}

// prunableRunsSQL selects finished runs requested before their cutoff, oldest
// first, from idx_scan_runs_active_lookup. Accepted and running runs are never
// selected. A run still linked to an autoscan event stays until the event is
// pruned, so the event's change log keeps naming its runs; the foreign key then
// clears the link and a later cleanup removes the run. A later event whose
// change joined a run another event started names that run in its change log
// alone, with no link, so a run named in any retained change log stays too.
// The named ids are read once per statement.
const prunableRunsSQL = `
	SELECT id
	FROM scan_runs
	WHERE status IN ('completed', 'failed', 'cancelled')
	  AND autoscan_event_id IS NULL
	  AND requested_at < CASE WHEN trigger = $3 THEN $1::timestamptz ELSE $2::timestamptz END
	  AND id NOT IN (
		SELECT change->>'scan_run_id'
		FROM autoscan_events, jsonb_array_elements(change_log) AS change
		WHERE change ? 'scan_run_id'
	  )
	ORDER BY requested_at`

// PruneFinished deletes finished scan runs older than their cutoff, at most
// batchSize rows per statement and maxBatches statements per call, so a large
// backlog never holds one long transaction. Files and episode memberships
// first seen by a deleted run keep their first-seen time; the foreign keys
// clear only their run id, which the scanner already treats as unknown. The
// database maintenance task's advisory lock keeps it to one server at a time.
func (r *Repository) PruneFinished(ctx context.Context, cutoffs PruneCutoffs, batchSize, maxBatches int) (PruneResult, error) {
	var result PruneResult
	for batch := 0; batch < maxBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		tag, err := r.pool.Exec(ctx, `
			DELETE FROM scan_runs
			WHERE id IN (`+prunableRunsSQL+` LIMIT $4)`,
			cutoffs.Autoscan, cutoffs.Other, TriggerAutoscan, batchSize,
		)
		if err != nil {
			return result, fmt.Errorf("prune scan runs: %w", err)
		}
		result.Deleted += tag.RowsAffected()
		if tag.RowsAffected() < int64(batchSize) {
			return result, nil
		}
	}
	// The budget ran out on a full batch. Only report the cap when work
	// remains, so a backlog that is an exact multiple of batchSize does not
	// look like a truncated run.
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (`+prunableRunsSQL+` LIMIT 1)`,
		cutoffs.Autoscan, cutoffs.Other, TriggerAutoscan,
	).Scan(&result.LimitReached); err != nil {
		return result, fmt.Errorf("check remaining scan runs: %w", err)
	}
	return result, nil
}

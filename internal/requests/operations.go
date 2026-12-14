package requests

import "context"

// Only the winner can call Submit. A worker that finds sending after a crash
// must use GetStatus, even if the previous worker left no external ID.
func (r *Repository) beginDispatch(ctx context.Context, t Target) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE media_request_targets t
 SET dispatch='sending',attempt=attempt+1,updated_at=now(),retry_after=NULL
 WHERE id=$1 AND operation_key=$2 AND dispatch='prepared' AND attempt=$3 AND (retry_after IS NULL OR retry_after<=now())
 AND (NOT (job ? 'integration_revision') OR EXISTS (
 SELECT 1 FROM request_integrations i WHERE i.id=t.integration_id AND i.enabled
 AND i.revision=(t.job->>'integration_revision')::bigint))
 AND EXISTS (SELECT 1 FROM media_requests m WHERE m.id=t.request_id AND m.outcome='active')`, t.ID, t.OperationKey, t.Attempt)
	if err != nil || tag.RowsAffected() == 1 {
		return tag.RowsAffected() == 1, err
	}
	var stale bool
	err = r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_request_targets t
 WHERE id=$1 AND operation_key=$2 AND dispatch='prepared' AND attempt=$3 AND job ? 'integration_revision'
 AND NOT EXISTS (SELECT 1 FROM request_integrations i WHERE i.id=t.integration_id AND i.enabled AND i.revision=(t.job->>'integration_revision')::bigint))`, t.ID, t.OperationKey, t.Attempt).Scan(&stale)
	if stale {
		return false, ErrStaleRevision
	}
	return false, err
}

func (r *Repository) observeOperation(ctx context.Context, t Target, dispatch string, status Status, ref, message string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT id FROM media_requests WHERE id=$1 FOR UPDATE`, t.RequestID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets SET dispatch=$1,status=$2,
 external_id=COALESCE(NULLIF($3,''),external_id),last_error=$4,updated_at=now()
 WHERE id=$5 AND operation_key=$6 AND dispatch=$7 AND attempt=$8 AND status=$9
 AND (external_id='' OR $3='' OR external_id=$3)`, dispatch, status, ref, message, t.ID, t.OperationKey, t.Dispatch, t.Attempt, t.Status)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if _, err = r.recomputeAggregate(ctx, tx, t.RequestID, Viewer{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// A retryable result proves that the write was not accepted. An absent
// acknowledgement never takes this path. Preserve the same operation key.
func (r *Repository) deferOperation(ctx context.Context, t Target, delay uint32) error {
	_, err := r.pool.Exec(ctx, `UPDATE media_request_targets SET dispatch='prepared',
 retry_after=now()+make_interval(secs=>$4),updated_at=now(),
 previous_attempts=previous_attempts||jsonb_build_object('attempt',attempt,'outcome','retryable','at',now())
 WHERE id=$1 AND operation_key=$2 AND dispatch='sending' AND attempt=$3 AND status='queued'`,
		t.ID, t.OperationKey, t.Attempt, max(30, delay))
	return err
}

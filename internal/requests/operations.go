package requests

import "context"

// Only the winner can call Submit. A worker that finds sending after a crash
// must use GetStatus, even if the previous worker left no external ID.
func (r *Repository) beginDispatch(ctx context.Context, t Target) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE media_request_targets t
 SET dispatch='sending',attempt=attempt+1,updated_at=now()
 WHERE id=$1 AND operation_key=$2 AND dispatch='prepared' AND attempt=$3
 AND EXISTS (SELECT 1 FROM media_requests m WHERE m.id=t.request_id AND m.outcome='active')`, t.ID, t.OperationKey, t.Attempt)
	return tag.RowsAffected() == 1, err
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

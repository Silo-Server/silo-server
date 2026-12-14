package requests

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/jackc/pgx/v5"
)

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
	var clearProgress string
	if status == StatusCompleted || status == StatusFailed {
		clearProgress = ", " + clearTargetDownload
	}
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets SET dispatch=$1,status=$2,
 external_id=COALESCE(NULLIF($3,''),external_id),last_error=$4,updated_at=now()`+clearProgress+`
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

func (r *Repository) unavailableDestination(ctx context.Context, t Target) error {
	const reason = "The original request destination is disabled or has changed."
	if t.Dispatch == dispatchPrepared {
		// The guarded transition loses if another worker has begun sending.
		return r.observeOperation(ctx, t, dispatchRejected, StatusFailed, "", reason)
	}
	return r.holdOrder(ctx, t, reason)
}

// A retry reuses the saved job. Lock its destination against removal until
// the prepared targets are visible to the integration deletion guard.
func validateOrderRetry(ctx context.Context, tx pgx.Tx, req *Request) error {
	rows, err := tx.Query(ctx, `SELECT t.job, coalesce(i.enabled,false), i.installation_id,
		coalesce(i.revision,0), coalesce(i.plugin_id,''), coalesce(i.capability_id,''),
		coalesce(i.base_url,''), i.supported_media_types, coalesce(r.revision,0),
		ARRAY(SELECT coalesce((SELECT revision FROM request_routing WHERE id),0)
		      UNION ALL SELECT revision FROM request_routes WHERE enabled AND media_type=$2 ORDER BY 1)
		FROM media_request_targets t
		LEFT JOIN LATERAL (
			SELECT * FROM request_integrations WHERE id=t.integration_id FOR SHARE
		) i ON true
		LEFT JOIN request_routes r ON r.id=t.route_id AND r.enabled
		WHERE t.request_id=$1 AND t.dispatch IN ('rejected','prepared')`, req.ID, req.MediaType)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var in Integration
		var revision int64
		var revisions []int64
		if err := rows.Scan(&raw, &in.Enabled, &in.InstallationID, &in.Revision, &in.PluginID, &in.CapabilityID, &in.BaseURL, &in.SupportedMediaTypes, &revision, &revisions); err != nil {
			return err
		}
		var job plannedJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return err
		}
		if len(job.RoutingRevisions) > 0 && !slices.Equal(job.RoutingRevisions, revisions) {
			return errOrderPlanChanged
		}
		if !job.matchesDestination(&in, req.MediaType, dispatchPrepared) || (job.RouteRevision > 0 && job.RouteRevision != revision) {
			return errOrderPlanChanged
		}
	}
	return rows.Err()
}

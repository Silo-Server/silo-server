package requests

import (
	"context"
	"slices"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/jackc/pgx/v5"
)

// Compare the entire routing snapshot at the write, including rules with
// higher priority than the one that originally selected this order.
// Mode markers must match fulfillContext.routingRevisions.
const routingRevisionsSQL = `ARRAY(SELECT CASE WHEN EXISTS (
    SELECT 1 FROM request_routing WHERE id AND mode='standard'
) THEN -1 ELSE 0 END
	UNION ALL SELECT revision FROM request_routes WHERE enabled AND media_type=m.media_type ORDER BY 1)`

const currentOrderBinding = `(NOT (t.job ? 'integration_revision') OR EXISTS (
 SELECT 1 FROM request_integrations i WHERE i.id=t.integration_id AND i.enabled
 AND i.revision=(t.job->>'integration_revision')::bigint))
 AND (NOT (t.job ? 'routing_revisions') OR t.job->'routing_revisions'=to_jsonb(` + routingRevisionsSQL + `))`

// CanWithdrawPrepared requires every order to be untouched. A provider
// retry also looks prepared, but has already crossed the dispatch boundary.
func (r Request) CanWithdrawPrepared() bool {
	if r.Outcome != OutcomeActive || r.Status != StatusQueued || r.ExternalID != "" || len(r.Targets) == 0 {
		return false
	}
	for _, t := range r.Targets {
		if t.OperationKey == "" || t.Status != StatusQueued || t.Dispatch != dispatchPrepared || t.Attempt != 0 || t.ExternalID != "" {
			return false
		}
	}
	return true
}

// Only the winner can call Submit. A worker that finds sending after a crash
// must use GetStatus, even if the previous worker left no external ID.
func (r *Repository) beginDispatch(ctx context.Context, t Target) (bool, error) {
	tag, err := r.pool.Exec(ctx, `WITH active_request AS MATERIALIZED (
 SELECT id,media_type FROM media_requests WHERE id=$4 AND outcome='active' FOR UPDATE
 )
 UPDATE media_request_targets t
 SET dispatch='sending',attempt=attempt+1,updated_at=now(),retry_after=NULL
 FROM active_request m
 WHERE t.id=$1 AND t.operation_key=$2 AND t.dispatch='prepared' AND t.attempt=$3 AND (t.retry_after IS NULL OR t.retry_after<=now())
 AND m.id=t.request_id AND `+currentOrderBinding, t.ID, t.OperationKey, t.Attempt, t.RequestID)
	if err != nil || tag.RowsAffected() == 1 {
		return tag.RowsAffected() == 1, err
	}
	var stale bool
	err = r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_request_targets t
 JOIN media_requests m ON m.id=t.request_id
 WHERE t.id=$1 AND t.operation_key=$2 AND t.dispatch='prepared' AND t.attempt=$3
 AND NOT (`+currentOrderBinding+`))`, t.ID, t.OperationKey, t.Attempt).Scan(&stale)
	if stale {
		return false, ErrStaleRevision
	}
	return false, err
}

func (r *Repository) observeOperation(ctx context.Context, t Target, dispatch string, status Status, ref, message string) error {
	return r.observeOrderProgress(ctx, t, dispatch, status, ref, message, nil, "")
}

const dispatchVerified = "verified"

type orderObservation struct {
	dispatch string
	status   Status
	ref      string
	message  string
	progress *DownloadProgress
	reuse    string
	present  []string
	missing  []Target
}

// A file can disappear between scans. Reopen only previously verified
// siblings from this snapshot and keep their provider references for lookup.
// Only unsent work can return to prepared. A retry deadline survives
// verification and is cleared by the next successful dispatch claim.
func (r *Repository) verifyDeliveredOrder(ctx context.Context, req Request, t Target, delivered map[string]bool) error {
	if !delivered[t.OperationKey] {
		return ErrInvalidState
	}
	obs := orderObservation{dispatch: dispatchVerified, status: StatusCompleted, ref: t.ExternalID, present: []string{t.OperationKey}}
	if t.Optional {
		// A late optional delivery cannot reopen a completed request.
		return r.recordOrder(ctx, t, obs)
	}
	for _, sibling := range req.Targets {
		if sibling.OperationKey == t.OperationKey || sibling.Closed || sibling.Optional {
			continue
		}
		if found, checked := delivered[sibling.OperationKey]; found {
			obs.present = append(obs.present, sibling.OperationKey)
		} else if checked && sibling.Dispatch == dispatchVerified {
			obs.missing = append(obs.missing, sibling)
		}
	}
	return r.recordOrder(ctx, t, obs)
}

func (r *Repository) observeOrderProgress(ctx context.Context, t Target, dispatch string, status Status, ref, message string, progress *DownloadProgress, reuse string) error {
	return r.recordOrder(ctx, t, orderObservation{dispatch: dispatch, status: status, ref: ref, message: message, progress: progress, reuse: reuse})
}

func (r *Repository) recordOrder(ctx context.Context, t Target, obs orderObservation) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT id FROM media_requests WHERE id=$1 FOR UPDATE`, t.RequestID); err != nil {
		return err
	}
	for _, missing := range obs.missing {
		if _, err := tx.Exec(ctx, `UPDATE media_request_targets SET status='queued',updated_at=now(),
 dispatch=CASE WHEN (attempt=0 OR retry_after IS NOT NULL) AND external_id='' THEN 'prepared' ELSE 'accepted' END
 WHERE request_id=$1 AND id=$2 AND operation_key=$3 AND attempt=$4 AND updated_at=$5
 AND dispatch='verified' AND status='completed' AND job->>'optional' IS DISTINCT FROM 'true'`,
			t.RequestID, missing.ID, missing.OperationKey, missing.Attempt, missing.UpdatedAt); err != nil {
			return err
		}
	}
	// Two lookups can report the same status with different progress.
	// Only the first observation of this snapshot may update the order.
	var observedAt *time.Time
	if t.Dispatch == dispatchAccepted && !t.UpdatedAt.IsZero() {
		observedAt = &t.UpdatedAt
	}
	var clearProgress string
	if obs.progress == nil {
		clearProgress = ", " + clearTargetDownload
	}
	// A second worker may have verified another target after this scan.
	// Never combine its verdict with a scan that could not confirm that file.
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets t SET dispatch=$1,status=$2,
 external_id=COALESCE(NULLIF($3,''),external_id),last_error=$4,updated_at=now()`+clearProgress+`
 WHERE id=$5 AND operation_key=$6 AND dispatch=$7 AND attempt=$8 AND status=$9
 AND (external_id='' OR $3='' OR external_id=$3)
 AND ($10::timestamptz IS NULL OR updated_at=$10)
 AND ($11::text[] IS NULL OR t.job->>'optional'='true' OR NOT EXISTS (
   SELECT 1 FROM media_request_targets sibling WHERE sibling.request_id=t.request_id
   AND sibling.dispatch='verified' AND sibling.job->>'optional' IS DISTINCT FROM 'true'
   AND sibling.operation_key <> ALL($11)
 ))`, obs.dispatch, obs.status, obs.ref, obs.message, t.ID, t.OperationKey, t.Dispatch, t.Attempt, t.Status, observedAt, obs.present)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if obs.reuse != "" {
		if err = r.recordReuse(ctx, tx, t, obs.reuse); err != nil {
			return err
		}
	}
	if obs.progress != nil {
		if err = updateTargetDownload(ctx, tx, t.ID, obs.progress); err != nil {
			return err
		}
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

// Lock each destination until the prepared targets are visible to the
// deletion guard. Return the IDs of orders that require a new operation key.
func validateOrderRetry(ctx context.Context, tx pgx.Tx, req *Request, ids []int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `SELECT t.id,t.job, coalesce(i.enabled,false), i.installation_id,
		coalesce(i.revision,0), coalesce(i.plugin_id,''), coalesce(i.capability_id,''),
		coalesce(i.base_url,''), i.supported_media_types, coalesce(r.revision,0),
		`+routingRevisionsSQL+`
		FROM media_request_targets t
		JOIN media_requests m ON m.id=t.request_id
		LEFT JOIN LATERAL (
			SELECT * FROM request_integrations WHERE id=t.integration_id FOR SHARE
		) i ON true
		LEFT JOIN request_routes r ON r.id=t.route_id AND r.enabled
		WHERE t.request_id=$1 AND t.id=ANY($2)`, req.ID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var newOperations []int64
	for rows.Next() {
		var id int64
		var raw []byte
		var in Integration
		var revision int64
		var revisions []int64
		if err := rows.Scan(&id, &raw, &in.Enabled, &in.InstallationID, &in.Revision, &in.PluginID, &in.CapabilityID, &in.BaseURL, &in.SupportedMediaTypes, &revision, &revisions); err != nil {
			return nil, err
		}
		job, err := readStoredPlan(raw)
		if err != nil {
			// A replan cannot safely compare an unreadable requirement.
			return nil, ErrInvalidState
		}
		if len(job.RoutingRevisions) > 0 && !slices.Equal(job.RoutingRevisions, revisions) {
			return nil, errOrderPlanChanged
		}
		if !job.matchesDestination(&in, req.MediaType, dispatchPrepared) || (job.RouteRevision > 0 && job.RouteRevision != revision) {
			return nil, errOrderPlanChanged
		}
		if fulfillment.UsesResults(job.Job) {
			newOperations = append(newOperations, id)
		}
	}
	return newOperations, rows.Err()
}

// Clear only this observation. A concurrent progress report can advance
// download_updated_at without changing the order's status or updated_at.
func (r *Repository) expireOrderProgress(ctx context.Context, t Target, now time.Time) error {
	if t.Download == nil || now.Sub(t.Download.UpdatedAt) <= staleDownloadProgress {
		return nil
	}
	_, err := r.pool.Exec(ctx, `UPDATE media_request_targets SET `+clearTargetDownload+`
 WHERE id=$1 AND operation_key=$2 AND attempt=$3 AND dispatch='accepted'
 AND status IN ('queued','downloading') AND updated_at=$4 AND download_updated_at=$5`,
		t.ID, t.OperationKey, t.Attempt, t.UpdatedAt, t.Download.UpdatedAt)
	return err
}

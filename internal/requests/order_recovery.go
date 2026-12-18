package requests

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	dispatchUncertain = "uncertain"
	dispatchRejected  = "rejected"
	dispatchSending   = "sending"
	dispatchAccepted  = "accepted"
)

func (r *Repository) recoveryTarget(ctx context.Context, requestID string, targetID int64) (*Target, error) {
	t, err := scanTarget(r.pool.QueryRow(ctx, `SELECT `+targetColumns+` FROM media_request_targets t
 LEFT JOIN request_integrations ri ON ri.id=t.integration_id
 WHERE t.request_id=$1 AND t.id=$2`, requestID, targetID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// RecheckOrder never replans. processOrder can only submit a prepared
// target, and receives the same non-prepared snapshot checked here.
func (s *Service) RecheckOrder(ctx context.Context, viewer Viewer, requestID string, targetID int64) (*Target, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	repo, ok := s.store.(*Repository)
	if !ok {
		return nil, ErrInvalidState
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := repo.GetRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	t, err := repo.recoveryTarget(ctx, requestID, targetID)
	if err != nil {
		return nil, err
	}
	if req.Outcome != OutcomeActive || t.OperationKey == "" || (t.Dispatch != dispatchUncertain && t.Dispatch != dispatchSending && t.Dispatch != dispatchAccepted) {
		return nil, ErrInvalidState
	}
	if err = repo.recordEvent(ctx, repo.pool, requestID, "order_rechecked", viewer, fmt.Sprintf("Checked order %d, attempt %d.", t.ID, t.Attempt)); err != nil {
		return nil, err
	}
	// Leave time for the conditional recovery update when the provider
	// uses its whole lookup deadline.
	lookup, cancelLookup := context.WithTimeout(ctx, 15*time.Second)
	defer cancelLookup()
	in, lookupErr := repo.GetIntegration(lookup, t.IntegrationID)
	if lookupErr == nil {
		fc := &fulfillContext{integrations: []Integration{*in}}
		s.populateRequesterIdentity(lookup, req)
		req.Targets, err = repo.ListTargets(lookup, req.ID)
		if err != nil {
			return nil, err
		}
		lookupErr = s.processOrder(lookup, repo, *req, fc, *t)
	}
	if t.Dispatch == dispatchSending {
		if err = repo.expireSending(ctx, t); err != nil {
			return nil, err
		}
	}
	current, err := repo.recoveryTarget(ctx, requestID, targetID)
	if err != nil {
		return nil, err
	}
	if lookupErr != nil && current.Dispatch != dispatchUncertain {
		return nil, ErrIntegrationUnreachable
	}
	return current, nil
}

// Submit has a 60-second deadline. Give a worker another minute to record
// the result. Never supersede a newer attempt or a successful lookup.
func (r *Repository) expireSending(ctx context.Context, t *Target) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT id FROM media_requests WHERE id=$1 FOR UPDATE`, t.RequestID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets
 SET dispatch='uncertain', last_error='No acknowledgement. Check the original provider before confirming rejection.',updated_at=now()
 WHERE request_id=$1 AND id=$2 AND operation_key=$3 AND attempt=$4 AND dispatch='sending'
 AND status='queued' AND external_id='' AND updated_at < now() - interval '2 minutes'`, t.RequestID, t.ID, t.OperationKey, t.Attempt)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	message := fmt.Sprintf("Order %d, attempt %d, received no acknowledgement.", t.ID, t.Attempt)
	if err = r.recordEvent(ctx, tx, t.RequestID, "order_unconfirmed", Viewer{}, message); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	t.Dispatch = dispatchUncertain
	return nil
}

// ConfirmOrderRejection records an explicit operator decision, never a
// transport inference. Retry remains a separate request action.
func (s *Service) ConfirmOrderRejection(ctx context.Context, viewer Viewer, requestID string, targetID int64, attempt int) (*Target, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	repo, ok := s.store.(*Repository)
	if !ok || attempt <= 0 {
		return nil, ErrInvalidState
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := repo.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var outcome Outcome
	err = tx.QueryRow(ctx, `SELECT outcome FROM media_requests WHERE id=$1 FOR UPDATE`, requestID).Scan(&outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if outcome != OutcomeActive {
		return nil, ErrInvalidState
	}
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets
 SET dispatch='rejected',status='failed',last_error='An administrator confirmed the provider did not accept the order.',updated_at=now()
 WHERE request_id=$1 AND id=$2 AND attempt=$3 AND dispatch='uncertain'
 AND status='queued' AND operation_key IS NOT NULL AND external_id=''`, requestID, targetID, attempt)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrInvalidState
	}
	msg := fmt.Sprintf("Confirmed the provider did not accept order %d, attempt %d.", targetID, attempt)
	if err = repo.recordEvent(ctx, tx, requestID, "order_rejection_confirmed", viewer, msg); err != nil {
		return nil, err
	}
	if _, err = repo.recomputeAggregate(ctx, tx, requestID, viewer); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &Target{ID: targetID, RequestID: requestID, Dispatch: dispatchRejected, Status: StatusFailed, Attempt: attempt}, nil
}

// A hold must not reset the clock on a worker that may have crashed.
func (r *Repository) holdOrder(ctx context.Context, t Target, reason string) error {
	_, err := r.pool.Exec(ctx, `UPDATE media_request_targets SET last_error=$6
 WHERE id=$1 AND operation_key=$2 AND dispatch=$3 AND attempt=$4 AND status=$5 AND last_error IS DISTINCT FROM $6`,
		t.ID, t.OperationKey, t.Dispatch, t.Attempt, t.Status, reason)
	return errors.Join(errors.New(reason), err)
}

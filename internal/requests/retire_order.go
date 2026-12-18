package requests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// OrderRetirement is a local operator's attestation about one accepted attempt.
type OrderRetirement struct {
	RequestID      string
	TargetID       int64
	Attempt        int
	ConnectionID   string
	ConfirmStopped bool
}

func (o OrderRetirement) Valid() bool {
	return o.RequestID != "" && o.TargetID > 0 && o.Attempt > 0 && o.ConnectionID != "" && o.ConfirmStopped
}

// RetireOrder settles work independently confirmed stopped. It never asks
// a provider to stop, remove or send anything.
func (r *Repository) RetireOrder(ctx context.Context, o OrderRetirement) error {
	if !o.Valid() {
		return ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockRoutingMode(ctx, tx); err != nil {
		return err
	}
	if err = lockRetiredOrder(ctx, tx, o); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE media_request_targets SET
 previous_attempts=previous_attempts||jsonb_build_object('attempt',attempt,'outcome','stopped','operation_key',operation_key,'external_id',external_id,'at',now()),
 dispatch='rejected',status='failed',last_error='The local operator confirmed the provider stopped this order.',updated_at=now(),
 `+clearTargetDownload+` WHERE id=$1`, o.TargetID)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("The local CLI operator confirmed that order %d, attempt %d, stopped on connection %s.", o.TargetID, o.Attempt, o.ConnectionID)
	if err = r.recordEvent(ctx, tx, o.RequestID, "order_retired", Viewer{}, msg); err != nil {
		return err
	}
	if _, err = r.recomputeAggregate(ctx, tx, o.RequestID, Viewer{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func lockRetiredOrder(ctx context.Context, tx pgx.Tx, o OrderRetirement) error {
	var raw []byte
	var in Integration
	var bound bool
	err := tx.QueryRow(ctx, `SELECT t.job,i.enabled,i.installation_id,i.plugin_id,i.capability_id,i.base_url,
 EXISTS(SELECT 1 FROM plugin_installations p WHERE p.id=i.installation_id OR (i.plugin_id<>'' AND p.plugin_id=i.plugin_id))
 FROM media_requests m JOIN media_request_targets t ON m.id=t.request_id
 JOIN request_integrations i ON i.id=t.integration_id
 WHERE m.id=$1 AND m.outcome='active' AND t.id=$2 AND t.attempt=$3 AND i.id=$4
 AND t.operation_key IS NOT NULL AND t.dispatch='accepted' AND t.status IN ('queued','downloading')
 FOR UPDATE OF m,t FOR SHARE OF i`, o.RequestID, o.TargetID, o.Attempt, o.ConnectionID).Scan(&raw, &in.Enabled, &in.InstallationID, &in.PluginID, &in.CapabilityID, &in.BaseURL, &bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidState
	}
	if err != nil {
		return err
	}
	if in.Enabled && bound {
		return &InvalidStateError{Detail: "The order's provider is still enabled and installed."}
	}
	var saved plannedJob
	if json.Unmarshal(raw, &saved) != nil || saved.Job == nil || saved.Job.ConnectionId != o.ConnectionID || in.InstallationID == nil || saved.Installation != *in.InstallationID || saved.PluginID != in.PluginID || saved.Capability != in.CapabilityID || saved.Address != sha256.Sum256([]byte(in.BaseURL)) {
		return &InvalidStateError{Detail: "The connection does not match the original order."}
	}
	return nil
}

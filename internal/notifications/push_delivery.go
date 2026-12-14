package notifications

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"
)

const (
	PushTriggerDelivery = "delivery"
	PushTriggerTest     = "test"
	// PushTriggerProfileSet is a background wake after a profile from the
	// account's profile set changed on this server (push_profile_set.go).
	PushTriggerProfileSet = "profile_set"

	PushOutcomePending   = "pending"
	PushOutcomeDelivered = "delivered"
	PushOutcomeRetrying  = "retrying"
	PushOutcomeFailed    = "failed"
)

var (
	ErrPushDeliveryUnavailable = errors.New("apple push delivery unavailable")
	ErrPushDeliveryInvalid     = errors.New("invalid apple push delivery request")
	ErrPushDeliveryNotFound    = errors.New("apple push device not found")
)

// PushDeliveryAttempt is one row in the APNs relay outbox/retry log.
type PushDeliveryAttempt struct {
	ID                     string
	NotificationDeliveryID *string
	PushDeviceID           string
	TriggerType            string
	Provider               string
	Platform               string
	AttemptNumber          int
	AttemptedAt            time.Time
	NextRetryAt            *time.Time
	Outcome                string
	RelayRequestID         *string
	UpstreamStatus         *int
	UpstreamReason         *string
	FailureMessage         *string
	CreatedAt              time.Time
	UpdatedAt              time.Time
	// claimedAt is when this process received the claim, on its own
	// monotonic clock: a send starts only while enough of the lease is left
	// (pushSendBudget).
	claimedAt         time.Time
	relayOwner        *string
	relayDeviceSeenAt *time.Time
	relayExpired      bool
}

// newPushDeliveryAttempts builds the pending outbox rows fanning one delivery
// out to its profile's eligible devices. Shared by the fanout worker and
// operational dispatch so both outbox paths enqueue identical rows.
func newPushDeliveryAttempts(deliveryID string, devices []PushDevice) []PushDeliveryAttempt {
	attempts := make([]PushDeliveryAttempt, 0, len(devices))
	for _, device := range devices {
		attempts = append(attempts, PushDeliveryAttempt{
			ID:                     ulid.Make().String(),
			NotificationDeliveryID: &deliveryID,
			PushDeviceID:           device.ID,
			TriggerType:            PushTriggerDelivery,
			Provider:               device.Provider,
			Platform:               device.Platform,
		})
	}
	return attempts
}

// Use the database clock both when claiming work and just before dispatch.
// A claim can cross the replay deadline while waiting for credentials.
const relayDeadlineSQL = `(relay_started_at + interval '23 hours 55 minutes')`
const relayWindowOpenSQL = `(relay_started_at IS NULL OR ` + relayDeadlineSQL + ` > clock_timestamp())`

const pushAttemptColumns = `id, notification_delivery_id, push_device_id, trigger_type, provider, platform,
	attempt_number, attempted_at, next_retry_at, outcome, relay_request_id,
	upstream_status, upstream_reason, failure_message, created_at, updated_at, relay_owner, relay_device_seen_at,
	NOT ` + relayWindowOpenSQL + ` AS relay_expired`

const pushAttemptReturning = " RETURNING " + pushAttemptColumns

func scanPushDeliveryAttempts(rows pgx.Rows) ([]PushDeliveryAttempt, error) {
	defer rows.Close()
	attempts := make([]PushDeliveryAttempt, 0, 8)
	for rows.Next() {
		var attempt PushDeliveryAttempt
		if err := rows.Scan(
			&attempt.ID,
			&attempt.NotificationDeliveryID,
			&attempt.PushDeviceID,
			&attempt.TriggerType,
			&attempt.Provider,
			&attempt.Platform,
			&attempt.AttemptNumber,
			&attempt.AttemptedAt,
			&attempt.NextRetryAt,
			&attempt.Outcome,
			&attempt.RelayRequestID,
			&attempt.UpstreamStatus,
			&attempt.UpstreamReason,
			&attempt.FailureMessage,
			&attempt.CreatedAt,
			&attempt.UpdatedAt,
			&attempt.relayOwner,
			&attempt.relayDeviceSeenAt,
			&attempt.relayExpired,
		); err != nil {
			return nil, fmt.Errorf("scan push attempt: %w", err)
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

// pushDeviceLoginLive is true for a device whose registering login session has
// not ended. It is checked when sending rather than written when a session ends
// because sessions end on many paths, and expiry happens without any code
// running. A session that no longer exists has ended: backups carry push_devices
// but not auth_sessions. A device with no recorded session (an API key, or a
// registration older than the column) keeps delivering.
const pushDeviceLoginLive = `(push_devices.login_session_id IS NULL OR EXISTS (
	SELECT 1 FROM auth_sessions s
	WHERE s.id = push_devices.login_session_id AND ` + authSessionLive + `))`

// authSessionLive is true for a session s that has not ended. It matches
// auth.SessionRepository.IsValid.
const authSessionLive = `s.revoked_at IS NULL AND s.expires_at > now()`

// ListEnabledPushByProfiles loads delivery-eligible push devices for the
// admin-enabled platforms, keyed by account and profile: profile IDs repeat
// across accounts.
func (r *PushDeviceRepository) ListEnabledPushByProfiles(ctx context.Context, tx pgx.Tx, profiles []profileKey, platforms []string) (map[profileKey][]PushDevice, error) {
	out := make(map[profileKey][]PushDevice, len(profiles))
	if len(profiles) == 0 || len(platforms) == 0 {
		return out, nil
	}
	userIDs, profileIDs := profileKeyArrays(profiles)
	rows, err := tx.Query(ctx, `SELECT `+pushDeviceColumns+`
		FROM push_devices
		WHERE (user_id, profile_id) IN (SELECT * FROM unnest($1::int[], $2::text[]))
		  AND platform = ANY($3)
		  AND provider = $4
		  AND push_mode = $5
		  AND enabled
		  AND `+pushDeviceLoginLive,
		userIDs, profileIDs, platforms, PushProviderSiloRelay, PushModePrivatePush)
	if err != nil {
		return nil, fmt.Errorf("list enabled push devices: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		device, err := scanPushDevice(rows)
		if err != nil {
			return nil, fmt.Errorf("scan enabled push device: %w", err)
		}
		key := profileKey{device.UserID, device.ProfileID}
		out[key] = append(out[key], *device)
	}
	return out, rows.Err()
}

// EnqueuePushAttempts inserts pending push relay attempts in the fanout
// transaction. A device removed after the caller listed it, at sign-out for
// one, gets no attempt instead of aborting the delivery transaction on the
// foreign key. Like enqueueAttemptsForLiveTargets, it key-share locks the
// devices that still exist, in id order, until the transaction ends.
func (r *PushDeviceRepository) EnqueuePushAttempts(ctx context.Context, tx pgx.Tx, attempts []PushDeliveryAttempt) error {
	return enqueuePushAttempts(ctx, tx, attempts, PushOutcomePending)
}

// enqueuePushAttempts is EnqueuePushAttempts with the rows' outcome, and
// next_retry_at left NULL.
func enqueuePushAttempts(ctx context.Context, tx pgx.Tx, attempts []PushDeliveryAttempt, outcome string) error {
	if len(attempts) == 0 {
		return nil
	}
	n := len(attempts)
	ids, devices := make([]string, n), make([]string, n)
	deliveries := make([]*string, n)
	triggers, providers, platforms := make([]string, n), make([]string, n), make([]string, n)
	for i, attempt := range attempts {
		ids[i], deliveries[i], devices[i] = attempt.ID, attempt.NotificationDeliveryID, attempt.PushDeviceID
		triggers[i] = defaultString(attempt.TriggerType, PushTriggerDelivery)
		providers[i] = defaultString(attempt.Provider, PushProviderSiloRelay)
		platforms[i] = defaultString(attempt.Platform, PushPlatformApple)
	}
	if _, err := tx.Exec(ctx, `WITH live AS (
			SELECT d.id FROM push_devices d WHERE d.id = ANY($3::text[])
			ORDER BY d.id
			FOR KEY SHARE
		)
		INSERT INTO push_delivery_attempts
			(id, notification_delivery_id, push_device_id, trigger_type, provider, platform, attempt_number, outcome, relay_owner)
		SELECT a.id, a.delivery_id, live.id, a.trigger_type, a.provider, a.platform, 0, $7,
		       CASE WHEN a.trigger_type = 'profile_set' THEN '' END
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[])
			AS a(id, delivery_id, device_id, trigger_type, provider, platform)
		JOIN live ON live.id = a.device_id
		ON CONFLICT DO NOTHING`,
		ids, deliveries, devices, triggers, providers, platforms, outcome); err != nil {
		return fmt.Errorf("enqueue push attempts: %w", err)
	}
	return nil
}

// EnqueueTestAttempt creates a pending diagnostic attempt for one enabled
// device on the given platform and account. Profile IDs repeat across
// accounts, so the account is part of the match, and another account's device
// answers ErrPushDeliveryNotFound like a device that does not exist. The
// attempt carries the device profile's
// newest notification, so the device fetches and shows that notification's
// real text exactly as for an ordinary push. A profile with no notification
// yet gets a bare test whose push the device can only show as generic text.
func (r *PushDeviceRepository) EnqueueTestAttempt(ctx context.Context, platform string, userID int, profileID, serverDeviceID string) (*PushDeliveryAttempt, *PushDevice, error) {
	if r == nil || r.pool == nil {
		return nil, nil, ErrPushDeliveryUnavailable
	}
	profileID = strings.TrimSpace(profileID)
	serverDeviceID = strings.TrimSpace(serverDeviceID)
	if profileID == "" {
		return nil, nil, fmt.Errorf("%w: profile_id is required", ErrPushDeliveryInvalid)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin push test attempt: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	query := `SELECT ` + pushDeviceColumns + `
		FROM push_devices
		WHERE user_id = $1
		  AND profile_id = $2
		  AND platform = $3
		  AND provider = $4
		  AND push_mode = $5
		  AND enabled
		  AND ` + pushDeviceLoginLive
	args := []any{userID, profileID, platform, PushProviderSiloRelay, PushModePrivatePush}
	if serverDeviceID != "" {
		args = append(args, serverDeviceID)
		query += fmt.Sprintf(" AND server_device_id = $%d", len(args))
	}
	query += ` ORDER BY last_seen_at DESC NULLS LAST, created_at DESC LIMIT 1 FOR UPDATE`

	device, err := scanPushDevice(tx.QueryRow(ctx, query, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrPushDeliveryNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("select push test device: %w", err)
	}

	// Profile IDs are unique only within an account, so match the device's
	// account too. The key-share lock keeps the row from being deleted
	// before the attempt references it.
	var deliveryID *string
	err = tx.QueryRow(ctx, `
		SELECT id FROM notification_deliveries
		WHERE user_id = $1 AND profile_id = $2
		ORDER BY created_at DESC, id DESC
		LIMIT 1
		FOR KEY SHARE`, device.UserID, device.ProfileID).Scan(&deliveryID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("select push test delivery: %w", err)
	}

	attemptID := ulid.Make().String()
	rows, err := tx.Query(ctx, `
		INSERT INTO push_delivery_attempts
			(id, notification_delivery_id, push_device_id, trigger_type, provider, platform, attempt_number, outcome)
		VALUES ($1, $2, $3, $4, $5, $6, 0, $7)`+pushAttemptReturning,
		attemptID, deliveryID, device.ID, PushTriggerTest, PushProviderSiloRelay, platform, PushOutcomePending)
	if err != nil {
		return nil, nil, fmt.Errorf("insert push test attempt: %w", err)
	}
	attempts, err := scanPushDeliveryAttempts(rows)
	if err != nil {
		return nil, nil, err
	}
	if len(attempts) != 1 {
		return nil, nil, fmt.Errorf("insert push test attempt returned %d rows", len(attempts))
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit push test attempt: %w", err)
	}
	return &attempts[0], device, nil
}

func (r *PushDeviceRepository) GetPushAttempt(ctx context.Context, id string) (*PushDeliveryAttempt, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+pushAttemptColumns+` FROM push_delivery_attempts WHERE id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("get push attempt: %w", err)
	}
	attempts, err := scanPushDeliveryAttempts(rows)
	if err != nil {
		return nil, err
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	return &attempts[0], nil
}

// getPushDeviceByID loads a device and whether its login is still live. The
// device is nil, with no error, when the row is gone.
func (r *PushDeviceRepository) getPushDeviceByID(ctx context.Context, id string) (*PushDevice, bool, error) {
	var loginLive bool
	device, err := scanPushDevice(r.pool.QueryRow(ctx,
		`SELECT `+pushDeviceColumns+`, `+pushDeviceLoginLive+` FROM push_devices WHERE id = $1`, id), &loginLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get push device: %w", err)
	}
	return device, loginLive, nil
}

// Capture the previous outcome before claiming. NULL on a reclaimed row
// means an older sender might have dispatched without recording the owner.
// Empty means this claim is free to make the first submission.
const claimPushSQL = `
		UPDATE push_delivery_attempts
		SET outcome = 'retrying', next_retry_at = now() + $2, updated_at = now(),
            relay_owner = CASE WHEN outcome = 'pending' THEN '' ELSE relay_owner END`

// ClaimPendingPushForDelivery claims the delivery's own pending attempts for
// immediate dispatch. An administrator test that carries the delivery stays
// with the request that enqueued it.
func (r *PushDeviceRepository) ClaimPendingPushForDelivery(ctx context.Context, deliveryID string) ([]PushDeliveryAttempt, error) {
	return r.claimPushAttempts(ctx, claimPushSQL+`
		WHERE id IN (
			SELECT id FROM push_delivery_attempts
			WHERE notification_delivery_id = $1 AND trigger_type = $3 AND outcome = 'pending'
			FOR UPDATE SKIP LOCKED
		)`+pushAttemptReturning,
		deliveryID, webhookClaimLease, PushTriggerDelivery)
}

func (r *PushDeviceRepository) ClaimPushAttemptByID(ctx context.Context, attemptID string) ([]PushDeliveryAttempt, error) {
	return r.claimPushAttempts(ctx, claimPushSQL+`
		WHERE id IN (
			SELECT id FROM push_delivery_attempts
			WHERE id = $1 AND outcome = 'pending'
			FOR UPDATE SKIP LOCKED
		)`+pushAttemptReturning,
		attemptID, webhookClaimLease)
}

func (r *PushDeviceRepository) ClaimDuePushAttempts(ctx context.Context, limit int) ([]PushDeliveryAttempt, error) {
	return r.claimPushAttempts(ctx, claimPushSQL+`
		WHERE id IN (
			SELECT id FROM push_delivery_attempts
			WHERE (outcome = 'retrying' AND next_retry_at <= now())
			   OR (outcome = 'pending' AND attempted_at <= now() - interval '60 seconds')
			ORDER BY next_retry_at NULLS FIRST
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)`+pushAttemptReturning,
		limit, webhookClaimLease)
}

func (r *PushDeviceRepository) claimPushAttempts(ctx context.Context, query string, args ...any) ([]PushDeliveryAttempt, error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("claim push attempts: %w", err)
	}
	defer conn.Release()
	// Taken once a connection is in hand and before the query, as for
	// webhooks: the lease starts when the claiming statement does.
	claimedAt := time.Now()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("claim push attempts: %w", err)
	}
	attempts, err := scanPushDeliveryAttempts(rows)
	for i := range attempts {
		attempts[i].claimedAt = claimedAt
	}
	return attempts, err
}

// Lock the claimed row before checking the time. A worker may wait for the
// device or attempt lock past its deadline, and now() is fixed at BEGIN.
// $1 is the attempt ID and $2 is the lease returned by the claim.
// A profile wake belongs to its enqueueing sender alone. Its NULL retry
// time keeps it out of all sweeps. Use the enqueue transaction's updated_at as its claim time.
const pushClaimRowSQL = `
	WITH locked AS MATERIALIZED (
		SELECT id, COALESCE(next_retry_at, updated_at + interval '90 seconds') AS next_retry_at,
		       relay_started_at FROM push_delivery_attempts
		WHERE id = $1 AND outcome = 'retrying' AND (next_retry_at = $2 OR
		       (trigger_type = 'profile_set' AND next_retry_at IS NULL AND $2 IS NULL))`

const pushClaimClockSQL = `
		FOR NO KEY UPDATE
	), timed AS MATERIALIZED (
		SELECT id AS claim_id, next_retry_at AS lease_end,
		       clock_timestamp() AS checked_at, ` + relayDeadlineSQL + ` AS replay_end
		FROM locked
	)`

// A credential or identity lookup may have outlived the destination we
// loaded. Lock the device before the attempt, as finalization does. A
// renewal with the same token can replay. An empty new owner releases a
// refused reservation and requires only the original owner and claim.
const pushDestinationSQL = `
		  AND ($3 = '' OR push_device_id = (
			SELECT id FROM push_devices
			WHERE id = $6 AND user_id = $7 AND profile_id = $8
			  AND platform = $9 AND server_device_id = $10
			  AND COALESCE(apns_token_hash, '') = $11 AND COALESCE(fcm_token_hash, '') = $12
			  AND COALESCE(apns_environment, '') = $13 AND COALESCE(apns_topic, '') = $14
			  AND enabled AND push_mode = $15 AND ` + pushDeviceLoginLive + `
			FOR SHARE
		  ))`

// Bind before network I/O. An abandoned claim may already have dispatched,
// even if its attempt count is still zero. Keep the original start time on
// retry, leaving a margin inside the relay's 24 hour replay window. A
// replay can return the first response, so keep that registration's timestamp
// even when the app has registered the same token again.
func (r *PushDeviceRepository) bindRelay(ctx context.Context, attempt PushDeliveryAttempt, prior, owner string, device *PushDevice) (bool, error) {
	tag, err := r.pool.Exec(ctx, pushClaimRowSQL+pushDestinationSQL+pushClaimClockSQL+`
		UPDATE push_delivery_attempts
		SET relay_owner = $3,
		    upstream_status = NULL, upstream_reason = NULL, relay_error_code = NULL,
		    relay_request_id = NULL, failure_message = NULL,
		    relay_started_at = CASE WHEN $3 = '' THEN NULL ELSE COALESCE(relay_started_at, checked_at) END,
		    relay_device_seen_at = CASE
		        WHEN $3 = '' THEN NULL
		        WHEN relay_owner = '' THEN $5
		        ELSE relay_device_seen_at END
		FROM timed
		WHERE id = claim_id AND lease_end > checked_at AND relay_owner = $4
		  AND (replay_end IS NULL OR replay_end > checked_at)`,
		attempt.ID, attempt.NextRetryAt, owner, prior, device.LastSeenAt,
		device.ID, device.UserID, device.ProfileID, device.Platform, device.ServerDeviceID,
		device.APNsTokenHash, device.FCMTokenHash, device.APNsEnvironment, device.APNsTopic, PushModePrivatePush)
	return tag.RowsAffected() == 1, err
}

// Apply device bookkeeping only to the registration used for the send.
type pushDeviceResult struct {
	device  *PushDevice
	code    string
	disable bool
}

// FinalizePushAttempt records the attempt and any device result together.
// An expired or replaced claim returns nil and leaves both rows untouched.
func (r *PushDeviceRepository) FinalizePushAttempt(ctx context.Context, claimed PushDeliveryAttempt, outcome string, send pushSendResult, retry *pushRetry) (*PushDeliveryAttempt, error) {
	// Save the refusal and the retry deadline together. Only a claim that
	// started unbound can relinquish its reservation. On replay the same
	// limit may have hidden an earlier acceptance.
	release := retry != nil && send.evidence == relayAdmissionLimited &&
		claimed.relayOwner != nil && *claimed.relayOwner == ""
	var plan pushRetry
	if retry != nil {
		plan = *retry
	}
	result := send.deviceResult
	var upstreamStatus *int
	if send.HTTPStatus > 0 {
		upstreamStatus = &send.HTTPStatus
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalize push attempt: %w", err)
	}
	defer func() {
		// Bounded: a stalled connection must not hold the sender after its
		// context is canceled.
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if result != nil {
		// Lock the device before the attempt, in the order a device delete
		// takes them (the device, then its attempts through the cascade), so
		// the two can't deadlock.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM push_devices WHERE id = $1 FOR NO KEY UPDATE`, result.device.ID); err != nil {
			return nil, fmt.Errorf("finalize push attempt: %w", err)
		}
	}
	// Use the same clock reading for the lease, the absolute retry time and
	// the replay cutoff. A separate lookup could consume the time reserved
	// for this write. A zero delay means the result is already terminal.
	rows, err := tx.Query(ctx, pushClaimRowSQL+pushClaimClockSQL+`,
		proposed AS (
			SELECT claim_id, checked_at, replay_end,
			       GREATEST(checked_at + $5::interval, $11::timestamptz) AS retry_at
			FROM timed WHERE lease_end > checked_at
		), decision AS (
			SELECT claim_id, checked_at,
			       CASE WHEN retry_at > checked_at AND retry_at <= checked_at + $12::interval
			                 AND ($10 OR replay_end IS NULL OR retry_at < replay_end)
			            THEN retry_at END AS due_at
			FROM proposed
		)
		UPDATE push_delivery_attempts
		SET outcome = CASE WHEN due_at IS NULL THEN $3 ELSE 'retrying' END,
		    attempt_number = $4,
		    attempted_at = checked_at,
		    next_retry_at = due_at,
		    relay_request_id = NULLIF($6, ''),
		    upstream_status = $7,
		    upstream_reason = left(NULLIF(CASE WHEN due_at IS NULL THEN $8 ELSE $13 END, ''), 256),
		    relay_error_code = CASE WHEN due_at IS NULL THEN left(NULLIF($15, ''), 256) END,
		    failure_message = left(NULLIF(CASE WHEN due_at IS NULL THEN $9 ELSE $14 END, ''), 256),
		    relay_owner = CASE WHEN $10 AND due_at IS NOT NULL THEN '' ELSE relay_owner END,
		    relay_started_at = CASE WHEN $10 AND due_at IS NOT NULL THEN NULL ELSE relay_started_at END,
		    relay_device_seen_at = CASE WHEN $10 AND due_at IS NOT NULL THEN NULL ELSE relay_device_seen_at END,
		    updated_at = checked_at
		FROM decision WHERE id = claim_id`+pushAttemptReturning,
		claimed.ID, claimed.NextRetryAt, outcome, claimed.AttemptNumber+1, plan.delay,
		send.RelayRequestID, upstreamStatus, send.UpstreamReason, send.Message, release,
		plan.notBefore, pushRelayMaxRetryAfter, plan.reason, plan.message, send.relayErrorCode)
	if err != nil {
		return nil, fmt.Errorf("finalize push attempt: %w", err)
	}
	attempts, err := scanPushDeliveryAttempts(rows)
	if err != nil {
		return nil, err
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	if result != nil {
		device := result.device
		if _, err := tx.Exec(ctx, `
            UPDATE push_devices
            SET last_success_at = CASE WHEN $2 THEN now() ELSE last_success_at END,
                last_failure_at = CASE WHEN $2 THEN NULL ELSE now() END,
                last_failure_code = CASE WHEN $2 THEN NULL ELSE left($3, 128) END,
                enabled = CASE WHEN $4 THEN false ELSE enabled END,
                updated_at = now()
            WHERE id = $1 AND last_seen_at IS NOT DISTINCT FROM $5
              AND COALESCE(apns_token_hash, '') = $6 AND COALESCE(fcm_token_hash, '') = $7
              AND COALESCE(apns_environment, '') = $8 AND COALESCE(apns_topic, '') = $9`,
			device.ID, outcome == PushOutcomeDelivered, result.code, result.disable, attempts[0].relayDeviceSeenAt,
			device.APNsTokenHash, device.FCMTokenHash, device.APNsEnvironment, device.APNsTopic); err != nil {
			return nil, fmt.Errorf("record push result: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finalize push attempt: %w", err)
	}
	return &attempts[0], nil
}

// DeleteEndedLoginRegistrations removes the registrations, tokens included, of
// login sessions that have ended. Their pushes already stopped at
// pushDeviceLoginLive. An installation's ordering record stays: a later sign-in
// registers at a newer generation.
//
// The retention sweeps skip a registration another transaction holds, such
// as a delivery that key-share locked it in EnqueuePushAttempts, and take it
// on the next sweep: waiting on rows in scan order while that delivery waits
// on them in id order would deadlock.
func (r *PushDeviceRepository) DeleteEndedLoginRegistrations(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM push_devices WHERE id IN (
		SELECT id FROM push_devices WHERE NOT `+pushDeviceLoginLive+`
		FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return 0, fmt.Errorf("delete registrations of ended logins: %w", err)
	}
	return tag.RowsAffected(), nil
}

// pushDeviceUnboundWithoutLogin selects the registrations, as d, that
// DeleteRegistrationsWithNoLogin removes, with $1 the Apple platform.
const pushDeviceUnboundWithoutLogin = `d.login_session_id IS NULL
	  -- An API key registers with no session, and it has no revoked state.
	  AND NOT EXISTS (SELECT 1 FROM api_keys k WHERE k.user_id = d.user_id)
	  -- Only Apple logins name the push device, on whichever account.
	  AND NOT EXISTS (SELECT 1 FROM auth_sessions s WHERE s.device_id = d.device_id AND ` + authSessionLive + `)
	  AND (
	    -- The account has no live login. That includes a row carried through a
	    -- full restore, which leaves auth_sessions empty: the phone has to sign
	    -- in again anyway, as for a recorded session the restore dropped.
	    NOT EXISTS (SELECT 1 FROM auth_sessions s WHERE s.user_id = d.user_id AND ` + authSessionLive + `)
	    OR
	    -- This Apple device's login was live at that write and has ended, since
	    -- the check above leaves none live. A live login naming no device could
	    -- be this phone's.
	    (d.platform = $1
	     AND EXISTS (SELECT 1 FROM auth_sessions s
	                 WHERE s.user_id = d.user_id AND s.device_id = d.device_id
	                   AND s.created_at <= d.last_seen_at
	                   AND COALESCE(s.revoked_at, s.expires_at) >= d.last_seen_at)
	     AND NOT EXISTS (SELECT 1 FROM auth_sessions s
	                     WHERE s.user_id = d.user_id AND s.device_id IS NULL AND ` + authSessionLive + `))
	  )`

// DeleteRegistrationsWithNoLogin removes registrations with no recorded login
// whose device has no live login. Such a registration predates login_session_id,
// and a phone already signed out can never supply one, so it would otherwise
// receive alerts until someone signs in on it again.
//
// Removing a working phone's registration is worse than the alert: its client
// believes it is registered and sends nothing until a new sign-in. So only the
// evidence in pushDeviceUnboundWithoutLogin removes a row, and a signed-out
// phone it misses keeps delivering. docs/notifications-push-api.md lists what
// it misses.
//
// It first removes every registration no other transaction holds, skipping
// the rest as the other retention sweeps do. It then removes each one it
// skipped on its own, waiting for the delivery that holds it, instead of on
// the next run like the other sweeps: the Apple evidence is an ended login's
// row, which session cleanup deletes right after notification retention once
// its expiry has passed, so a login that expired since the last run gets only
// this run to match. A statement that locks one registration can't deadlock
// with an enqueue, which is what skipping avoids for the many-row pass.
func (r *PushDeviceRepository) DeleteRegistrationsWithNoLogin(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM push_devices WHERE id IN (
			SELECT d.id FROM push_devices d WHERE `+pushDeviceUnboundWithoutLogin+`
			FOR UPDATE OF d SKIP LOCKED)`, PushPlatformApple)
	if err != nil {
		return 0, fmt.Errorf("delete registrations with no login: %w", err)
	}
	removed := tag.RowsAffected()
	rows, err := r.pool.Query(ctx, `SELECT d.id FROM push_devices d WHERE `+pushDeviceUnboundWithoutLogin, PushPlatformApple)
	if err != nil {
		return removed, fmt.Errorf("list held registrations with no login: %w", err)
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return removed, fmt.Errorf("list held registrations with no login: %w", err)
	}
	for _, id := range held {
		tag, err := r.pool.Exec(ctx, `DELETE FROM push_devices d WHERE d.id = $2 AND `+pushDeviceUnboundWithoutLogin,
			PushPlatformApple, id)
		if err != nil {
			return removed, fmt.Errorf("delete held registration with no login: %w", err)
		}
		removed += tag.RowsAffected()
	}
	return removed, nil
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

package planstore

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

type Postgres struct {
	db *pgxpool.Pool
}

func NewPostgres(db *pgxpool.Pool) *Postgres { return &Postgres{db: db} }

// SessionLockCapacity reports how many AcquireSessionLock holders the
// underlying pool can sustain concurrently. Each holder pins one pooled
// connection for its advisory-lock transaction while issuing further store
// queries from the same pool, so the bound leaves at least half the pool free
// for those queries and for the rest of the application.
func (s *Postgres) SessionLockCapacity() int {
	if s == nil || s.db == nil {
		return 0
	}
	capacity := int(s.db.Config().MaxConns) / 2
	if capacity < 1 {
		capacity = 1
	}
	return capacity
}

func (s *Postgres) AcquireSessionLock(ctx context.Context, sessionID string) (func(), error) {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		return nil, err
	}
	release := func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := tx.Rollback(rollbackCtx)
		cancel()
		if err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			// Closing the physical connection is the fail-safe for an uncertain
			// rollback; PostgreSQL releases every transaction advisory lock when
			// the backend connection closes.
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = conn.Conn().Close(closeCtx)
			closeCancel()
		}
		conn.Release()
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, sessionID); err != nil {
		release()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(release)
	}, nil
}

func (s *Postgres) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	planJSON, err := json.Marshal(record.CurrentPlan)
	if err != nil {
		return err
	}
	requestJSON, err := json.Marshal(record.NormalizedRequest)
	if err != nil {
		return err
	}
	recipeJSON, err := json.Marshal(record.FrozenRecipe)
	if err != nil {
		return err
	}
	responseJSON, err := json.Marshal(record.StartResponse)
	if err != nil {
		return err
	}
	desiredJSON, err := marshalDesiredTracks(record.DesiredTracks)
	if err != nil {
		return err
	}
	attributionJSON, err := marshalPlanAttribution(record.PlanAttribution)
	if err != nil {
		return err
	}
	const insertAttemptSQL = `
		INSERT INTO playback_v3_attempts (
			playback_attempt_id, session_id, user_id, profile_id,
			requested_media_file_id, effective_media_file_id,
			current_plan_id, current_replan_request_id, current_plan, frozen_recipe,
			normalized_request, start_response, request_digest, expires_at, server_bitrate_cap_kbps,
			desired_tracks, login_session_id, plan_attribution, party_preparation_revision
		) VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, NULLIF($19::bigint, 0))
		ON CONFLICT DO NOTHING`
	// Fast path: brand-new attempt/session UUIDs have no conflict, so a single
	// autocommit INSERT avoids three extra BEGIN/DELETE/COMMIT round trips.
	fastResult, err := s.db.Exec(ctx, insertAttemptSQL,
		record.PlaybackAttemptID, record.SessionID, record.UserID, record.ProfileID,
		record.RequestedMediaFileID, record.EffectiveMediaFileID,
		record.CurrentPlanID, record.CurrentReplanRequestID, planJSON, recipeJSON,
		requestJSON, responseJSON, record.RequestDigest, record.ExpiresAt, record.ServerBitrateCapKbps,
		desiredJSON, record.LoginSessionID, attributionJSON, record.PartyPreparationRevision)
	if err != nil {
		return err
	}
	if fastResult.RowsAffected() > 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Expired rows linger for up to an hour until CleanupExpired runs; they
	// must not wedge a legitimate attempt-ID or session reuse into a
	// conflict that the recovery lookup (which filters expired rows) can
	// never resolve.
	// A replacement preparation uses fresh IDs, but also needs the same
	// unique slot for this room member. Never claim an unexpired slot.
	var roomID string
	if prep := record.NormalizedRequest.WatchPartyPreparation; prep != nil && record.PartyPreparationRevision != 0 {
		roomID = prep.RoomID
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM playback_v3_attempts
		WHERE expires_at <= NOW() AND NOT `+pendingRemoteStopSQL+` AND (
			playback_attempt_id = $1 OR session_id = NULLIF($2, '')::uuid
			OR ($3::text <> '' AND party_preparation_revision IS NOT NULL AND stopped_at IS NULL
				AND normalized_request #>> '{watch_party_preparation,room_id}' = $3
				AND user_id = $4 AND profile_id = $5))`,
		record.PlaybackAttemptID, record.SessionID, roomID, record.UserID, record.ProfileID); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, insertAttemptSQL,
		record.PlaybackAttemptID, record.SessionID, record.UserID, record.ProfileID,
		record.RequestedMediaFileID, record.EffectiveMediaFileID,
		record.CurrentPlanID, record.CurrentReplanRequestID, planJSON, recipeJSON,
		requestJSON, responseJSON, record.RequestDigest, record.ExpiresAt, record.ServerBitrateCapKbps,
		desiredJSON, record.LoginSessionID, attributionJSON, record.PartyPreparationRevision)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		// An attempt-ID reused with different input is an idempotency
		// violation, not a replayable duplicate.
		var digest string
		err := tx.QueryRow(ctx, `
			SELECT request_digest FROM playback_v3_attempts
			WHERE playback_attempt_id = $1 AND expires_at > NOW()`, record.PlaybackAttemptID).Scan(&digest)
		if errors.Is(err, pgx.ErrNoRows) && record.PartyPreparationRevision != 0 {
			return playback.ErrPartyPreparationExists
		}
		if err == nil && digest != "" && record.RequestDigest != "" && digest != record.RequestDigest {
			return playback.ErrIdempotencyKeyReusedV3
		}
		return playback.ErrPlaybackAttemptExistsV3
	}
	return tx.Commit(ctx)
}

func (s *Postgres) GetAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	return s.getAttempt(ctx, "session_id = $1::uuid", sessionID)
}

func (s *Postgres) GetAttemptByPlaybackAttemptID(ctx context.Context, attemptID string) (*playback.AttemptRecordV3, error) {
	return s.getAttempt(ctx, "playback_attempt_id = $1", attemptID)
}

func (s *Postgres) GetAttemptIdentity(ctx context.Context, sessionID string) (*playback.AttemptIdentityV3, error) {
	return s.getAttemptIdentity(ctx, "session_id = $1::uuid", sessionID)
}

func (s *Postgres) GetAttemptIdentityByPlaybackAttemptID(ctx context.Context, attemptID string) (*playback.AttemptIdentityV3, error) {
	return s.getAttemptIdentity(ctx, "playback_attempt_id = $1", attemptID)
}

func (s *Postgres) GetAttemptPlanIdentity(ctx context.Context, sessionID, planID string) (*playback.AttemptPlanIdentityV3, error) {
	return s.getAttemptPlanIdentity(ctx, "a.session_id = $1::uuid", sessionID, planID)
}

func (s *Postgres) GetAttemptPlanIdentityByPlaybackAttemptID(ctx context.Context, attemptID, planID string) (*playback.AttemptPlanIdentityV3, error) {
	return s.getAttemptPlanIdentity(ctx, "a.playback_attempt_id = $1", attemptID, planID)
}

// attemptIdentityColumns are the ownership columns the identity reads select;
// route-event authorization runs per event and must not pay for the plan JSONB
// decode.
const attemptIdentityColumns = `playback_attempt_id, COALESCE(session_id::text, ''), user_id, profile_id, stopped_at IS NOT NULL,
		       COALESCE(stop_receipt->>'stop_id', ''), COALESCE(normalized_request->'client_features', '[]'::jsonb), login_session_id`

// getAttemptIdentity fetches only the ownership columns.
func (s *Postgres) getAttemptIdentity(ctx context.Context, predicate string, value any) (*playback.AttemptIdentityV3, error) {
	var identity playback.AttemptIdentityV3
	err := s.db.QueryRow(ctx, `
		SELECT `+attemptIdentityColumns+`
		FROM playback_v3_attempts
		WHERE `+predicate+` AND expires_at > NOW()`, value).Scan(
		&identity.PlaybackAttemptID, &identity.SessionID, &identity.UserID, &identity.ProfileID, &identity.Stopped,
		&identity.StopID, &identity.ClientFeatures, &identity.LoginSessionID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, playback.ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	return &identity, nil
}

// getAttemptPlanIdentity is getAttemptIdentity plus the plan attribution and
// server-side playback-end bounds, in one statement: the stored value and the
// row's current_replan_request_id decide the reported plan's entries and
// whether they are trusted, while created_at, stopped_at, updated_at, any
// paused lifecycle timestamp, and the first completed replan replacing planID
// (even when planID was adopted again since) anchor post-stall recovery
// cutoffs on the database clock.
func (s *Postgres) getAttemptPlanIdentity(ctx context.Context, predicate string, value any, planID string) (*playback.AttemptPlanIdentityV3, error) {
	var identity playback.AttemptPlanIdentityV3
	var currentReplanRequestID string
	var attributionJSON []byte
	err := s.db.QueryRow(ctx, `
		SELECT `+attemptIdentityColumns+`,
		       a.current_replan_request_id, a.plan_attribution,
		       a.current_plan_id, a.created_at, a.stopped_at, a.updated_at, NOW(),
		       (SELECT lc.updated_at
		        FROM playback_session_lifecycle lc
		        WHERE lc.session_id = a.session_id AND lc.state = 'paused'),
		       (SELECT MIN(r.updated_at)
		        FROM playback_v3_replans r
		        WHERE r.session_id = a.session_id
		          AND r.state = 'completed'
		          AND COALESCE(r.response->'playback_plan'->>'plan_id', '') <> $2
		          AND (
		              (r.base_replan_request_id = '' AND a.plan_attribution->'plans'->0->>'plan_id' = $2)
		              OR EXISTS (
		                  SELECT 1
		                  FROM playback_v3_replans prev
		                  WHERE prev.session_id = a.session_id
		                    AND prev.replan_request_id = r.base_replan_request_id
		                    AND prev.state = 'completed'
		                    AND prev.response->'playback_plan'->>'plan_id' = $2
		              )
		          ))
		FROM playback_v3_attempts a
		WHERE `+predicate+` AND a.expires_at > NOW()`, value, planID).Scan(
		&identity.PlaybackAttemptID, &identity.SessionID, &identity.UserID, &identity.ProfileID, &identity.Stopped,
		&identity.StopID, &identity.ClientFeatures, &identity.LoginSessionID,
		&currentReplanRequestID, &attributionJSON,
		&identity.CurrentPlanID, &identity.CreatedAt, &identity.StoppedAt, &identity.UpdatedAt, &identity.ReadAt,
		&identity.PausedAt, &identity.SupersededAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, playback.ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	attribution, err := unmarshalPlanAttribution(attributionJSON)
	if err != nil {
		return nil, err
	}
	identity.Entries, identity.Trusted = playback.ReportedPlanAttribution(attribution, currentReplanRequestID, planID)
	return &identity, nil
}

func (s *Postgres) getAttempt(ctx context.Context, predicate string, value any) (*playback.AttemptRecordV3, error) {
	var record playback.AttemptRecordV3
	var planJSON, recipeJSON, requestJSON, responseJSON, sampleJSON, desiredJSON, attributionJSON []byte
	err := s.db.QueryRow(ctx, `
		SELECT playback_attempt_id, COALESCE(session_id::text, ''), user_id, profile_id,
		       requested_media_file_id, effective_media_file_id,
		       current_plan_id, current_replan_request_id, current_plan, frozen_recipe,
		       normalized_request, start_response, request_digest, expires_at, server_bitrate_cap_kbps,
		       last_sequence, last_sample, stopped_at, COALESCE(stop_receipt->>'stop_id', ''), updated_at,
		       desired_tracks, created_at, login_session_id, plan_attribution, COALESCE(party_preparation_revision, 0)
		FROM playback_v3_attempts
		WHERE `+predicate+` AND expires_at > NOW()`, value).Scan(
		&record.PlaybackAttemptID, &record.SessionID, &record.UserID, &record.ProfileID,
		&record.RequestedMediaFileID, &record.EffectiveMediaFileID,
		&record.CurrentPlanID, &record.CurrentReplanRequestID, &planJSON, &recipeJSON,
		&requestJSON, &responseJSON, &record.RequestDigest, &record.ExpiresAt, &record.ServerBitrateCapKbps,
		&record.LastSequence, &sampleJSON, &record.StoppedAt, &record.StopID, &record.LastSampleAt,
		&desiredJSON, &record.CreatedAt, &record.LoginSessionID, &attributionJSON, &record.PartyPreparationRevision,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, playback.ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	if record.LastSample, err = decodeProgressSample(sampleJSON); err != nil {
		return nil, err
	}
	if record.PauseSequence, err = decodePauseSequence(sampleJSON); err != nil {
		return nil, err
	}
	if len(desiredJSON) > 0 {
		record.DesiredTracks = &playback.DesiredTracksV3{}
		if err := json.Unmarshal(desiredJSON, record.DesiredTracks); err != nil {
			return nil, err
		}
	}
	if record.PlanAttribution, err = unmarshalPlanAttribution(attributionJSON); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(planJSON, &record.CurrentPlan); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(recipeJSON, &record.FrozenRecipe); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(requestJSON, &record.NormalizedRequest); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(responseJSON, &record.StartResponse); err != nil {
		return nil, err
	}
	return &record, nil
}

// GetProgressAttempt is GetAttempt for a progress report: it leaves out
// everything the report does not use. Progress is reported every few seconds
// of every play, and the plan, request, recipe and start response documents
// cost more to read and decode than the rest of the row, so the database picks
// out the members the report needs.
func (s *Postgres) GetProgressAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	record := playback.AttemptRecordV3{SessionID: sessionID}
	plan, request := &record.CurrentPlan, &record.NormalizedRequest
	err := s.db.QueryRow(ctx, `
		SELECT playback_attempt_id, session_id::text, user_id, profile_id, requested_media_file_id, effective_media_file_id,
		       stopped_at, COALESCE(stop_receipt->>'stop_id', ''), login_session_id, COALESCE(party_preparation_revision, 0),
		       COALESCE(current_plan->>'delivery', ''), (current_plan->'source'->>'duration_seconds')::float8,
		       COALESCE(normalized_request->>'progress_persistence', ''),
		       NULLIF(normalized_request->'watch_party_preparation', 'null'::jsonb),
		       COALESCE(normalized_request->'client_features', '[]'::jsonb),
		       NULLIF(normalized_request->'multipart_start', 'null'::jsonb)
		FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND expires_at > NOW()`, sessionID).Scan(
		&record.PlaybackAttemptID, &record.SessionID, &record.UserID, &record.ProfileID,
		&record.RequestedMediaFileID, &record.EffectiveMediaFileID,
		&record.StoppedAt, &record.StopID, &record.LoginSessionID, &record.PartyPreparationRevision,
		&plan.Delivery, &plan.Source.DurationSeconds,
		&request.ProgressPersistence, &request.WatchPartyPreparation, &request.ClientFeatures, &request.MultipartStart,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, playback.ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func (s *Postgres) BeginReplan(ctx context.Context, sessionID, requestID, digest, baseReplanRequestID string, leaseUntil time.Time) (playback.ReplanLeaseV3, error) {
	leaseToken := uuid.NewString()
	// One retry: if a concurrent writer wins the insert race (possible only
	// when a caller skips the advisory session lock), re-read its row and
	// resolve to a replay/in-flight lease instead of surfacing a raw 23505.
	for attempt := 0; ; attempt++ {
		lease, retry, err := s.beginReplanOnce(ctx, sessionID, requestID, digest, baseReplanRequestID, leaseToken, leaseUntil)
		if retry && attempt == 0 {
			continue
		}
		return lease, err
	}
}

func (s *Postgres) beginReplanOnce(ctx context.Context, sessionID, requestID, digest, baseReplanRequestID, leaseToken string, leaseUntil time.Time) (playback.ReplanLeaseV3, bool, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return playback.ReplanLeaseV3{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var existingDigest, existingBase, state string
	var existingLease time.Time
	var response []byte
	err = tx.QueryRow(ctx, `
		SELECT request_digest, base_replan_request_id, state, lease_expires_at, response
		FROM playback_v3_replans
		WHERE session_id = $1::uuid AND replan_request_id = $2
		FOR UPDATE`, sessionID, requestID).Scan(&existingDigest, &existingBase, &state, &existingLease, &response)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, `
			INSERT INTO playback_v3_replans (session_id, replan_request_id, request_digest, base_replan_request_id, lease_owner, lease_expires_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6)`, sessionID, requestID, digest, baseReplanRequestID, leaseToken, leaseUntil)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return playback.ReplanLeaseV3{}, true, nil
			}
			return playback.ReplanLeaseV3{}, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return playback.ReplanLeaseV3{}, false, err
		}
		return playback.ReplanLeaseV3{State: playback.ReplanLeaseOwnedV3, LeaseToken: leaseToken}, false, nil
	}
	if err != nil {
		return playback.ReplanLeaseV3{}, false, err
	}
	if existingDigest != digest {
		return playback.ReplanLeaseV3{}, false, playback.ErrIdempotencyKeyReusedV3
	}
	if state == "completed" {
		if err := tx.Commit(ctx); err != nil {
			return playback.ReplanLeaseV3{}, false, err
		}
		return playback.ReplanLeaseV3{State: playback.ReplanLeaseCompletedV3, Response: response}, false, nil
	}
	if time.Now().Before(existingLease) {
		if err := tx.Commit(ctx); err != nil {
			return playback.ReplanLeaseV3{}, false, err
		}
		return playback.ReplanLeaseV3{State: playback.ReplanLeaseInFlightV3}, false, nil
	}
	if existingBase != baseReplanRequestID {
		return playback.ReplanLeaseV3{}, false, playback.ErrStaleReplanLeaseV3
	}
	_, err = tx.Exec(ctx, `UPDATE playback_v3_replans SET lease_owner = $3, lease_expires_at = $4, updated_at = NOW() WHERE session_id = $1::uuid AND replan_request_id = $2`, sessionID, requestID, leaseToken, leaseUntil)
	if err != nil {
		return playback.ReplanLeaseV3{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return playback.ReplanLeaseV3{}, false, err
	}
	return playback.ReplanLeaseV3{State: playback.ReplanLeaseOwnedV3, LeaseToken: leaseToken}, false, nil
}

func (s *Postgres) ReleaseReplan(ctx context.Context, sessionID, requestID, leaseToken string) error {
	_, err := s.db.Exec(ctx, `
		DELETE FROM playback_v3_replans
		WHERE session_id = $1::uuid AND replan_request_id = $2
		  AND state = 'active' AND lease_owner = $3`,
		sessionID, requestID, leaseToken)
	return err
}

func (s *Postgres) CompleteReplan(ctx context.Context, sessionID, requestID, leaseToken, baseReplanRequestID string, response json.RawMessage, record playback.AttemptRecordV3) error {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	planJSON, err := json.Marshal(record.CurrentPlan)
	if err != nil {
		return err
	}
	requestJSON, err := json.Marshal(record.NormalizedRequest)
	if err != nil {
		return err
	}
	recipeJSON, err := json.Marshal(record.FrozenRecipe)
	if err != nil {
		return err
	}
	startResponseJSON, err := json.Marshal(record.StartResponse)
	if err != nil {
		return err
	}
	desiredJSON, err := marshalDesiredTracks(record.DesiredTracks)
	if err != nil {
		return err
	}
	// The row lock keeps the stored attribution the one the compare-and-set
	// below sees: a writer that predates the column moves the revision without
	// it, and waits here until this commit is done. No row (superseded,
	// stopped or gone) leaves the value nil, and the update below reports why.
	var storedAttribution []byte
	if err := tx.QueryRow(ctx, `
		SELECT plan_attribution FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND current_replan_request_id = $2 AND stopped_at IS NULL
		FOR UPDATE`, sessionID, baseReplanRequestID).Scan(&storedAttribution); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	current, err := unmarshalPlanAttribution(storedAttribution)
	if err != nil {
		return err
	}
	attributionJSON, err := marshalPlanAttribution(playback.AdvancePlanAttribution(current, baseReplanRequestID, record.PlanAttribution))
	if err != nil {
		return err
	}
	// The base-revision predicate makes the commit a true compare-and-swap:
	// under the advisory session lock it never fails, but a skipped or broken
	// lock must surface as a conflict rather than silently last-writer-win
	// the durable plan.
	attemptResult, err := tx.Exec(ctx, `
		UPDATE playback_v3_attempts SET
			effective_media_file_id = $2, current_plan_id = $3,
			current_replan_request_id = $4, current_plan = $5, frozen_recipe = $6,
			-- A hold released while this replan ran stays released.
			normalized_request = CASE WHEN normalized_request ? 'multipart_start'
				AND NOT normalized_request->'multipart_start' ? 'hold_until_seconds'
				THEN $7::jsonb #- '{multipart_start,hold_until_seconds}' ELSE $7::jsonb END, start_response = $8, expires_at = $9, desired_tracks = $11,
			plan_attribution = $12, updated_at = NOW()
		WHERE session_id = $1::uuid AND current_replan_request_id = $10 AND stopped_at IS NULL`,
		sessionID, record.EffectiveMediaFileID, record.CurrentPlanID, record.CurrentReplanRequestID, planJSON, recipeJSON, requestJSON, startResponseJSON, record.ExpiresAt, baseReplanRequestID, desiredJSON, attributionJSON)
	if err != nil {
		return err
	}
	if attemptResult.RowsAffected() != 1 {
		var stopped *time.Time
		if scanErr := tx.QueryRow(ctx, `SELECT stopped_at FROM playback_v3_attempts WHERE session_id = $1::uuid`, sessionID).Scan(&stopped); scanErr == nil {
			if stopped != nil {
				return playback.ErrAttemptStoppedV3
			}
			return playback.ErrReplanSupersededV3
		}
		return playback.ErrSessionNotFound
	}
	replanResult, err := tx.Exec(ctx, `
		UPDATE playback_v3_replans SET state = 'completed', response = $4, updated_at = NOW()
		WHERE session_id = $1::uuid AND replan_request_id = $2
		  AND state = 'active' AND lease_owner = $3`, sessionID, requestID, leaseToken, response)
	if err != nil {
		return err
	}
	if replanResult.RowsAffected() != 1 {
		var exists bool
		if scanErr := tx.QueryRow(ctx, `SELECT true FROM playback_v3_replans WHERE session_id = $1::uuid AND replan_request_id = $2`, sessionID, requestID).Scan(&exists); scanErr == nil {
			return playback.ErrReplanSupersededV3
		}
		return playback.ErrSessionNotFound
	}
	return tx.Commit(ctx)
}

func (s *Postgres) RecordRouteEvent(ctx context.Context, record playback.RouteEventRecordV3) (bool, error) {
	if record.Diagnostics == nil {
		record.Diagnostics = map[string]string{}
	}
	diagnostics, err := json.Marshal(record.Diagnostics)
	if err != nil {
		return false, err
	}
	// A v2 report carries an event id: the partial unique index makes a retry
	// after a lost 202 a no-op instead of a second row, which RowsAffected
	// reports as zero. Legacy v1 reports have no id and keep their
	// unconditional insert.
	tag, err := s.db.Exec(ctx, `
		INSERT INTO playback_route_events (
			playback_attempt_id, session_id, plan_id, plan_attempt_id, plan_attempt_key,
			event, failure_classification, fallback_reason, output_context_id,
			diagnostics, user_id, profile_id, client_name, client_version, client_build,
			client_channel, client_model, event_id
		) VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''),
		          $6, NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), $10, $11, $12,
		          NULLIF($13, ''), NULLIF($14, ''), NULLIF($15, ''), NULLIF($16, ''),
		          NULLIF($17, ''), NULLIF($18, '')::uuid)
		ON CONFLICT (playback_attempt_id, event_id) WHERE event_id IS NOT NULL DO NOTHING`,
		record.PlaybackAttemptID, record.SessionID, record.PlanID, record.PlanAttemptID, record.PlanAttemptKey,
		record.Event, record.FailureClassification, record.FallbackReason, record.OutputContextID,
		diagnostics, record.UserID, record.ProfileID, record.ClientName, record.ClientVersion,
		record.ClientBuild, record.ClientChannel, record.ClientModel, record.EventID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// decodePauseSequence reads which sample last changed the pause state. ApplyProgress
// stores it with the sample; a server too old to do so leaves it out.
func decodePauseSequence(data []byte) (int64, error) {
	if len(data) == 0 {
		return 0, nil
	}
	var stored struct {
		PauseSequence int64 `json:"pause_sequence"`
	}
	err := json.Unmarshal(data, &stored)
	return stored.PauseSequence, err
}

func decodeProgressSample(data []byte) (*playback.ProgressSampleV3, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var sample playback.ProgressSampleV3
	if err := json.Unmarshal(data, &sample); err != nil {
		return nil, err
	}
	return &sample, nil
}

// progressAppliesSQL is the attempt a progress sample applies to: live, past
// any Watch Party preparation, and behind the sample's sequence.
const progressAppliesSQL = `session_id = $1::uuid AND expires_at > NOW() AND stopped_at IS NULL
		      AND party_preparation_revision IS NULL AND last_sequence < $2`

const lockProgressAttemptSQL = `
		SELECT COALESCE((last_sample->>'is_paused')::boolean, FALSE) FROM playback_v3_attempts
		WHERE ` + progressAppliesSQL + `
		FOR NO KEY UPDATE`

// savesSinceLastSampleSQL is true for a screen that took over saving for its
// Remote group after its last report. Its next one is new even if it only
// repeats a paused position, or the screen could never save.
const savesSinceLastSampleSQL = `EXISTS (
			          SELECT FROM playback_remote_history h
			          WHERE h.user_id = playback_v3_attempts.user_id AND h.profile_id = playback_v3_attempts.profile_id
			            AND h.playback_attempt_id = playback_v3_attempts.playback_attempt_id
			            AND h.writer_since > (last_sample->>'accepted_at')::timestamptz)`

// applyProgressSQL stores a sample and moves the announced pause state with
// it. A sample that does not apply moves nothing.
const applyProgressSQL = `
		WITH applied AS (
			UPDATE playback_v3_attempts
			SET last_sequence = $2, updated_at = NOW(),
			    last_sample = $3::jsonb || jsonb_build_object('accepted_at', CASE
			        WHEN ($3::jsonb->>'is_paused')::boolean AND (last_sample->>'is_paused')::boolean
			         AND last_sample->'position' = $3::jsonb->'position' AND last_sample ? 'accepted_at'
			         AND NOT ` + savesSinceLastSampleSQL + `
			        THEN last_sample->'accepted_at' ELSE to_jsonb(clock_timestamp()) END,
			        'pause_sequence', CASE
			        WHEN ($3::jsonb->>'is_paused')::boolean = COALESCE((last_sample->>'is_paused')::boolean, FALSE)
			        THEN COALESCE(last_sample->'pause_sequence', '0'::jsonb) ELSE $3::jsonb->'sequence' END)
			WHERE ` + progressAppliesSQL + `
			RETURNING (last_sample->>'accepted_at')::timestamptz AS accepted_at
		), changed AS (
			UPDATE playback_session_lifecycle
			SET state = $4, seq = nextval('playback_session_lifecycle_seq'), updated_at = NOW()
			WHERE session_id = $1::uuid AND state NOT IN ('stopped', $4)
			  AND (SELECT count(*) FROM applied) = 1
			RETURNING seq, updated_at
		)
		SELECT applied.accepted_at, changed.seq, changed.updated_at
		FROM applied LEFT JOIN changed ON TRUE`

func (s *Postgres) ApplyProgress(ctx context.Context, sessionID string, sample playback.ProgressSampleV3) (playback.ProgressReceiptV3, error) {
	sampleJSON, err := json.Marshal(sample)
	if err != nil {
		return playback.ProgressReceiptV3{}, err
	}
	state := "playing"
	if sample.IsPaused {
		state = "paused"
	}
	// The sample and the session's announced pause state commit together: the
	// batch is one implicit transaction. The attempt's row lock, held to the
	// commit, orders concurrent samples, and the statement after it reads a
	// fresh snapshot, so the announced state is always the latest accepted
	// sample's. The stored sample carries its accept time (accepted_at), which
	// a replan's updated_at does not move; a stop receipt copies it. It orders
	// this session's position against other sessions, so a paused client that
	// only repeats its position keeps the time it last played.
	// A sample that applies locks the row first and is stamped by the later
	// statement: an UPDATE computes its SET values before it waits on a FOR
	// UPDATE holder (the previous sample's progress writer), and the stamp must
	// follow that writer's commit. A sample that does not apply matches no row
	// in either statement, so it takes no lock and changes nothing.
	batch := &pgx.Batch{}
	receipt := playback.ProgressReceiptV3{Outcome: playback.ProgressAppliedV3, Accepted: &sample}
	batch.Queue(lockProgressAttemptSQL, sessionID, sample.Sequence).QueryRow(func(row pgx.Row) error {
		var wasPaused bool
		if err := row.Scan(&wasPaused); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		receipt.PauseChanged = sample.IsPaused != wasPaused
		return nil
	})
	applied := false
	batch.Queue(applyProgressSQL, sessionID, sample.Sequence, sampleJSON, state).QueryRow(func(row pgx.Row) error {
		var changedSeq *int64
		var changedAt *time.Time
		if err := row.Scan(&receipt.AcceptedAt, &changedSeq, &changedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		applied = true
		if changedSeq != nil && changedAt != nil {
			receipt.Lifecycle = &playback.LifecycleChangeV3{Seq: *changedSeq, At: *changedAt, Paused: sample.IsPaused}
		}
		return nil
	})
	// Close reports a failed commit too.
	if err := s.db.SendBatch(ctx, batch).Close(); err != nil {
		return playback.ProgressReceiptV3{}, err
	}
	if applied {
		return receipt, nil
	}
	var lastSequence int64
	var lastJSON []byte
	var stoppedAt *time.Time
	var acceptedAt pgtype.Timestamptz
	err = s.db.QueryRow(ctx, `
		SELECT last_sequence, last_sample, stopped_at, (last_sample->>'accepted_at')::timestamptz FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND expires_at > NOW()`, sessionID).Scan(&lastSequence, &lastJSON, &stoppedAt, &acceptedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return playback.ProgressReceiptV3{}, playback.ErrSessionNotFound
	}
	if err != nil {
		return playback.ProgressReceiptV3{}, err
	}
	if stoppedAt != nil {
		return playback.ProgressReceiptV3{}, playback.ErrAttemptStoppedV3
	}
	last, err := decodeProgressSample(lastJSON)
	if err != nil {
		return playback.ProgressReceiptV3{}, err
	}
	return playback.ResolveUnappliedProgressV3(lastSequence, last, sample, acceptedAt.Time)
}

// ReleaseMultipartHold drops the attempt's hold (playback.MultipartStartV3).
func (s *Postgres) ReleaseMultipartHold(ctx context.Context, sessionID string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE playback_v3_attempts SET normalized_request = normalized_request #- '{multipart_start,hold_until_seconds}'
		WHERE session_id = $1::uuid AND normalized_request #> '{multipart_start,hold_until_seconds}' IS NOT NULL`, sessionID)
	return err
}

func (s *Postgres) StopAttempt(ctx context.Context, sessionID, stopID string, final *playback.ProgressSampleV3) (playback.StopReceiptV3, bool, error) {
	if _, err := uuid.Parse(stopID); err != nil {
		return playback.StopReceiptV3{}, false, playback.ErrInvalidStopIDV3
	}
	var finalSequence *int64
	var finalJSON []byte
	if final != nil {
		finalSequence = &final.Sequence
		var err error
		if finalJSON, err = json.Marshal(final); err != nil {
			return playback.StopReceiptV3{}, false, err
		}
	}
	// SET expressions all read the pre-update row, so the "final sample is
	// newer" test repeats verbatim for the sequence, the sample and the
	// receipt's accepted sample. played_at is the time before the stop: a stop
	// that arrives late must not outrank a session that has played since.
	var receiptJSON []byte
	err := s.db.QueryRow(ctx, `
		UPDATE playback_v3_attempts
		SET stopped_at = NOW(),
		    stop_id = $2::uuid,
		    last_sequence = CASE WHEN party_preparation_revision IS NULL AND $3::bigint > last_sequence THEN $3::bigint ELSE last_sequence END,
		    last_sample = CASE WHEN party_preparation_revision IS NULL AND $3::bigint > last_sequence THEN $4::jsonb || jsonb_build_object('accepted_at', clock_timestamp()) ELSE last_sample END,
		    stop_receipt = jsonb_strip_nulls(jsonb_build_object(
		        'stop_id', $2::uuid::text, 'unplayed', party_preparation_revision IS NOT NULL,
		        'accepted', CASE WHEN party_preparation_revision IS NULL AND $3::bigint > last_sequence THEN $4::jsonb ELSE last_sample END,
		        'accepted_sample_at', CASE WHEN party_preparation_revision IS NULL AND $3::bigint > last_sequence THEN to_jsonb(clock_timestamp()) ELSE last_sample->'accepted_at' END,
		        'played_at', COALESCE(last_sample->'accepted_at', to_jsonb(created_at)))),
		    updated_at = NOW()
		WHERE session_id = $1::uuid AND expires_at > NOW() AND stopped_at IS NULL
		RETURNING stop_receipt`, sessionID, stopID, finalSequence, finalJSON).Scan(&receiptJSON)
	if err == nil {
		var receipt playback.StopReceiptV3
		if err := json.Unmarshal(receiptJSON, &receipt); err != nil {
			return playback.StopReceiptV3{}, false, err
		}
		return receipt, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return playback.StopReceiptV3{}, false, err
	}
	err = s.db.QueryRow(ctx, `
		SELECT stop_receipt FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND stopped_at IS NOT NULL
		  AND (expires_at > NOW() OR (stop_id = $2::uuid AND `+replayableRemoteStopSQL+`))`,
		sessionID, stopID).Scan(&receiptJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return playback.StopReceiptV3{}, false, playback.ErrSessionNotFound
	}
	if err != nil {
		return playback.StopReceiptV3{}, false, err
	}
	var receipt playback.StopReceiptV3
	if err := json.Unmarshal(receiptJSON, &receipt); err != nil {
		return playback.StopReceiptV3{}, false, err
	}
	return receipt, false, nil
}

// ExpireIdleAttempt stops a live attempt under stopID only while it has
// accepted no progress since idleBefore. The predicate runs under the row
// lock ApplyProgress takes, so a sample that lands first keeps it live.
func (s *Postgres) ExpireIdleAttempt(ctx context.Context, sessionID, stopID string, idleBefore time.Time) (bool, error) {
	if _, err := uuid.Parse(stopID); err != nil {
		return false, playback.ErrInvalidStopIDV3
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE playback_v3_attempts
		SET stopped_at = NOW(),
		    stop_id = $2::uuid,
		    stop_receipt = jsonb_strip_nulls(jsonb_build_object('stop_id', $2::uuid::text, 'accepted', last_sample, 'accepted_sample_at', last_sample->'accepted_at')),
		    updated_at = NOW()
		WHERE session_id = $1::uuid AND expires_at > NOW() AND stopped_at IS NULL AND updated_at < $3`,
		sessionID, stopID, idleBefore)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ExpirePausedAttempt stops a live attempt under stopID only while it is
// paused and has been since before the timeout: its last accepted sample is
// paused and its native lifecycle row has said paused for at least timeout,
// by the database's clock. What the sweep selected by is checked again here:
// the client still reports (it accepted a sample within
// PausedStreamSlotGrace), it still plays mediaFileID (the file the sweep
// found is not audio-only), no Cast receiver renders the attempt, and no open
// Watch Together room lists the session.
//
// The attempt is locked first, the lock ApplyProgress takes, so a resume
// either commits before (and the lock re-reads the row it changed) or waits
// for this claim. The lifecycle row is read by a second statement, whose
// snapshot is taken after the lock is held: a single UPDATE joining the
// lifecycle row would judge it as of the statement's start and could end a
// session a resume committed while the claim waited.
func (s *Postgres) ExpirePausedAttempt(ctx context.Context, sessionID, stopID string, mediaFileID int, timeout time.Duration) (bool, error) {
	if _, err := uuid.Parse(stopID); err != nil {
		return false, playback.ErrInvalidStopIDV3
	}
	if timeout <= 0 {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND expires_at > NOW() AND stopped_at IS NULL
		  AND COALESCE((last_sample->>'is_paused')::boolean, false)
		  AND updated_at >= NOW() - make_interval(secs => $3)
		  AND effective_media_file_id = $4
		  AND COALESCE(normalized_request #>> '{client_playback_context,output,current_sink}', '') <> $2
		FOR UPDATE`, sessionID, playback.CastReceiverSinkV3, playback.PausedStreamSlotGrace.Seconds(), mediaFileID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var paused bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM playback_session_lifecycle lc
		WHERE lc.session_id = $1::uuid AND lc.frontend = 'native' AND lc.state = 'paused'
		  AND lc.updated_at <= NOW() - make_interval(secs => $2)
		  AND `+playback.NotInOpenWatchTogetherRoomSQL, sessionID, timeout.Seconds()).Scan(&paused)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE playback_v3_attempts
		SET stopped_at = NOW(),
		    stop_id = $2::uuid,
		    stop_receipt = jsonb_strip_nulls(jsonb_build_object('stop_id', $2::uuid::text, 'accepted', last_sample, 'accepted_sample_at', last_sample->'accepted_at')),
		    updated_at = NOW()
		WHERE session_id = $1::uuid`, sessionID, stopID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ExpireLeftBehindAttempt stops a live attempt under stopID only while
// playback.LeftBehindSQL holds for it and it still plays mediaFileID (the file
// the sweep found is not audio-only). As in ExpirePausedAttempt, the attempt
// is locked first and judged by a later statement, so a report either commits
// before the claim and keeps the session, or waits for it. The lifecycle row
// is locked too, since SaveProgress and a confirmed pause can move it without
// changing the attempt. A busy lifecycle row waits for the next sweep.
func (s *Postgres) ExpireLeftBehindAttempt(ctx context.Context, sessionID, stopID string, mediaFileID int) (bool, error) {
	if _, err := uuid.Parse(stopID); err != nil {
		return false, playback.ErrInvalidStopIDV3
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id = $1::uuid FOR UPDATE`, sessionID); err != nil {
		return false, err
	}
	locked, err := tx.Exec(ctx, `SELECT 1 FROM playback_session_lifecycle WHERE session_id = $1::uuid FOR SHARE SKIP LOCKED`, sessionID)
	if err != nil || locked.RowsAffected() == 0 {
		return false, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE playback_v3_attempts a
		SET stopped_at = NOW(),
		    stop_id = $3::uuid,
		    stop_receipt = jsonb_strip_nulls(jsonb_build_object('stop_id', $3::uuid::text, 'accepted', a.last_sample, 'accepted_sample_at', a.last_sample->'accepted_at')),
		    updated_at = NOW()
		FROM playback_session_lifecycle lc
		WHERE a.session_id = $2::uuid AND lc.session_id = a.session_id AND a.effective_media_file_id = $4
		  AND `+playback.LeftBehindSQL, playback.PausedStreamSlotGrace.Seconds(), sessionID, stopID, mediaFileID)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Postgres) RecordStopReceipt(ctx context.Context, sessionID string, receipt playback.StopReceiptV3) error {
	if _, err := uuid.Parse(receipt.StopID); err != nil {
		return playback.ErrInvalidStopIDV3
	}
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(ctx, `
		UPDATE playback_v3_attempts SET stop_receipt = $2, updated_at = NOW()
		WHERE session_id = $1::uuid AND stopped_at IS NOT NULL AND stop_id = $3::uuid`,
		sessionID, receiptJSON, receipt.StopID)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return playback.ErrSessionNotFound
	}
	return nil
}

func (s *Postgres) ClaimStopFinalization(ctx context.Context, sessionID string, leaseUntil time.Time) (bool, error) {
	// One UPDATE claims the lease only when nobody finalized and no live
	// lease exists. A Remote stop can cross expiry between winning the
	// attempt and claiming this lease. Only its finalizer needs the row.
	result, err := s.db.Exec(ctx, `
		UPDATE playback_v3_attempts
		SET stop_receipt = jsonb_set(stop_receipt, '{finalizing_until}', to_jsonb($2::timestamptz), true),
		    updated_at = NOW()
		WHERE session_id = $1::uuid AND (expires_at > NOW() OR `+replayableRemoteStopSQL+`) AND stopped_at IS NOT NULL
		  AND NOT `+remoteStopFinalizedSQL+`
		  AND COALESCE((stop_receipt->>'finalizing_until')::timestamptz, 'epoch'::timestamptz) < NOW()`,
		sessionID, leaseUntil)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() == 1 {
		return true, nil
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT true FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND (expires_at > NOW() OR `+replayableRemoteStopSQL+`) AND stopped_at IS NOT NULL`, sessionID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, playback.ErrSessionNotFound
		}
		return false, err
	}
	return false, nil
}

func (s *Postgres) CleanupExpired(ctx context.Context, now time.Time) (int64, error) {
	if _, err := s.db.Exec(ctx, `DELETE FROM playback_route_events WHERE received_at < $1`, now.Add(-30*24*time.Hour)); err != nil {
		return 0, err
	}
	result, err := s.db.Exec(ctx, `DELETE FROM playback_v3_attempts WHERE expires_at <= $1 AND NOT `+pendingRemoteStopSQL, now)
	if err != nil {
		return 0, err
	}
	if err := s.cleanupStartRefusals(ctx); err != nil {
		return 0, err
	}
	if err := s.cleanupPlanOutcomes(ctx); err != nil {
		return 0, err
	}
	return result.RowsAffected(), nil
}

// PlanDelivery resolves the reported plan, including one replaced by a replan.
// Looking only at current_plan would attribute the old plan's stalls to its replacement.
func (s *Postgres) PlanDelivery(ctx context.Context, attempt, plan string) (string, error) {
	var delivery string
	err := s.db.QueryRow(ctx, `SELECT p->>'delivery' FROM (
 SELECT start_response->'playback_plan' p FROM playback_v3_attempts WHERE playback_attempt_id=$1
 UNION ALL SELECT current_plan FROM playback_v3_attempts WHERE playback_attempt_id=$1
 UNION ALL SELECT r.response->'playback_plan' FROM playback_v3_replans r JOIN playback_v3_attempts a ON a.session_id=r.session_id WHERE a.playback_attempt_id=$1
 ) plans WHERE p->>'plan_id'=$2 LIMIT 1`, attempt, plan).Scan(&delivery)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return delivery, err
}

// marshalPlanAttribution stores a nil value as SQL NULL, the value rows written
// before the column existed carry.
func marshalPlanAttribution(value *playback.PlanAttributionV3) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	return json.Marshal(value)
}

// unmarshalPlanAttribution reads a SQL NULL as nil.
func unmarshalPlanAttribution(raw []byte) (*playback.PlanAttributionV3, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var value playback.PlanAttributionV3
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// marshalDesiredTracks stores a nil intent as SQL NULL, the value rows
// written before the column existed carry.
func marshalDesiredTracks(desired *playback.DesiredTracksV3) ([]byte, error) {
	if desired == nil {
		return nil, nil
	}
	return json.Marshal(desired)
}

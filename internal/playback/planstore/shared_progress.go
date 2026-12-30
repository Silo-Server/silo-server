package planstore

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/playback"
)

var _ playback.SharedProgressStore = (*Postgres)(nil)

func isUUID(id string) bool { return uuid.Validate(id) == nil }

// SaveProgress records on each session's lifecycle row how long ago it made
// progress. A session whose ID is not a UUID has no row. Like every statement
// that locks several lifecycle rows, it locks them in session order, so two of
// them cannot deadlock. A busy row waits for a later sweep. Return the IDs
// written so the caller retries only outstanding progress.
func (s *Postgres) SaveProgress(ctx context.Context, ages map[string]time.Duration) (map[string]bool, error) {
	ids := make([]string, 0, len(ages))
	seconds := make([]float64, 0, len(ages))
	for id, age := range ages {
		if !isUUID(id) {
			continue
		}
		ids = append(ids, id)
		seconds = append(seconds, age.Seconds())
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		WITH locked AS MATERIALIZED (
			SELECT lc.session_id, v.age FROM playback_session_lifecycle lc
			JOIN unnest($1::uuid[], $2::float8[]) AS v(session_id, age) ON lc.session_id = v.session_id
			WHERE lc.state <> 'stopped'
			ORDER BY lc.session_id FOR UPDATE OF lc SKIP LOCKED
		)
		UPDATE playback_session_lifecycle lc
		SET activity_at = GREATEST(lc.activity_at, NOW() - make_interval(secs => locked.age))
		FROM locked WHERE lc.session_id = locked.session_id AND lc.state <> 'stopped'
		RETURNING lc.session_id::text`, ids, seconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	saved := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		saved[id] = true
	}
	return saved, rows.Err()
}

// ProgressAges reads one batch of session IDs, omitting
// stopped plays and plays with no progress recorded yet.
func (s *Postgres) ProgressAges(ctx context.Context, ids []string) (map[string]time.Duration, error) {
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if isUUID(id) {
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT lc.session_id::text, EXTRACT(EPOCH FROM NOW() - lc.activity_at)::float8
		FROM playback_session_lifecycle lc
		WHERE lc.session_id = ANY($1::uuid[]) AND `+playback.SharedProgressSQL+` IS NOT NULL`, valid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ages := make(map[string]time.Duration, len(valid))
	for rows.Next() {
		var id string
		var seconds float64
		if err := rows.Scan(&id, &seconds); err != nil {
			return nil, err
		}
		ages[id] = time.Duration(seconds * float64(time.Second))
	}
	return ages, rows.Err()
}

// A confirmed pause updates the lifecycle even before the next report.
// Allow a resumed player to consume buffered media before its next request.
// Only state transitions change updated_at, so heartbeats cannot extend it.
const stalledLifecycleSQL = `lc.activity_at <= NOW() - make_interval(secs => $2)
	AND lc.state <> 'stopped' AND (lc.frontend <> 'native' OR
		(lc.state = 'playing' AND lc.updated_at <= NOW() - make_interval(secs => $3)))`

// StalledCandidates skips transactions for copies that have paused or
// progressed elsewhere. ExpireStalled rechecks each survivor under lock.
func (s *Postgres) StalledCandidates(ctx context.Context, ids []string) ([]string, error) {
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if isUUID(id) {
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT candidate_id::text FROM unnest($1::uuid[]) ids(candidate_id)
		LEFT JOIN playback_session_lifecycle lc ON lc.session_id = candidate_id
		LEFT JOIN playback_v3_attempts a ON a.session_id = candidate_id AND a.expires_at > NOW()
		WHERE a.stopped_at IS NOT NULL OR (a.session_id IS NULL AND lc.state = 'stopped')
			OR (NOT COALESCE((a.last_sample->>'is_paused')::boolean, FALSE) AND `+stalledLifecycleSQL+`)`,
		valid, (playback.NoProgressSessionGrace + playback.SharedProgressMargin).Seconds(), playback.ResumeProgressGrace.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ExpireStalled ends a native or Audiobookshelf play under stopID only if no
// server has seen it progress for playback.NoProgressSessionGrace plus
// playback.SharedProgressMargin, by the database's clock.
//
// The attempt is locked first, as every other stop does, so it ends once, and
// the lifecycle row is read by a second statement, which sees progress saved
// before it took the lock. A busy attempt waits for the next sweep. If the
// last accepted sample is paused, the paused timeout decides when it ends.
// For Audiobookshelf the open book session is what lets a request
// start a new transcode. Close it under the same lifecycle lock.
func (s *Postgres) ExpireStalled(ctx context.Context, sessionID, stopID string) (bool, error) {
	if !isUUID(stopID) {
		return false, playback.ErrInvalidStopIDV3
	}
	if !isUUID(sessionID) {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var stopped, paused bool
	err = tx.QueryRow(ctx, `
		SELECT stopped_at IS NOT NULL, COALESCE((last_sample->>'is_paused')::boolean, FALSE)
		FROM playback_v3_attempts
		WHERE session_id = $1::uuid AND expires_at > NOW()
		FOR UPDATE NOWAIT`, sessionID).Scan(&stopped, &paused)
	// SKIP LOCKED would mistake a busy attempt for a missing one.
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return false, nil
	}
	hasAttempt := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if stopped {
		return true, nil
	}
	if paused {
		return false, nil
	}
	var state, frontend string
	var stalled bool
	err = tx.QueryRow(ctx, `
		SELECT lc.state, lc.frontend, COALESCE(`+stalledLifecycleSQL+`, FALSE)
		FROM playback_session_lifecycle lc WHERE lc.session_id = $1 FOR SHARE SKIP LOCKED`, sessionID,
		(playback.NoProgressSessionGrace+playback.SharedProgressMargin).Seconds(), playback.ResumeProgressGrace.Seconds()).Scan(&state, &frontend, &stalled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if !hasAttempt {
		if !stalled || frontend != "abs" {
			return stalled || state == "stopped", nil
		}
		if _, err := tx.Exec(ctx, `UPDATE abs_playback_sessions SET closed_at = NOW()
			WHERE id = $1 AND client_session_id IS NULL AND closed_at IS NULL`, sessionID); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return true, nil
	}
	if !stalled {
		return false, nil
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

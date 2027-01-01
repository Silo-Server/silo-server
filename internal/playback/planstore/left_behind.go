package planstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// ExpireLeftBehindAttempt stops a live attempt under stopID only while
// playback.LeftBehindSQL holds for it and it still plays mediaFileID (the file
// the sweep found is not audio-only). As in ExpirePausedAttempt, the attempt
// is locked first and judged by a later statement, so a report either commits
// before the claim and keeps the session, or waits for it. The lifecycle row
// is locked too, since SaveProgress and a confirmed pause can move it without
// changing the attempt. If either row is busy, the session waits for a later
// sweep, so it can't hold up the ones after it.
func (s *Postgres) ExpireLeftBehindAttempt(ctx context.Context, sessionID, stopID string, mediaFileID int) (bool, error) {
	if _, err := uuid.Parse(stopID); err != nil {
		return false, playback.ErrInvalidStopIDV3
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := tx.Exec(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id = $1::uuid FOR UPDATE SKIP LOCKED`, sessionID)
	if err != nil || locked.RowsAffected() == 0 {
		return false, err
	}
	locked, err = tx.Exec(ctx, `SELECT 1 FROM playback_session_lifecycle WHERE session_id = $1::uuid FOR SHARE SKIP LOCKED`, sessionID)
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

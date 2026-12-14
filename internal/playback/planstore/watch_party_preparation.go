package planstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The room can change between reading its snapshot and committing the first
// frame. Lock the matching room first, then promote only its current attached
// session. A scheduled play has a future anchor until it actually runs.
func (s *Postgres) ActivateWatchPartyPreparation(ctx context.Context, roomID, sessionID string, revision int64) (bool, error) {
	tag, err := s.db.Exec(ctx, `
 WITH released AS MATERIALIZED (
  SELECT id, selected_file_id
  FROM watch_together_rooms r
  WHERE id=$1 AND phase='playing' AND playback_state='playing'
   AND selection_revision=$3 AND anchor_updated_at<=clock_timestamp()
   AND EXISTS (
    SELECT 1 FROM jsonb_each(CASE WHEN jsonb_typeof(r.runtime->'members')='object' THEN r.runtime->'members' ELSE '{}'::jsonb END) AS member
    WHERE member.value->>'session_id'=$2::text AND member.value->>'connected'='true'
   )
  FOR SHARE
 )
 UPDATE playback_v3_attempts a
 SET party_preparation_revision=NULL, updated_at=NOW()
 FROM released
 WHERE a.session_id=$2::text::uuid AND a.party_preparation_revision=$3
  AND a.stopped_at IS NULL AND a.expires_at>NOW()
  AND a.normalized_request #>> '{watch_party_preparation,room_id}'=released.id
  AND a.effective_media_file_id=released.selected_file_id`, roomID, sessionID, revision)
	return tag.RowsAffected() == 1, err
}

// A canceled stream has no playback to finalize. Seal its stop receipt in
// the same statement so a later stop or an in-flight progress report on a
// different server cannot create an orphaned history or provider event.
func (s *Postgres) CancelWatchPartyPreparations(ctx context.Context, roomID, transitionID string, before time.Time) ([]string, error) {
	rows, err := s.db.Query(ctx, `
 UPDATE playback_v3_attempts
 SET stopped_at=NOW(), updated_at=NOW(),stop_id=$1::uuid,
  stop_receipt=jsonb_build_object('stop_id',$1::uuid::text,'unplayed',true,'finalized',true)
 WHERE party_preparation_revision IS NOT NULL AND stopped_at IS NULL
 AND (
  ($2::text<>'' AND normalized_request #>> '{watch_party_preparation,room_id}'=$2
      AND normalized_request #>> '{watch_party_preparation,transition_id}'=$3)
  OR ($2='' AND $3::text='' AND created_at<$4)
 )
 RETURNING session_id::text`, uuid.NewString(), roomID, transitionID, before)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// PartyPreparationChanges avoids decoding a full plan per viewer on every
// server just to discover that another replica accepted the first frame.
func (s *Postgres) PartyPreparationChanges(ctx context.Context, ids []string) ([]playback.PartyPreparationChange, error) {
	rows, err := s.db.Query(ctx, `
 SELECT local.id::text, a.session_id IS NULL OR a.stopped_at IS NOT NULL
 FROM unnest($1::uuid[]) AS local(id)
 LEFT JOIN playback_v3_attempts a ON a.session_id=local.id AND a.expires_at>NOW()
 WHERE a.party_preparation_revision IS NULL OR a.stopped_at IS NOT NULL`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[playback.PartyPreparationChange])
}

package planstore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

// A waiting replica can replay a stop or claim a lapsed lease while the
// attempt still exists. Neither case extends playback.
const remoteStopFinalizedSQL = "COALESCE((stop_receipt->>'finalized')::boolean, FALSE)"

const replayableRemoteStopSQL = `(
	stopped_at IS NOT NULL
	AND EXISTS (SELECT FROM playback_remote_history h
	            WHERE h.user_id = playback_v3_attempts.user_id
	              AND h.profile_id = playback_v3_attempts.profile_id
	              AND h.playback_attempt_id = playback_v3_attempts.playback_attempt_id)
)`

// Keep an unfinished stop for one claim window after the stop or the
// previous lease ends. Cleanup must leave time for a waiter to take over.
const pendingRemoteStopSQL = `(
	` + replayableRemoteStopSQL + `
	AND NOT ` + remoteStopFinalizedSQL + `
	AND GREATEST(stopped_at, (stop_receipt->>'finalizing_until')::timestamptz) + interval '30 seconds' > NOW()
)`

// RemoteHistory checks durable attempts because two stops can arrive without
// a roster update between them. A confirmed follower may close the viewing
// with its own stop, but cannot write ordinary progress. If both stops are
// already durable, only the later one can claim the shared history entry.
func (s *Postgres) RemoteHistory(ctx context.Context, userID int, profileID, sessionID string) (remotehistory.Policy, error) {
	var policy remotehistory.Policy
	var since *time.Time
	var role string
	var hasLaterOutput bool
	err := s.db.QueryRow(ctx, `
        SELECT h.viewing_id::text,h.role,h.writer_since,COALESCE(a.stop_id::text,''),
               EXISTS (SELECT FROM playback_remote_history peer
                       JOIN playback_v3_attempts other USING (user_id,profile_id,playback_attempt_id)
                       WHERE peer.viewing_id=h.viewing_id AND peer.playback_attempt_id<>h.playback_attempt_id
                         AND peer.role IN ('writer','follower','finishing','yield')
                         AND ((other.stopped_at IS NULL AND other.expires_at>NOW())
                              OR (other.stopped_at,other.session_id) > (a.stopped_at,a.session_id)))
        FROM playback_v3_attempts a
        JOIN playback_remote_history h USING (user_id,profile_id,playback_attempt_id)
        WHERE a.session_id=$1::uuid AND a.user_id=$2 AND a.profile_id=$3`, sessionID, userID, profileID).
		Scan(&policy.ViewingID, &role, &since, &policy.StopID, &hasLaterOutput)
	if errors.Is(err, pgx.ErrNoRows) {
		return remotehistory.Policy{Writer: true}, nil
	}
	if err != nil {
		return remotehistory.Policy{}, err
	}
	if since != nil {
		policy.WriterSince = *since
	}
	policy.Writer = role == "writer" || role == "yield" || role == "finishing"
	policy.Checkpoint = role == "yield" || role == "yielded" || (hasLaterOutput && (role == "writer" || role == "finishing"))
	policy.LastFollower = role == "follower" && policy.StopID != "" && !hasLaterOutput
	return policy, nil
}

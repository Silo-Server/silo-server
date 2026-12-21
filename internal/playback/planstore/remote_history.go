package planstore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

// RemoteHistory keeps a stopped session's role through stop finalization.
// For a group an outgoing writer saves its last position but leaves history
// open for the next leader, except when the operation stops every output.
func (s *Postgres) RemoteHistory(ctx context.Context, userID int, profileID, sessionID string) (remotehistory.Policy, error) {
	var policy remotehistory.Policy
	var since *time.Time
	var role string
	var others bool
	err := s.db.QueryRow(ctx, `
        SELECT h.viewing_id::text,h.role,h.writer_since,COALESCE(a.stop_id::text,''),
               EXISTS (SELECT FROM playback_remote_history peer
                       JOIN playback_v3_attempts other USING (user_id,profile_id,playback_attempt_id)
                       WHERE peer.viewing_id=h.viewing_id AND peer.role='follower'
                         AND other.stopped_at IS NULL AND other.expires_at>NOW())
        FROM playback_v3_attempts a
        JOIN playback_remote_history h USING (user_id,profile_id,playback_attempt_id)
        WHERE a.session_id=$1::uuid AND a.user_id=$2 AND a.profile_id=$3`, sessionID, userID, profileID).
		Scan(&policy.ViewingID, &role, &since, &policy.StopID, &others)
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
	policy.Checkpoint = role == "yield" || role == "yielded" || (role == "writer" && others)
	return policy, nil
}

package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

var _ abs.HLSSessionStore = (*ABSPlaybackSessionStore)(nil)

// SetTranscodePlaybackSession records that a /play session plays over HLS,
// with its stream run by executor.
func (s *ABSPlaybackSessionStore) SetTranscodePlaybackSession(ctx context.Context, id string, executor abs.HLSExecutor) error {
	nodeID, nodeURL := hlsExecutorColumns(executor)
	tag, err := s.Pool.Exec(ctx, `
		UPDATE abs_playback_sessions
		SET play_method = $2, transcode_node_id = $3, transcode_node_url = $4,
		    transcode_move_gen = GREATEST(transcode_move_gen, 1)
		WHERE id = $1`, id, abs.PlayMethodTranscode, nodeID, nodeURL)
	if err != nil {
		return fmt.Errorf("abs_playback_session_store: set transcode session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return abs.ErrNotFound
	}
	return nil
}

// GetTranscodePlaybackSession fetches a session that plays over HLS, with
// where its stream runs. It returns abs.ErrNotFound for a missing row and for
// any other play method.
func (s *ABSPlaybackSessionStore) GetTranscodePlaybackSession(ctx context.Context, id string) (abs.HLSSession, error) {
	var sess abs.HLSSession
	var uid int
	var nodeID *int
	var nodeURL *string
	var moveGen int
	err := s.Pool.QueryRow(ctx, `
		SELECT id, user_id, profile_id, content_id, current_position_seconds,
		       started_at, last_sync_at, closed_at, media_file_id,
		       COALESCE(sign_in_family_id, ''), COALESCE(api_key_id, 0),
		       transcode_node_id, transcode_node_url, transcode_move_gen
		FROM abs_playback_sessions
		WHERE id = $1 AND play_method = $2 AND client_session_id IS NULL`, id, abs.PlayMethodTranscode).Scan(
		&sess.ID, &uid, &sess.ProfileID, &sess.ContentID, &sess.CurrentPositionSeconds,
		&sess.StartedAt, &sess.LastSyncAt, &sess.ClosedAt, &sess.MediaFileID,
		&sess.SignInFamilyID, &sess.APIKeyID,
		&nodeID, &nodeURL, &moveGen,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.HLSSession{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.HLSSession{}, fmt.Errorf("abs_playback_session_store: get transcode session: %w", err)
	}
	sess.UserID = strconv.Itoa(uid)
	sess.PlayMethod = abs.PlayMethodTranscode
	sess.Executor = hlsExecutorOf(nodeID, nodeURL, moveGen)
	return sess, nil
}

// MoveTranscodePlaybackSession moves an open transcoded session's stream from
// one executor to another in one compare-and-set, so of the API servers that
// move it at once exactly one wins. When the session no longer runs on from,
// nothing changes and the executor it runs on now is returned with moved
// false; a session that is closed or gone is abs.ErrNotFound.
func (s *ABSPlaybackSessionStore) MoveTranscodePlaybackSession(ctx context.Context, id string, from, to abs.HLSExecutor) (abs.HLSExecutor, bool, error) {
	fromID, fromURL := hlsExecutorColumns(from)
	toID, toURL := hlsExecutorColumns(to)
	var newGen int
	err := s.Pool.QueryRow(ctx, `
		UPDATE abs_playback_sessions
		SET transcode_node_id = $5, transcode_node_url = $6, transcode_move_gen = transcode_move_gen + 1
		WHERE id = $1 AND play_method = $2 AND client_session_id IS NULL AND closed_at IS NULL
		  AND transcode_node_id IS NOT DISTINCT FROM $3
		  AND transcode_node_url IS NOT DISTINCT FROM $4
		  AND ($7 = 0 OR transcode_move_gen = $7)
		RETURNING transcode_move_gen`,
		id, abs.PlayMethodTranscode, fromID, fromURL, toID, toURL, from.MoveGen).Scan(&newGen)
	if err == nil {
		to.MoveGen = newGen
		return to, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return abs.HLSExecutor{}, false, fmt.Errorf("abs_playback_session_store: move transcode session: %w", err)
	}
	// Read in a statement of its own, so it sees the move that won.
	current, err := s.GetTranscodePlaybackSession(ctx, id)
	if err != nil {
		return abs.HLSExecutor{}, false, err
	}
	if current.ClosedAt != nil {
		return abs.HLSExecutor{}, false, abs.ErrNotFound
	}
	return current.Executor, false, nil
}

// hlsExecutorColumns stores the API servers' executor as NULLs.
func hlsExecutorColumns(executor abs.HLSExecutor) (*int, *string) {
	if executor.NodeURL == "" {
		return nil, nil
	}
	return &executor.NodeID, &executor.NodeURL
}

func hlsExecutorOf(nodeID *int, nodeURL *string, moveGen int) abs.HLSExecutor {
	executor := abs.HLSExecutor{MoveGen: moveGen}
	if nodeURL == nil || *nodeURL == "" {
		return executor
	}
	executor.NodeURL = *nodeURL
	if nodeID != nil {
		executor.NodeID = *nodeID
	}
	return executor
}

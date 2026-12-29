package handlers

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

type playbackHistoryReader interface {
	RemoteHistory(ctx context.Context, userID int, profileID, sessionID string) (remotehistory.Policy, error)
}

// Live player state and the admin log stay per session. Profile progress,
// history and provider events belong to one logical viewing. Query at
// delivery so replay, expiry and detached finalization use the same owner.
func (h *PlaybackHandler) playbackHistory(ctx context.Context, session *playback.Session) (remotehistory.Policy, error) {
	store, ok := h.PlanStoreV3.(playbackHistoryReader)
	if !h.RemoteHistoryEnabled || !ok || session.IsJellyfinCompat || lifecycleIDParam(session.ID) == nil {
		return remotehistory.Policy{Writer: true}, nil
	}
	policy, err := store.RemoteHistory(ctx, session.UserID, session.ProfileID, session.ID)
	if err != nil {
		slog.WarnContext(ctx, "failed to read playback history owner", "session", session.ID, "error", err)
		return remotehistory.Policy{}, err
	}
	return policy, nil
}

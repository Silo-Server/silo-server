package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// EndGuestSession ends one guest's playback session.
func (h *PlaybackHandler) EndGuestSession(ctx context.Context, sessionID string) error {
	return watchtogether.ErrGuestsUnavailable
}

// StartPartyGuestSweep ends guest streams that lost their authority, until ctx
// ends. kick runs it at once.
func (h *PlaybackHandler) StartPartyGuestSweep(ctx context.Context, queues *workpoll.Poller) (kick func()) {
	return func() {}
}

package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// SetTVEvents installs where the handler tells a profile's connections that
// what the profile may see of the TV lineup changed. Without it nothing is
// published.
func (h *ProfileHandler) SetTVEvents(events *tv.Events) { h.tvEvents = events }

// tvAccessChanged tells the profile's own connections, and no one else's,
// that an update set its child flag. A child profile sees only the channels
// of the collections granted to it, so the flag decides the profile's whole
// lineup, and nothing else publishes its change: the flag is not part of the
// access scope a connection is closed for. An update that sets the value the
// profile already had cues its connections too, and they send nothing,
// because the profile's lineup revision did not move.
func (h *ProfileHandler) tvAccessChanged(ctx context.Context, req ProfileUpdateRequest, userID int, profileID string) {
	if req.IsChild != nil {
		h.tvEvents.ProfileAccessChanged(ctx, userID, profileID)
	}
}

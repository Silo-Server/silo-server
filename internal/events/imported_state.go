package events

import (
	"context"
	"log/slog"
)

// SignalsNotifier hears that a profile's watch signals changed.
type SignalsNotifier interface {
	NotifySignalsChanged(ctx context.Context, userID int, profileID string)
}

// ImportedStateNotifier announces watch state written outside a viewer's own
// request: received webhooks, watch provider syncs and history imports. Open
// Home pages then read their rows again, and a Home that is still opening does
// not take its marker for proof that nothing changed.
type ImportedStateNotifier struct {
	hub  *Hub
	next SignalsNotifier
}

// NewImportedStateNotifier passes each change on to next, which may be nil.
func NewImportedStateNotifier(hub *Hub, next SignalsNotifier) *ImportedStateNotifier {
	return &ImportedStateNotifier{hub: hub, next: next}
}

func (n *ImportedStateNotifier) NotifySignalsChanged(ctx context.Context, userID int, profileID string) {
	if userID > 0 && profileID != "" {
		// Names no title, so it stays away from plugins and Jellyfin sockets.
		if err := n.hub.PublishJSON(ctx, ChannelUserState, "user_state.changed", map[string]string{
			"profile_id": profileID,
			"change":     "progress",
		}, PublishOptions{UserID: userID, ProfileID: profileID, V2Only: true}); err != nil {
			slog.WarnContext(ctx, "failed to publish imported watch state", "component", "events", "user_id", userID, "profile_id", profileID, "error", err)
		}
	}
	if n.next != nil {
		n.next.NotifySignalsChanged(ctx, userID, profileID)
	}
}

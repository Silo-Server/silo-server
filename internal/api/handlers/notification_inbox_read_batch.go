package handlers

import (
	"context"
	"errors"
	"net/http"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// MaxNotificationsReadBatchItems caps ids on POST /api/v2/notifications/read.
const MaxNotificationsReadBatchItems = 100

// MarkNotificationsReadBatch atomically validates ownership of every delivery
// in ids, marks unread deliveries read in one transaction, publishes one read
// event per delivery that transitioned, and returns how many transitioned.
func (h *NotificationsHandler) MarkNotificationsReadBatch(ctx context.Context, userID int, profile string, ids []string) (int, error) {
	transitioned, err := h.system.Deliveries.MarkReadBatch(ctx, userID, profile, ids)
	if err != nil {
		if errors.Is(err, notifications.ErrDeliveryNotFound) {
			return 0, apiError(http.StatusNotFound, "not_found", "Notification not found")
		}
		return 0, err
	}
	if h.hub != nil {
		for _, id := range transitioned {
			_ = h.hub.PublishJSON(ctx, evt.ChannelNotifications, notifications.EventNotificationRead,
				map[string]any{settingFieldProfileID: profile, "id": id},
				evt.PublishOptions{UserID: userID, ProfileID: profile})
		}
	}
	return len(transitioned), nil
}

package notifications

import (
	"encoding/json"
	"strings"
)

// Plugin notices use record_id. Keep request_id and follower information so
// deliveries already in the inbox still render correctly after an upgrade.
const (
	// DeliveryTypeRequestFulfilled is the operational notice posted once the
	// requested media is present in the catalog
	// (docs/architecture/notifications.md, "Request notifications").
	DeliveryTypeRequestFulfilled = "request.fulfilled"
	// DeliveryTypeRequestApproved notifies the requesting profile that an
	// admin approved their request; auto-approval does not send it.
	DeliveryTypeRequestApproved = "request.approved"
	// DeliveryTypeRequestDeclined notifies the requesting profile that an
	// admin declined their request.
	DeliveryTypeRequestDeclined = "request.declined"
	// DeliveryTypeRequestUpdate carries a request plugin's own words where no
	// other type fits: to an approver, or that a request failed
	// (internal/requestsystem/notices).
	DeliveryTypeRequestUpdate = "request.update"
)

// followedTitleAvailable heads a request.fulfilled copy sent to a follower.
const followedTitleAvailable = "A title you followed is now available"

// RequestFlags is the decoded reason_flags shape for request.* deliveries.
// A delivery without a catalog item carries the title in these fields.
type RequestFlags struct {
	RequestID  string `json:"request_id"`
	TMDBID     int    `json:"tmdb_id"`
	MediaType  string `json:"media_type"`
	Title      string `json:"title,omitempty"`
	Year       int    `json:"year,omitempty"`
	PosterPath string `json:"poster_path,omitempty"`
	// Reason is the admin's decline message, when one was given.
	Reason string `json:"reason,omitempty"`
	// Follower marks a request.fulfilled copy sent to a profile that followed
	// the title rather than requested it, so the copy does not say "your
	// request".
	Follower bool `json:"follower,omitempty"`
	// RecordID and Message are set on a request plugin's notices, which have
	// no RequestID. Message is the plugin's plain text.
	RecordID string `json:"record_id,omitempty"`
	Message  string `json:"message,omitempty"`
}

// line is the plugin's text on one line.
func (f RequestFlags) line() string { return strings.Join(strings.Fields(f.Message), " ") }

// parseRequestFlags decodes a request.* delivery's reason_flags; other types
// decode to the zero value.
func parseRequestFlags(raw []byte) RequestFlags {
	var flags RequestFlags
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &flags)
	}
	return flags
}

// isRequestLifecycleType reports whether the delivery is a request-status
// notice rendered from RequestFlags alone (no catalog join exists yet).
func isRequestLifecycleType(deliveryType string) bool {
	return deliveryType == DeliveryTypeRequestApproved ||
		deliveryType == DeliveryTypeRequestDeclined ||
		deliveryType == DeliveryTypeRequestUpdate
}

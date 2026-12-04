package abs

import (
	"context"
	"log/slog"
	"net/http"
)

// EreaderDevice is one of Audiobookshelf's e-reader devices: a name and the
// address ebooks are mailed to. A device a user saves for themself is
// available to that user only ("specificUsers" naming them).
type EreaderDevice struct {
	Name               string   `json:"name"`
	Email              string   `json:"email"`
	AvailabilityOption string   `json:"availabilityOption"`
	Users              []string `json:"users"`
}

// EreaderDeviceStore persists the devices each user saved for themself
// (abs_ereader_devices).
type EreaderDeviceStore interface {
	// ListDevices returns the principal's devices in the order saved;
	// empty (never nil) when none.
	ListDevices(ctx context.Context, userID, profileID string) ([]EreaderDevice, error)
	// ReplaceDevices stores devices as the principal's whole list.
	ReplaceDevices(ctx context.Context, userID, profileID string, devices []EreaderDevice) error
}

// ereaderDevicesJSON is the {ereaderDevices: [...]} body of the device
// routes.
type ereaderDevicesJSON struct {
	EreaderDevices []EreaderDevice `json:"ereaderDevices"`
}

// userEreaderDevices lists the principal's e-reader devices for the login
// payload and the device routes. A failed read is logged and yields none:
// sign-in must not fail over it.
func (h *Handler) userEreaderDevices(ctx context.Context, a ctxAuth) []EreaderDevice {
	out := []EreaderDevice{}
	if h.deps.EreaderDeviceStore == nil {
		return out
	}
	devices, err := h.deps.EreaderDeviceStore.ListDevices(ctx, a.UserID, a.ProfileID)
	if err != nil {
		slog.WarnContext(ctx, "abs e-reader devices unavailable", "component", "audiobooks", "user", a.UserID, "err", err)
		return out
	}
	return append(out, devices...)
}

// handleListEreaderDevices — GET /api/me/ereader-devices (Silo only; ABS
// sends the list in the login payload): {ereaderDevices: [...]}.
func (h *Handler) handleListEreaderDevices(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, ereaderDevicesJSON{h.userEreaderDevices(r.Context(), a)})
}

// ereaderDevicesBody is the body of POST /api/me/ereader-devices. Device
// fields are untyped because Audiobookshelf checks them itself.
type ereaderDevicesBody struct {
	EreaderDevices *[]struct {
		Name               any   `json:"name"`
		Email              any   `json:"email"`
		AvailabilityOption any   `json:"availabilityOption"`
		Users              []any `json:"users"`
	} `json:"ereaderDevices"`
}

// handleUpdateEreaderDevices — POST /api/me/ereader-devices
// (MeController.updateUserEReaderDevices): replaces the devices the caller
// saved for themself and answers {ereaderDevices: [...]}. Each device must
// name the caller as its only user.
func (h *Handler) handleUpdateEreaderDevices(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	var body ereaderDevicesBody
	if err := decodeABSBody(r, &body); err != nil || body.EreaderDevices == nil {
		writeABSText(w, http.StatusBadRequest, "Invalid payload. ereaderDevices array required")
		return
	}
	devices := make([]EreaderDevice, 0, len(*body.EreaderDevices))
	names := map[string]bool{}
	for _, d := range *body.EreaderDevices {
		name, okName := nonEmptyString(d.Name)
		email, okEmail := nonEmptyString(d.Email)
		if !okName || !okEmail {
			writeABSText(w, http.StatusBadRequest, "Invalid payload. ereaderDevices array items must have name and email")
			return
		}
		if d.AvailabilityOption != "specificUsers" || len(d.Users) != 1 || d.Users[0] != a.UserID {
			writeABSText(w, http.StatusBadRequest, `Invalid payload. ereaderDevices array items must have availabilityOption "specificUsers" and only the current user`)
			return
		}
		if names[name] {
			writeABSText(w, http.StatusBadRequest, `Invalid payload. Duplicate "name" field found.`)
			return
		}
		names[name] = true
		devices = append(devices, EreaderDevice{Name: name, Email: email, AvailabilityOption: "specificUsers", Users: []string{a.UserID}})
	}
	if h.deps.EreaderDeviceStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.EreaderDeviceStore.ReplaceDevices(r.Context(), a.UserID, a.ProfileID, devices); err != nil {
		slog.ErrorContext(r.Context(), "abs e-reader devices update failed", "component", "audiobooks", "user", a.UserID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	payload := ereaderDevicesJSON{devices}
	h.emit(r.Context(), principalAudience(a.UserID, a.ProfileID), "ereader-devices-updated", payload)
	writeJSON(w, http.StatusOK, payload)
}

// handleSendEbookToDevice — POST /api/emails/send-ebook-to-device
// (EmailController.sendEBookToDevice). The device must be one the caller
// saved and the item one they can see. Silo's audiobooks carry no ebook
// file, so a found book answers Audiobookshelf's 404 "Ebook file not found"
// before any mail would be sent.
func (h *Handler) handleSendEbookToDevice(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	var body struct {
		LibraryItemID any `json:"libraryItemId"`
		DeviceName    any `json:"deviceName"`
	}
	_ = decodeABSBody(r, &body)
	deviceName, _ := body.DeviceName.(string)
	found := false
	for _, d := range h.userEreaderDevices(r.Context(), a) {
		if d.Name == deviceName {
			found = true
			break
		}
	}
	if !found {
		writeABSText(w, http.StatusNotFound, "Ereader device not found")
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	itemID, _ := body.LibraryItemID.(string)
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), itemID, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs send ebook: item lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeABSText(w, http.StatusNotFound, "Library item not found")
		return
	}
	writeABSText(w, http.StatusNotFound, "Ebook file not found")
}

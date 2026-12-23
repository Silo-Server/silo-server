package abs

import (
	_ "embed" // ABS's notification event catalog
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/mail"
)

// Notifications (NotificationController) and email (EmailController).
//
// ABS sends notifications through an Apprise API server for its own events
// (podcast episode downloads, backups, RSS feed failures). Silo has no
// Apprise client and none of those events; its notifications are its own
// channels (Discord, webhooks, push) for its own events, set up in Silo's
// admin settings. So these routes report what is true here: no Apprise URL
// and no notifications. Reads, and writes that leave that state as it is,
// answer as ABS does; a write that would configure Apprise or add a
// notification is refused with 400, since nothing would ever be sent.
//
// Email maps onto Silo's SMTP settings, written through Silo's admin
// settings path. Silo never hands out the stored SMTP password, so pass reads
// as null and a null or empty pass leaves it unchanged. Silo has no e-reader
// devices and no test address: the test email goes to the from address.

//go:embed abs_notification_data.json
var absNotificationData json.RawMessage

// absNotificationSettings is ABS NotificationSettings.toJSON with no Apprise
// URL and no notifications, at ABS's defaults.
func absNotificationSettings() map[string]any {
	return map[string]any{
		"id":                   "notification-settings",
		"appriseType":          "api",
		"appriseApiUrl":        nil,
		"notifications":        []any{},
		"maxFailedAttempts":    5,
		"maxNotificationQueue": 20,
		"notificationDelay":    1000,
	}
}

// msgNoApprise refuses a notification write.
const msgNoApprise = "Silo does not send Apprise notifications. Set up notifications in Silo's admin settings."

// handleGetNotifications — GET /api/notifications.
func (h *Handler) handleGetNotifications(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": absNotificationData, keySettings: absNotificationSettings()})
}

// handleNotificationData — GET /api/notificationdata.
func (h *Handler) handleNotificationData(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeJSON(w, http.StatusOK, absNotificationData)
}

// handleUpdateNotificationSettings — PATCH /api/notifications
// (NotificationSettings.update): accepted while it keeps the Apprise URL
// unset and the queue limits at their defaults.
func (h *Handler) handleUpdateNotificationSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	// An absent, null or unreadable limit is reset to its default.
	limit := func(key string, def float64) float64 {
		if n, ok := jsNumber(body[key]); ok {
			return n
		}
		return def
	}
	if jsTruthy(body["appriseApiUrl"]) || limit("maxFailedAttempts", 5) != 5 || limit("maxNotificationQueue", 20) != 20 {
		writeABSText(w, http.StatusBadRequest, msgNoApprise)
		return
	}
	writeABSOK(w)
}

// handleTestNotifications — GET /api/notifications/test: ABS fires its test
// event at the enabled notifications and answers 200; with no Apprise URL it
// sends nothing, as here.
func (h *Handler) handleTestNotifications(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeABSOK(w)
}

// handleCreateNotification — POST /api/notifications: ABS answers its
// settings unchanged for a notification without an event or URLs; a
// complete one would be added, which Silo cannot honor.
func (h *Handler) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	var urls []json.RawMessage
	_ = json.Unmarshal(body["urls"], &urls)
	if !jsTruthy(body["eventName"]) || len(urls) == 0 {
		writeJSON(w, http.StatusOK, absNotificationSettings())
		return
	}
	writeABSText(w, http.StatusBadRequest, msgNoApprise)
}

// handleNotificationByID — PATCH and DELETE /api/notifications/{id} and GET
// /api/notifications/{id}/test: there is no notification to find (ABS's
// 404).
func (h *Handler) handleNotificationByID(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeABSStatus(w, http.StatusNotFound)
}

// Silo SMTP setting keys.
const (
	emailSMTPHost     = mail.SettingSMTPHost
	emailSMTPPort     = mail.SettingSMTPPort
	emailSMTPSecurity = mail.SettingSMTPSecurity
	emailSMTPUsername = mail.SettingSMTPUsername
	emailSMTPPassword = mail.SettingSMTPPassword
	emailFromAddress  = mail.SettingFromAddress
)

// Response keys used more than once.
const (
	keySettings       = "settings"
	keyEreaderDevices = "ereaderDevices"
)

// emailSecurityTLS is Silo's implicit-TLS mode, ABS's secure: true.
const emailSecurityTLS = "tls"

// absEmailSettings is ABS EmailSettings.toJSON from Silo's SMTP settings.
type absEmailSettings struct {
	ID                 string  `json:"id"`
	Host               *string `json:"host"`
	Port               int     `json:"port"`
	Secure             bool    `json:"secure"`
	RejectUnauthorized bool    `json:"rejectUnauthorized"`
	User               *string `json:"user"`
	Pass               *string `json:"pass"`
	TestAddress        *string `json:"testAddress"`
	FromAddress        *string `json:"fromAddress"`
	EreaderDevices     []any   `json:"ereaderDevices"`
}

func optSetting(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// emailSettings reads Silo's SMTP settings as ABS email settings. Silo
// checks the mail server's certificate, so rejectUnauthorized is true.
func (h *Handler) emailSettings(r *http.Request) (absEmailSettings, map[string]string, error) {
	values, err := h.admin.Settings.ReadSettings(r.Context(), emailSMTPHost, emailSMTPPort, emailSMTPSecurity, emailSMTPUsername, emailFromAddress)
	if err != nil {
		return absEmailSettings{}, nil, err
	}
	port, err := strconv.Atoi(values[emailSMTPPort])
	if err != nil {
		port = 587 // Silo's default
	}
	return absEmailSettings{
		ID:                 "email-settings",
		Host:               optSetting(values[emailSMTPHost]),
		Port:               port,
		Secure:             values[emailSMTPSecurity] == emailSecurityTLS,
		RejectUnauthorized: true,
		User:               optSetting(values[emailSMTPUsername]),
		FromAddress:        optSetting(values[emailFromAddress]),
		EreaderDevices:     []any{},
	}, values, nil
}

// adminEmail is EmailController.adminMiddleware: anyone but an
// administrator gets 404.
func (h *Handler) adminEmail(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := h.requireABSAdmin(w, r, http.StatusNotFound); !ok {
		return false
	}
	return !adminUnavailable(w, h.admin.Settings != nil)
}

// handleGetEmailSettings — GET /api/emails/settings.
func (h *Handler) handleGetEmailSettings(w http.ResponseWriter, r *http.Request) {
	if !h.adminEmail(w, r) {
		return
	}
	settings, _, err := h.emailSettings(r)
	if err != nil {
		writeAdminError(w, r, "read email settings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{keySettings: settings})
}

// handleUpdateEmailSettings — PATCH /api/emails/settings
// (EmailSettings.update): host, port, secure, user, pass and fromAddress
// write Silo's SMTP settings. A test address, a disabled certificate check
// or e-reader devices have no Silo equivalent and are refused with 400.
func (h *Handler) handleUpdateEmailSettings(w http.ResponseWriter, r *http.Request) {
	if !h.adminEmail(w, r) {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	current, stored, err := h.emailSettings(r)
	if err != nil {
		writeAdminError(w, r, "read email settings", err)
		return
	}
	if jsTruthy(body["testAddress"]) {
		writeABSText(w, http.StatusBadRequest, "Silo has no email test address; the test email goes to the from address.")
		return
	}
	if v, sent := body["rejectUnauthorized"]; sent && !jsTruthy(v) {
		writeABSText(w, http.StatusBadRequest, "Silo always checks the mail server's certificate.")
		return
	}
	var devices []json.RawMessage
	if json.Unmarshal(body[keyEreaderDevices], &devices) == nil && len(devices) > 0 {
		writeABSText(w, http.StatusBadRequest, msgNoEreaderDevices)
		return
	}
	// Compare with the values in effect, so echoing the settings read back
	// writes nothing.
	effective := map[string]string{
		emailSMTPHost: stored[emailSMTPHost], emailSMTPUsername: stored[emailSMTPUsername],
		emailFromAddress: stored[emailFromAddress], emailSMTPPort: strconv.Itoa(current.Port),
		emailSMTPSecurity: stored[emailSMTPSecurity],
	}
	values := map[string]string{}
	set := func(key, value string) {
		if effective[key] != value {
			values[key] = value
		}
	}
	text := func(field, key string) {
		if v, sent := body[field]; sent {
			if jsIsNull(v) {
				set(key, "")
			} else {
				set(key, jsText(v))
			}
		}
	}
	text("host", emailSMTPHost)
	text("user", emailSMTPUsername)
	text("fromAddress", emailFromAddress)
	if v, sent := body["port"]; sent {
		port, ok := jsNumber(v)
		if !ok || jsIsNull(v) {
			port = 465 // ABS's default for an unreadable port
		}
		set(emailSMTPPort, strconv.Itoa(int(port)))
	}
	if v, sent := body["secure"]; sent {
		switch {
		case jsTruthy(v):
			set(emailSMTPSecurity, emailSecurityTLS)
		case current.Secure:
			set(emailSMTPSecurity, "starttls")
		}
	}
	if pass, ok := jsString(body["pass"]); ok && pass != "" {
		values[emailSMTPPassword] = pass
	}
	if len(values) > 0 {
		if err := h.admin.Settings.WriteSettings(r.Context(), values); err != nil {
			writeAdminError(w, r, "update email settings", err)
			return
		}
	}
	updated, _, err := h.emailSettings(r)
	if err != nil {
		writeAdminError(w, r, "read email settings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{keySettings: updated})
}

// handleTestEmail — POST /api/emails/test: Silo's admin test email to the
// from address. A failure answers 400 with Silo's reason, as ABS answers a
// failed send.
func (h *Handler) handleTestEmail(w http.ResponseWriter, r *http.Request) {
	if !h.adminEmail(w, r) || adminUnavailable(w, h.admin.Email != nil) {
		return
	}
	settings, _, err := h.emailSettings(r)
	if err != nil {
		writeAdminError(w, r, "read email settings", err)
		return
	}
	to := ""
	if settings.FromAddress != nil {
		to = *settings.FromAddress
	}
	if err := h.admin.Email.SendTestEmail(r.Context(), to); err != nil {
		if _, msg, ok := adminErrorStatus(err); ok {
			writeABSText(w, http.StatusBadRequest, msg)
			return
		}
		writeAdminError(w, r, "send test email", err)
		return
	}
	writeABSOK(w)
}

// msgNoEreaderDevices refuses e-reader devices.
const msgNoEreaderDevices = "Silo does not support e-reader devices."

// handleAdminEreaderDevices — POST /api/emails/ereader-devices
// {ereaderDevices}: validated as ABS does; an empty list is the list Silo
// has, any device is refused.
func (h *Handler) handleAdminEreaderDevices(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusNotFound); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	var devices []map[string]json.RawMessage
	if !jsIsArray(body[keyEreaderDevices]) || json.Unmarshal(body[keyEreaderDevices], &devices) != nil {
		writeABSText(w, http.StatusBadRequest, "Invalid payload. ereaderDevices array required")
		return
	}
	for _, d := range devices {
		if !jsTruthy(d["name"]) || !jsTruthy(d["email"]) {
			writeABSText(w, http.StatusBadRequest, "Invalid payload. ereaderDevices array items must have name and email")
			return
		}
	}
	if len(devices) > 0 {
		writeABSText(w, http.StatusBadRequest, msgNoEreaderDevices)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{keyEreaderDevices: []any{}})
}

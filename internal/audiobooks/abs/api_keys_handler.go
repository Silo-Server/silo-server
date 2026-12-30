package abs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// Audiobookshelf's API keys map onto Silo's API keys. Every Silo key is
// listed; the ones this listener accepts (unscoped account keys of enabled
// accounts) are the active ones, and scoped or profile keys show as
// inactive. Silo keys never expire, cannot be paused and always act as the
// account that holds them, so a key with an expiry, an inactive key, and
// moving a key to another user are refused with Audiobookshelf's 400.

// keyUser is the {id, username, type} a key names its user by.
type keyUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Type     string `json:"type"`
}

// absAPIKeyJSON is Audiobookshelf's ApiKey.toJSON. createdByUser is null in
// the list (Silo does not record who minted a key) and absent elsewhere.
type absAPIKeyJSON struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     *string  `json:"description"`
	ExpiresAt       *string  `json:"expiresAt"`
	LastUsedAt      *string  `json:"lastUsedAt"`
	IsActive        bool     `json:"isActive"`
	Permissions     any      `json:"permissions"`
	CreatedAt       string   `json:"createdAt"`
	UpdatedAt       string   `json:"updatedAt"`
	UserID          string   `json:"userId"`
	CreatedByUserID *string  `json:"createdByUserId"`
	User            *keyUser `json:"user"`
	CreatedByUser   any      `json:"createdByUser,omitempty"`
}

func apiKeyJSON(k AdminAPIKey, inList bool) absAPIKeyJSON {
	created := k.CreatedAt.UTC().Format(absISOTime)
	out := absAPIKeyJSON{
		ID:         k.ID,
		Name:       k.Name,
		IsActive:   k.Usable,
		CreatedAt:  created,
		UpdatedAt:  created,
		UserID:     k.UserID,
		User:       &keyUser{ID: k.UserID, Username: k.Username, Type: k.userType()},
		LastUsedAt: keyTime(k.LastUsedAt),
	}
	if inList {
		out.CreatedByUser = jsonNull
	}
	return out
}

// createdAPIKeyJSON is the key POST /api/api-keys answers with, its secret
// first and only this once.
type createdAPIKeyJSON struct {
	APIKey          string   `json:"apiKey"`
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ExpiresAt       *string  `json:"expiresAt"`
	UserID          string   `json:"userId"`
	IsActive        bool     `json:"isActive"`
	CreatedByUserID string   `json:"createdByUserId"`
	UpdatedAt       string   `json:"updatedAt"`
	CreatedAt       string   `json:"createdAt"`
	User            *keyUser `json:"user"`
}

// handleListAPIKeys — GET /api/api-keys (admin)
func (h *Handler) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	keys, err := h.deps.Admin.ListAPIKeys(r.Context())
	if err != nil {
		adminFailed(w, r, "list api keys", err)
		return
	}
	out := make([]absAPIKeyJSON, 0, len(keys))
	for _, k := range keys {
		out = append(out, apiKeyJSON(k, true))
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiKeys": out})
}

// handleCreateAPIKey — POST /api/api-keys (admin)
// ApiKeyController.create: mints an unscoped Silo account key for userId.
// Only root may mint one for root; Silo's Owner rules (another admin's key
// needs the Owner) answer 403 too.
func (h *Handler) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	a, caller, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	body := readABSObjectBody(r)
	name, okName := jsString(body["name"])
	if !okName || name == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if jsTruthy(body["expiresIn"]) {
		// A valid expiry is refused too: Silo keys do not expire.
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	userID, okUser := jsString(body["userId"])
	if !okUser || userID == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	target, err := h.deps.Admin.GetAccount(r.Context(), userID)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if err != nil {
		adminFailed(w, r, "api key user", err)
		return
	}
	if target.root() && !caller.root {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	if !jsTruthy(body["isActive"]) {
		// Audiobookshelf would store an inactive key; a Silo key is always
		// active.
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	key, secret, err := h.deps.Admin.CreateAPIKey(r.Context(), a.UserID, target.ID, name)
	switch {
	case errors.Is(err, ErrAdminForbidden):
		writeABSStatus(w, http.StatusForbidden)
		return
	case errors.Is(err, ErrAdminSecondFactor):
		http.Error(w, "this account uses two-step sign-in; create the API key in Silo instead", http.StatusForbidden)
		return
	case errors.Is(err, ErrCallerSignedOut):
		unauthorized(w)
		return
	case err != nil:
		adminFailed(w, r, "create api key", err)
		return
	}
	created := key.CreatedAt.UTC().Format(absISOTime)
	writeJSON(w, http.StatusOK, map[string]any{"apiKey": createdAPIKeyJSON{
		APIKey:          secret,
		ID:              key.ID,
		Name:            key.Name,
		UserID:          key.UserID,
		IsActive:        key.Usable,
		CreatedByUserID: a.UserID,
		UpdatedAt:       created,
		CreatedAt:       created,
		User:            &keyUser{ID: key.UserID, Username: key.Username, Type: key.userType()},
	}})
}

// handleUpdateAPIKey — PATCH /api/api-keys/{id} (admin)
// ApiKeyController.update changes isActive and userId. A Silo key keeps its
// account and its state, so a body that would change either is 400; one
// that names the current values answers the key, as Audiobookshelf answers
// a no-op update.
func (h *Handler) handleUpdateAPIKey(w http.ResponseWriter, r *http.Request) {
	_, caller, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	key, err := h.deps.Admin.GetAPIKey(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		adminFailed(w, r, "get api key", err)
		return
	}
	if key.userType() == absTypeRoot && !caller.root {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	body := readABSObjectBody(r)
	if status := h.apiKeyUpdateRefusal(r.Context(), key, caller, body); status != 0 {
		if status == http.StatusInternalServerError {
			adminFailed(w, r, "api key user", errors.New("account lookup failed"))
			return
		}
		writeABSStatus(w, status)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiKey": apiKeyJSON(key, false)})
}

// apiKeyUpdateRefusal is the status a PATCH body is refused with, 0 when it
// changes nothing a Silo key cannot keep.
func (h *Handler) apiKeyUpdateRefusal(ctx context.Context, key AdminAPIKey, caller adminStanding, body map[string]json.RawMessage) int {
	if v, sent := jsValue(body["userId"]); sent {
		userID, isString := v.(string)
		if !isString {
			return http.StatusBadRequest
		}
		target, err := h.deps.Admin.GetAccount(ctx, userID)
		switch {
		case errors.Is(err, ErrNotFound):
			return http.StatusBadRequest
		case err != nil:
			return http.StatusInternalServerError
		case target.root() && !caller.root:
			return http.StatusForbidden
		case target.ID != key.UserID:
			return http.StatusBadRequest
		}
	}
	if v, sent := jsValue(body["isActive"]); sent {
		if active, isBool := v.(bool); !isBool || active != key.Usable {
			return http.StatusBadRequest
		}
	}
	return 0
}

// handleDeleteAPIKey — DELETE /api/api-keys/{id} (admin)
// Revokes the Silo key at once, on every replica. Silo's Owner rules apply:
// only the Owner deletes another admin's or the Owner's keys.
func (h *Handler) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	err := h.deps.Admin.DeleteAPIKey(r.Context(), a.UserID, chi.URLParam(r, "id"))
	switch {
	case err == nil:
		writeABSOK(w)
	case errors.Is(err, ErrNotFound):
		writeABSStatus(w, http.StatusNotFound)
	case errors.Is(err, ErrAdminForbidden):
		writeABSStatus(w, http.StatusForbidden)
	case errors.Is(err, ErrCallerSignedOut):
		unauthorized(w)
	default:
		adminFailed(w, r, "delete api key", err)
	}
}

// keyTime formats an optional key time as JavaScript serializes a Date.
func keyTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(absISOTime)
	return &s
}

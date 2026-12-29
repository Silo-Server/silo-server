package abs

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

// SignIn is one live sign-in of an ABS user: the refresh token a client
// holds, which Audiobookshelf keeps as a session row.
type SignIn struct {
	ID string
	// CreatedAt is when the token was issued, by the sign-in or its last
	// refresh; UpdatedAt when the sign-in was last used.
	CreatedAt time.Time
	UpdatedAt time.Time
	// Current marks the sign-in the request's access token came from.
	Current bool
}

// SignInStore lists and ends an ABS user's sign-ins. The token store
// implements it; without it /api/me/sessions lists none.
type SignInStore interface {
	// ListSignIns returns the live sign-ins of (userID, profileID), most
	// recently used first, marking the one the access token currentJTI was
	// issued with.
	ListSignIns(ctx context.Context, userID, profileID, currentJTI string) ([]SignIn, error)
	// EndSignIn revokes the sign-in id of (userID, profileID) and the access
	// tokens issued with it, and reports whether there was one.
	EndSignIn(ctx context.Context, userID, profileID, id string) (bool, error)
}

// signInJSON is one entry of GET /api/me/sessions.
type signInJSON struct {
	ID         string  `json:"id"`
	IPAddress  *string `json:"ipAddress"`
	UserAgent  *string `json:"userAgent"`
	DeviceInfo any     `json:"deviceInfo"`
	CreatedAt  int64   `json:"createdAt"`
	UpdatedAt  int64   `json:"updatedAt"`
	Current    bool    `json:"current"`
}

// signInsJSON is the GET /api/me/sessions page.
type signInsJSON struct {
	Total        int          `json:"total"`
	NumPages     int          `json:"numPages"`
	Page         int          `json:"page"`
	ItemsPerPage int          `json:"itemsPerPage"`
	Sessions     []signInJSON `json:"sessions"`
}

// handleMySessions — GET /api/me/sessions (MeController.getSessions): the
// caller's live sign-ins, paged by page and itemsPerPage (10 by default).
// Silo records no client address or user agent for a sign-in, so ipAddress,
// userAgent and deviceInfo are null.
func (h *Handler) handleMySessions(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	q := r.URL.Query()
	// toNumber: a missing parameter takes the default.
	num := func(key string, fallback float64) float64 {
		if !q.Has(key) {
			return fallback
		}
		return jsToNumber(q.Get(key), fallback)
	}
	page := clampJSInt(num("page", 0), 0, 0, math.MaxInt32)
	perPage := clampJSInt(num("itemsPerPage", 10), 10, 1, 1000)
	var all []SignIn
	if store, ok := h.deps.TokenStore.(SignInStore); ok {
		var err error
		if all, err = store.ListSignIns(r.Context(), a.UserID, a.ProfileID, a.JTI); err != nil {
			absError(w, r, http.StatusInternalServerError, "list sign-ins", err)
			return
		}
	}
	start, end := pageBounds(len(all), perPage, page)
	sessions := make([]signInJSON, 0, end-start)
	for _, s := range all[start:end] {
		sessions = append(sessions, signInJSON{
			ID:        s.ID,
			CreatedAt: s.CreatedAt.UnixMilli(),
			UpdatedAt: s.UpdatedAt.UnixMilli(),
			Current:   s.Current,
		})
	}
	writeJSON(w, http.StatusOK, signInsJSON{
		Total:        len(all),
		NumPages:     pageCount(len(all), perPage),
		Page:         page,
		ItemsPerPage: perPage,
		Sessions:     sessions,
	})
}

// handleDeleteMySession — DELETE /api/me/sessions/{id}
// (MeController.deleteSession): ends one of the caller's sign-ins, 400 for an
// id that is not one of Silo's, 404 for one the caller does not have.
func (h *Handler) handleDeleteMySession(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	id := chi.URLParam(r, "id")
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	var (
		ended    bool
		familyID string
		err      error
	)
	if fstore, ok := h.deps.TokenStore.(SignInFamilyStore); ok {
		ended, familyID, err = fstore.EndSignInFamily(r.Context(), a.UserID, a.ProfileID, id)
	} else if store, ok := h.deps.TokenStore.(SignInStore); ok {
		ended, err = store.EndSignIn(r.Context(), a.UserID, a.ProfileID, id)
	} else {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "end sign-in", err)
		return
	}
	if !ended {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if familyID != "" {
		h.closeAndTeardownFamilySessions(r.Context(), a.UserID, a.ProfileID, familyID, "abs_end_sign_in")
	}
	slog.InfoContext(r.Context(), "abs sign-in ended by its user", "component", "audiobooks", "user", a.UserID, "sign_in", id)
	writeABSOK(w)
}

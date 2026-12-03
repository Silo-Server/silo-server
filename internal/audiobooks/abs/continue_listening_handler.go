package abs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// handleRemoveFromContinueListening — GET /api/me/progress/{id}/remove-from-continue-listening
// Hides the caller's progress row from Continue Listening and answers the
// user object, like MeController.removeItemFromContinueListening. The id is
// the mediaProgress id; a library item id is accepted too.
func (h *Handler) handleRemoveFromContinueListening(w http.ResponseWriter, r *http.Request) {
	h.setHideFromContinue(w, r, true)
}

// handleReaddToContinueListening — GET /api/me/progress/{id}/readd-to-continue-listening
// Silo's inverse of remove-from-continue-listening; Audiobookshelf has it
// for series only.
func (h *Handler) handleReaddToContinueListening(w http.ResponseWriter, r *http.Request) {
	h.setHideFromContinue(w, r, false)
}

func (h *Handler) setHideFromContinue(w http.ResponseWriter, r *http.Request, hide bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	row, ok := h.requireProgressByID(w, r, a, chi.URLParam(r, "itemId"))
	if !ok {
		return
	}
	if row.HideFromContinue != hide {
		if err := h.deps.ProgressStore.SetHideFromContinue(r.Context(), a.UserID, a.ProfileID, row.ContentID, hide); err != nil {
			slog.ErrorContext(r.Context(), "abs continue toggle failed", "component", "audiobooks", "err", err, "user", a.UserID, "item", row.ContentID, "hide", hide)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		h.emitUserUpdated(r.Context(), a)
	}
	h.handleMe(w, r)
}

// handleRemoveSeriesFromContinueListening — GET /api/me/series/{id}/remove-from-continue-listening
// Hides the series from the caller's Continue Series shelf and answers the
// user object (MeController.removeSeriesFromContinueListening). An unknown
// series is 404.
func (h *Handler) handleRemoveSeriesFromContinueListening(w http.ResponseWriter, r *http.Request) {
	h.setSeriesHiddenFromContinue(w, r, true)
}

// handleReaddSeriesToContinueListening — GET /api/me/series/{id}/readd-to-continue-listening
// Shows the series on the caller's Continue Series shelf again.
func (h *Handler) handleReaddSeriesToContinueListening(w http.ResponseWriter, r *http.Request) {
	h.setSeriesHiddenFromContinue(w, r, false)
}

func (h *Handler) setSeriesHiddenFromContinue(w http.ResponseWriter, r *http.Request, hide bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.ProgressStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	id := chi.URLParam(r, "id")
	if unescaped, err := url.PathUnescape(id); err == nil {
		id = unescaped
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	series, err := h.deps.MediaStore.GetSeriesByName(r.Context(), id, access)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs continue series lookup failed", "component", "audiobooks", "err", err, "id", id)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	changed, err := h.deps.ProgressStore.SetSeriesHiddenFromContinue(r.Context(), a.UserID, a.ProfileID, series.ID, hide)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs continue series toggle failed", "component", "audiobooks", "err", err, "user", a.UserID, "series", series.ID, "hide", hide)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if changed {
		h.emitUserUpdated(r.Context(), a)
	}
	h.handleMe(w, r)
}

// seriesHiddenFromContinue returns the series ids the caller removed from
// the Continue Series shelf: the user object's
// seriesHideFromContinueListening. A failed read is logged and yields none.
func (h *Handler) seriesHiddenFromContinue(ctx context.Context, a ctxAuth) []string {
	if h.deps.ProgressStore == nil {
		return []string{}
	}
	ids, err := h.deps.ProgressStore.ListSeriesHiddenFromContinue(ctx, a.UserID, a.ProfileID)
	if err != nil {
		slog.WarnContext(ctx, "abs user object: hidden series unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
		return []string{}
	}
	if ids == nil {
		ids = []string{}
	}
	return ids
}

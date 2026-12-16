package abs

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// bookmarkBody is the JSON body for POST and PATCH
// /me/item/{itemId}/bookmark. Pointers tell a missing field from 0 or "".
type bookmarkBody struct {
	Title *string  `json:"title"`
	Time  *float64 `json:"time"`
}

// handleUpsertBookmark backs POST (reason "bookmark_created") and PATCH
// (reason "bookmark_updated") /me/item/{itemId}/bookmark, as real ABS
// MeController.createBookmark and updateBookmark: both answer the one
// bookmark they wrote. POST creates the bookmark, or retitles the one already
// at that time; PATCH only retitles an existing bookmark and answers 404 when
// there is none. reason is also the realtime event reason.
func (h *Handler) handleUpsertBookmark(reason string) http.HandlerFunc {
	update := reason == "bookmark_updated"
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := absAuthFrom(r)
		if !ok || a.UserID == "" {
			unauthorized(w)
			return
		}
		if h.deps.BookmarkStore == nil {
			writeABSStatus(w, http.StatusServiceUnavailable)
			return
		}

		itemID := chi.URLParam(r, "itemId")
		access, ok := h.requireAccess(w, r, a)
		if !ok {
			return
		}
		item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), itemID, access)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs bookmark item lookup failed", "component", "audiobooks", "err", err, "user", a.UserID, "item", itemID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		if item == nil {
			writeABSStatus(w, http.StatusNotFound)
			return
		}

		// 1 MiB body cap — matches handleStandaloneLogin.
		var body bookmarkBody
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
		if body.Time == nil || math.IsNaN(*body.Time) {
			writeABSText(w, http.StatusBadRequest, "Invalid time")
			return
		}
		if body.Title == nil || *body.Title == "" {
			writeABSText(w, http.StatusBadRequest, "Invalid title")
			return
		}

		write := h.deps.BookmarkStore.Upsert
		if update {
			write = h.deps.BookmarkStore.Update
		}
		bm, err := write(r.Context(), a.UserID, a.ProfileID, itemID, *body.Time, *body.Title)
		if update && errors.Is(err, ErrNotFound) {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "abs bookmark write failed", "component", "audiobooks", "err", err, "user", a.UserID, "item", itemID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}

		h.emitUserUpdated(r.Context(), a)

		writeJSON(w, http.StatusOK, bookmarkToABS(bm))
	}
}

// handleDeleteBookmark — DELETE /me/item/{itemId}/bookmark/{time}, as real
// ABS MeController.removeBookmark: 200 "OK" when the bookmark existed, 404
// when the caller has none at that time. Another user's bookmark is never
// matched, so it answers 404 like a missing one.
//
// Unlike real ABS, which answers 404 for an item that no longer exists, the
// item is not looked up: a bookmark on a book removed from the library must
// stay removable.
func (h *Handler) handleDeleteBookmark(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	if h.deps.BookmarkStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}

	itemID := chi.URLParam(r, "itemId")
	t, ok := parseBookmarkTime(chi.URLParam(r, "time"))
	if !ok {
		writeABSText(w, http.StatusBadRequest, "Invalid time")
		return
	}

	_, err := h.deps.BookmarkStore.Delete(r.Context(), a.UserID, a.ProfileID, itemID, t)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs bookmark delete failed", "component", "audiobooks", "err", err, "user", a.UserID, "item", itemID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}

	h.emitUserUpdated(r.Context(), a)

	writeABSStatus(w, http.StatusOK)
}

// parseBookmarkTime parses the {time} URL parameter on DELETE
// /me/item/{itemId}/bookmark/{time}. Returns (0, false) on parse
// failure.
func parseBookmarkTime(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// bookmarksBody is the {bookmarks} answer of the /me/bookmarks routes.
type bookmarksBody struct {
	Bookmarks []absBookmark `json:"bookmarks"`
}

// keyBookmarks is the user object member holding bookmarks.
const keyBookmarks = "bookmarks"

// handleMyBookmarks — GET /api/me/bookmarks
// MeController.getAllBookmarks.
func (h *Handler) handleMyBookmarks(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	bookmarks, err := h.accessibleBookmarks(r.Context(), a, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list bookmarks", err)
		return
	}
	writeJSON(w, http.StatusOK, bookmarksBody{Bookmarks: bookmarks})
}

// handleMyItemBookmarks — GET /api/me/bookmarks/{libraryItemId}
// MeController.getBookmarksForLibraryItem: 404 when the book is unknown or
// outside the caller's access (avoiding an existence oracle on hidden books).
func (h *Handler) handleMyItemBookmarks(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	id := chi.URLParam(r, "libraryItemId")
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), id, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "item lookup", err)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	out := []absBookmark{}
	if h.deps.BookmarkStore != nil {
		rows, err := h.deps.BookmarkStore.ListForUser(r.Context(), a.UserID, a.ProfileID)
		if err != nil {
			absError(w, r, http.StatusInternalServerError, "list bookmarks", err)
			return
		}
		for _, b := range rows {
			if b.LibraryItemID == id {
				out = append(out, bookmarkToABS(b))
			}
		}
	}
	writeJSON(w, http.StatusOK, bookmarksBody{Bookmarks: out})
}

package abs

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
)

// sessionUser is the {id, username} a session listing names its user by.
type sessionUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// adminSessionJSON is a session as Audiobookshelf's admin listings spread a
// PlaybackSession object: its toJSON keys plus the object's other members
// and the user.
type adminSessionJSON struct {
	playbackSessionJSON
	LastSave         int         `json:"lastSave"`
	AudioTracks      []any       `json:"audioTracks"`
	Stream           any         `json:"stream"`
	ShareSessionID   any         `json:"shareSessionId"`
	MediaItemShareID any         `json:"mediaItemShareId"`
	CoverAspectRatio any         `json:"coverAspectRatio"`
	User             sessionUser `json:"user"`
}

func newAdminSessionJSON(s playbackSessionJSON, userID, username string) adminSessionJSON {
	return adminSessionJSON{playbackSessionJSON: s, AudioTracks: []any{}, User: sessionUser{ID: userID, Username: username}}
}

// adminSessionsPage is a page of the admin session listings; userId is set
// when the listing is filtered by user.
type adminSessionsPage struct {
	Total        int                `json:"total"`
	NumPages     int                `json:"numPages"`
	Page         int                `json:"page"`
	ItemsPerPage int                `json:"itemsPerPage"`
	Sessions     []adminSessionJSON `json:"sessions"`
	UserID       string             `json:"userId,omitempty"`
}

// openSessionJSON is an open session as /sessions/open lists it: toJSON and
// its user.
type openSessionJSON struct {
	playbackSessionJSON
	User sessionUser `json:"user"`
}

// adminSessionItems loads the books of sessions for an admin listing, which
// shows every book. Best effort, like sessionItems.
func (h *Handler) adminSessionItems(ctx context.Context, sessions []AdminSession) map[string]*models.MediaItem {
	plain := make([]ABSPlaybackSession, 0, len(sessions))
	for _, s := range sessions {
		plain = append(plain, s.ABSPlaybackSession)
	}
	return h.allSessionItems(ctx, plain)
}

func (h *Handler) allSessionItems(ctx context.Context, sessions []ABSPlaybackSession) map[string]*models.MediaItem {
	ids := []string{}
	seen := map[string]bool{}
	for _, s := range sessions {
		if !seen[s.ContentID] {
			seen[s.ContentID] = true
			ids = append(ids, s.ContentID)
		}
	}
	if len(ids) == 0 {
		return map[string]*models.MediaItem{}
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, emptyAccessFilter())
	if err != nil || items == nil {
		return map[string]*models.MediaItem{}
	}
	return items
}

// jsToNumber is Audiobookshelf's toNumber on a query value: fallback when the
// value is not a number, 0 for an empty one.
func jsToNumber(raw string, fallback float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return fallback
	}
	return n
}

// handleListSessions — GET /api/sessions (admin; others 404)
// SessionController.getAllWithUserData: every account's listening sessions,
// filtered by user (an account ID; any other value is ignored), sorted by
// sort (updatedAt by default) ascending unless desc=1, and paged by
// itemsPerPage (10) and page.
func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusNotFound); !ok {
		return
	}
	q := r.URL.Query()
	query := AdminSessionQuery{Sort: q.Get("sort"), Desc: q.Get("desc") == "1"}
	if user := q.Get("user"); user != "" {
		if n, err := strconv.Atoi(user); err == nil && n > 0 && strconv.Itoa(n) == user {
			query.UserID = user
		}
	}
	rawPerPage := math.Floor(jsToNumber(q.Get("itemsPerPage"), 10))
	if rawPerPage < 1 {
		rawPerPage = 10
	}
	itemsPerPage := clampJSInt(rawPerPage, 10, 1, 1000)
	page := clampJSInt(math.Floor(jsToNumber(q.Get("page"), 0)), 0, 0, math.MaxInt32)
	offset, okOffset := pageOffset(page, itemsPerPage)
	if okOffset {
		query.Limit, query.Offset = itemsPerPage, offset
	} else {
		query.Limit, query.Offset = 1, math.MaxInt32
	}
	sessions, total, err := h.deps.Admin.ListSessions(r.Context(), query)
	if err != nil {
		adminFailed(w, r, "list sessions", err)
		return
	}
	if !okOffset {
		sessions = nil
	}
	items := h.adminSessionItems(r.Context(), sessions)
	baseURL := h.absBaseURL(r)
	out := make([]adminSessionJSON, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, newAdminSessionJSON(sessionJSON(s.ABSPlaybackSession, items[s.ContentID], baseURL), s.UserID, s.Username))
	}
	writeJSON(w, http.StatusOK, adminSessionsPage{
		Total:        total,
		NumPages:     pageCount(total, itemsPerPage),
		Page:         page,
		ItemsPerPage: itemsPerPage,
		Sessions:     out,
		UserID:       query.UserID,
	})
}

// handleOpenSessions — GET /api/sessions/open (admin; others 404)
// SessionController.getOpenSessions: every open /play session with its
// user, plus active public share listener sessions.
func (h *Handler) handleOpenSessions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusNotFound); !ok {
		return
	}
	ctx := r.Context()
	open, err := h.deps.Admin.ListOpenSessions(ctx)
	if err != nil {
		adminFailed(w, r, "open sessions", err)
		return
	}
	var openShares []OpenShareSession
	if shareLister, ok := h.deps.ShareStore.(OpenShareSessionStore); ok {
		openShares, err = shareLister.ListOpenShareSessions(ctx)
		if err != nil {
			adminFailed(w, r, "open share sessions", err)
			return
		}
	}
	allSessions := make([]ABSPlaybackSession, 0, len(open)+len(openShares))
	for _, s := range open {
		allSessions = append(allSessions, s.ABSPlaybackSession)
	}
	for _, ss := range openShares {
		allSessions = append(allSessions, ABSPlaybackSession{ContentID: ss.Share.MediaItemID})
	}
	items := h.allSessionItems(ctx, allSessions)
	baseURL := h.absBaseURL(r)
	out := make([]openSessionJSON, 0, len(open))
	for _, s := range open {
		out = append(out, openSessionJSON{
			playbackSessionJSON: sessionJSON(s.ABSPlaybackSession, items[s.ContentID], baseURL),
			User:                sessionUser{ID: s.UserID, Username: s.Username},
		})
	}
	shareOut := make([]map[string]any, 0, len(openShares))
	for _, ss := range openShares {
		shareOut = append(shareOut, openShareSessionJSON(ss, items[ss.Share.MediaItemID], baseURL))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out, "shareSessions": shareOut})
}

// adminOpenSession returns another account's open /play session for an
// admin caller (SessionController.openSessionMiddleware lets admins open
// any user's session).
func (h *Handler) adminOpenSession(r *http.Request, a ctxAuth, sid string) (ABSPlaybackSession, bool) {
	if h.deps.PlaybackSessionStore == nil {
		return ABSPlaybackSession{}, false
	}
	sess, err := h.deps.PlaybackSessionStore.GetPlaybackSession(r.Context(), sid)
	if err != nil || sess.ReportOnly || sess.ClosedAt != nil {
		return ABSPlaybackSession{}, false
	}
	admin, err := h.absActingAdmin(r.Context(), a)
	if err != nil || !admin {
		return ABSPlaybackSession{}, false
	}
	return sess, true
}

// handleDeleteSession — DELETE /api/sessions/{id}
// SessionController.delete: removes a playback session record, never a
// file. An unknown session is 404. Deleting needs Audiobookshelf's delete
// permission, which for records Silo grants the acting admin, as for
// collections; anyone else is 403. An open session is ended first.
func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	if h.deps.PlaybackSessionStore == nil || h.deps.Admin == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.deps.PlaybackSessionStore.GetPlaybackSession(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		adminFailed(w, r, "get session", err)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if err := h.deleteSessions(r.Context(), []string{id}); err != nil {
		adminFailed(w, r, "delete session", err)
		return
	}
	writeABSOK(w)
}

// handleBatchDeleteSessions — POST /api/sessions/batch/delete (admin)
// SessionController.batchDelete: body {"sessions": [ids]}, a non-empty
// array of session UUIDs.
func (h *Handler) handleBatchDeleteSessions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	ids, ok := jsStringList(readABSObjectBody(r)["sessions"])
	valid := ok && len(ids) > 0
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil || len(id) != 36 {
			valid = false
		}
	}
	if !valid {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "sessions" array of session id strings is required.`)
		return
	}
	if err := h.deleteSessions(r.Context(), ids); err != nil {
		slog.ErrorContext(r.Context(), "abs batch delete sessions failed", "component", "audiobooks", "err", err)
		writeABSText(w, http.StatusInternalServerError, "Failed to remove sessions")
		return
	}
	writeABSOK(w)
}

// deleteSessions deletes session records and tears down any open /play
// sessions' local/remote HLS transcodes and native playback sessions, as
// Audiobookshelf removes an open session before deleting it.
func (h *Handler) deleteSessions(ctx context.Context, ids []string) error {
	deleted, err := h.deps.Admin.DeleteSessions(ctx, ids)
	if err != nil {
		return err
	}
	open := make([]ABSPlaybackSession, 0, len(deleted))
	for _, s := range deleted {
		if s.ClosedAt == nil && !s.ReportOnly {
			open = append(open, s)
		}
	}
	if len(open) > 0 {
		h.teardownClosedSessions(ctx, open, "abs_delete")
	}
	return nil
}

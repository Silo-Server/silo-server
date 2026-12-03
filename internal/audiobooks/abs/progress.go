package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---------------------------------------------------------------------------
// Interfaces
// ---------------------------------------------------------------------------

// ProgressStore is the narrow slice of user_watch_progress access the ABS
// handlers need. Implemented by ABSProgressStore in
// internal/audiobooks/abs_progress_store.go.
type ProgressStore interface {
	// GetProgress returns the progress row for (userID, profileID, contentID).
	// Returns (nil, nil) when no row exists (not an error).
	GetProgress(ctx context.Context, userID, profileID, contentID string) (*ProgressRow, error)
	// ListProgressForAudiobooks returns all progress rows for (userID, profileID)
	// that correspond to audiobooks (media_items.type = 'audiobook').
	// Capped at limit rows (most-recently-updated first).
	ListProgressForAudiobooks(ctx context.Context, userID, profileID string, limit int) ([]ProgressRow, error)
	// ApplyProgress applies one progress update (ApplyProgressPatch) and
	// returns the row it leaves, or nil when a guard in the patch skipped
	// it. Concurrent updates and resets of one profile apply in turn, on
	// any server.
	ApplyProgress(ctx context.Context, p ProgressPatch) (*ProgressRow, error)
	// ResolveProgressID returns the book whose progress row has the
	// mediaProgress id (ProgressID) id, or "" when the profile has none.
	ResolveProgressID(ctx context.Context, userID, profileID, id string) (string, error)
	// SetHideFromContinue toggles the hide_from_continue flag on a
	// progress row. Idempotent — succeeds even when no row matches.
	SetHideFromContinue(ctx context.Context, userID, profileID, contentID string, hide bool) error
	// DeleteProgress removes the progress row for (userID, profileID, contentID).
	// Idempotent — succeeds even when no row matches. Used by the ABS
	// "Reset Progress" affordance: DELETE /api/me/progress/{id}.
	DeleteProgress(ctx context.Context, userID, profileID, contentID string) error
	// SetSeriesHiddenFromContinue adds the series to, or removes it from,
	// the profile's series hidden from the Continue Series shelf, and
	// reports whether that changed anything.
	SetSeriesHiddenFromContinue(ctx context.Context, userID, profileID, seriesID string, hide bool) (bool, error)
	// ListSeriesHiddenFromContinue returns the profile's hidden series ids.
	ListSeriesHiddenFromContinue(ctx context.Context, userID, profileID string) ([]string, error)
}

// FinishedProgressRangeStore is an optional extension of ProgressStore that
// queries finished audiobooks within a time range without the default row cap.
type FinishedProgressRangeStore interface {
	ListFinishedProgressInRange(ctx context.Context, userID, profileID string, from, before time.Time) ([]ProgressRow, error)
}

// ABSPlaybackSessionStore tracks the active /abs/api/items/{id}/play sessions
// for per-session listening-time accounting (migration 143).
// Implemented by ABSPlaybackSessionStore in
// internal/audiobooks/abs_playback_session_store.go.
type ABSPlaybackSessionStore interface {
	// InsertPlaybackSession creates the session row at play-start.
	InsertPlaybackSession(ctx context.Context, sess ABSPlaybackSession) error
	// GetPlaybackSession fetches a session by its id. Returns ErrNotFound
	// when absent.
	GetPlaybackSession(ctx context.Context, id string) (ABSPlaybackSession, error)
	// SyncPlaybackSession updates position + accumulated listening time of
	// an open session, and reports whether the session was open.
	SyncPlaybackSession(ctx context.Context, id string, currentPositionSeconds float64, timeListeningSeconds int) (bool, error)
	// ClosePlaybackSession sets closed_at to now(), applying final first when
	// it is not nil, atomically. It reports whether this call closed the
	// session; a session already closed is left as it is.
	ClosePlaybackSession(ctx context.Context, id string, final *FinalSync) (bool, error)
	// CloseOpenSessionsForPrincipal closes all active sessions for a user
	// profile, used when logout revokes that profile's tokens.
	CloseOpenSessionsForPrincipal(ctx context.Context, userID, profileID string) error
	// ListListeningSessions returns a profile's sessions with listening
	// time, open or closed, most recently updated first, and how many
	// match in all. Audiobookshelf keeps no session without listening.
	ListListeningSessions(ctx context.Context, q ListeningSessionQuery) ([]ABSPlaybackSession, int, error)
	// UpdateReportedPlay applies a live report of a play a client reports
	// only through /session/local to the client session's open play, in one
	// statement. found is false when the client session has none.
	UpdateReportedPlay(ctx context.Context, p ReportedPlay) (state ReportedPlayState, found bool, err error)
	// StartReportedPlay applies the report to the client session's open
	// play, or starts one under newID unless the account already has maxOpen
	// open (the state's ID is empty then).
	StartReportedPlay(ctx context.Context, p ReportedPlay, newID string, maxOpen int) (ReportedPlayState, error)
	// RecordLocalSession records a synced local session as a session row,
	// once per client session: it updates the caller's row with the
	// session's id, else the latest play reported under that id, else adds
	// a closed row with the id. owned is false, and nothing is written,
	// when the id is another account's or profile's session.
	RecordLocalSession(ctx context.Context, s LocalSession) (owned bool, err error)
}

// ListeningSessionQuery selects a profile's listening sessions.
type ListeningSessionQuery struct {
	UserID    string
	ProfileID string
	// ContentID, when set, keeps one book's sessions.
	ContentID string
	// StartedFrom and StartedBefore, when set, bound when the sessions
	// started.
	StartedFrom   time.Time
	StartedBefore time.Time
	// Limit 0 returns every match.
	Limit  int
	Offset int
}

// ReportedPlay is one live report of a play that a client reports only
// through /session/local.
type ReportedPlay struct {
	UserID          string
	ProfileID       string
	ClientSessionID string
	ContentID       string
	MediaFileID     *int
	PositionSeconds float64
	// ListeningSeconds is the client's running listening total for its
	// session.
	ListeningSeconds float64
	// Details are what a new play stores as its Audiobookshelf session.
	Details LocalSessionDetails
}

// LocalSessionDetails are the fields of a client's local session that
// Audiobookshelf stores with it and returns in its session reads.
type LocalSessionDetails struct {
	LibraryID   string
	DeviceInfo  json.RawMessage // the Audiobookshelf deviceInfo object
	MediaPlayer string
	PlayMethod  int
	// StartTimeSeconds is the position the client's session started at.
	StartTimeSeconds float64
	// DurationSeconds is the book's duration.
	DurationSeconds float64
}

// LocalSession is a local session a client synced through /session/local
// or /session/local-all, as Audiobookshelf's syncLocalSession records it.
type LocalSession struct {
	UserID    string
	ProfileID string
	// ID is the client's id for the session.
	ID               string
	ContentID        string
	PositionSeconds  float64
	ListeningSeconds float64 // the client's running total for the session
	// StartedAt and UpdatedAt are the client's times for the session.
	StartedAt time.Time
	UpdatedAt time.Time
	Details   LocalSessionDetails
}

// ReportedPlayState is a reported play after a report.
type ReportedPlayState struct {
	ID        string
	StartedAt time.Time
	// Announced is false while the play's lifecycle start is not recorded.
	Announced bool
}

// FinalSync is the last position and listening time a close carries.
type FinalSync struct {
	PositionSeconds  float64
	ListeningSeconds int
}

// ProgressRow is the in-memory representation of a user_watch_progress row
// as the ABS handlers use it. Intentionally narrow — only the fields the ABS
// wire format cares about.
type ProgressRow struct {
	UserID          string
	ProfileID       string
	ContentID       string
	CurrentSeconds  float64
	DurationSeconds float64
	ProgressPct     float64
	IsFinished      bool
	UpdatedAt       time.Time
	// HideFromContinue is the row's "remove from Continue Listening" flag.
	HideFromContinue bool
}

// ABSPlaybackSession is the in-memory representation of an abs_playback_sessions row.
type ABSPlaybackSession struct {
	ID                     string
	UserID                 string
	ProfileID              string
	ContentID              string
	MediaFileID            *int
	TimeListeningSeconds   int
	CurrentPositionSeconds float64
	StartedAt              time.Time
	LastSyncAt             time.Time
	ClosedAt               *time.Time
	// ReportOnly marks a play a client reports only through /session/local.
	// The server serves nothing for it, so its id opens no media and takes
	// no /play session's syncs or close.
	ReportOnly bool

	// What the play started with, as Audiobookshelf's PlaybackSession keeps
	// it. Rows from before these were stored leave them empty.
	LibraryID   string
	DeviceInfo  json.RawMessage // the Audiobookshelf deviceInfo object
	MediaPlayer string
	PlayMethod  int
	// StartTimeSeconds is the position the play started at.
	StartTimeSeconds float64
	// DurationSeconds is the book's duration when the play started.
	DurationSeconds float64
	// SignInFamilyID and APIKeyID bind a session-ID capability to the
	// revocable login session or API key that opened it.
	SignInFamilyID string
	APIKeyID       int64
	// TranscodeNodeID and TranscodeNodeURL record the remote transcode node
	// currently serving a transcoded session, when placed remotely.
	TranscodeNodeID  int
	TranscodeNodeURL string
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleGetMyProgress — GET /abs/api/me/progress
// Lists all progress rows for the caller that belong to audiobooks.
// The ABS mobile client reads this on startup to seed resume positions.
func (h *Handler) handleGetMyProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	out, err := h.accessibleProgress(r.Context(), a, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mediaProgress": out})
}

// accessibleProgress returns the caller's audiobook progress rows in ABS
// wire shape, dropping rows whose book is outside access. GET /me/progress
// and the user object (login, authorize, refresh, /me) share it, so every
// endpoint reports the same rows.
func (h *Handler) accessibleProgress(ctx context.Context, a ctxAuth, access catalog.AccessFilter) ([]map[string]any, error) {
	out := make([]map[string]any, 0)
	if h.deps.ProgressStore == nil {
		return out, nil
	}
	rows, err := h.deps.ProgressStore.ListProgressForAudiobooks(ctx, a.UserID, a.ProfileID, 500)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, p := range rows {
		ids = append(ids, p.ContentID)
	}
	// One batch fetch acts as the access/existence gate (the item itself isn't
	// rendered here), instead of one query per progress row.
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, access)
	if err != nil {
		return nil, err
	}
	for _, p := range rows {
		if byID[p.ContentID] == nil {
			continue
		}
		out = append(out, progressRowToABS(p))
	}
	return out, nil
}

// userMediaProgress returns the progress rows for the user object's
// mediaProgress. A failed read is logged and yields an empty list: the user
// object also answers login, and a progress outage must not block sign-in.
func (h *Handler) userMediaProgress(ctx context.Context, a ctxAuth, access catalog.AccessFilter) []map[string]any {
	progress, err := h.accessibleProgress(ctx, a, access)
	if err != nil {
		slog.WarnContext(ctx, "abs user object: media progress unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
		return nil
	}
	return progress
}

// handleGetItemProgress — GET /api/me/progress/{libraryItemId}
// Returns the progress row for one book, 404 when there is none. Like
// Audiobookshelf the id is a library item id; the mediaProgress id the
// server emits is accepted too.
func (h *Handler) handleGetItemProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	row, ok := h.requireProgressByID(w, r, a, chi.URLParam(r, "libraryItemId"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, progressRowToABS(*row))
}

// handleGetEpisodeProgress — GET /api/me/progress/{libraryItemId}/{episodeId}
// A book has no episodes, so Audiobookshelf finds no progress.
func (h *Handler) handleGetEpisodeProgress(w http.ResponseWriter, r *http.Request) {
	if a, ok := absAuthFrom(r); !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	writeABSStatus(w, http.StatusNotFound)
}

// requireProgressByID returns the caller's progress row a /me/progress/{id}
// route names: by the mediaProgress id the server emits (ProgressID), or by
// a library item id. A row for a book outside the caller's access is not
// found. Otherwise it writes the error (403 when the caller's access cannot
// be resolved, 404 when there is no row) and returns false.
func (h *Handler) requireProgressByID(w http.ResponseWriter, r *http.Request, a ctxAuth, id string) (*ProgressRow, bool) {
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	if h.deps.ProgressStore == nil || id == "" {
		writeABSStatus(w, http.StatusNotFound)
		return nil, false
	}
	ctx := r.Context()
	contentID, err := h.deps.ProgressStore.ResolveProgressID(ctx, a.UserID, a.ProfileID, id)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return nil, false
	}
	if contentID == "" {
		contentID = id
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(ctx, contentID, access)
	if err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return nil, false
	}
	row, err := h.deps.ProgressStore.GetProgress(ctx, a.UserID, a.ProfileID, contentID)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return nil, false
	}
	if row == nil {
		writeABSStatus(w, http.StatusNotFound)
		return nil, false
	}
	return row, true
}

// progressBody is a progress payload: the PATCH /api/me/progress/{id} body,
// and one entry of PATCH /api/me/progress/batch/update. Every field is
// optional; an absent one leaves the stored value as it is.
//
// EbookProgress / EbookLocation are emitted by the ABS clients (AudioBooth's
// BooksService writes them on every page turn). Silo does not persist ebook
// position for Audiobookshelf clients; the fields are accepted and ignored so
// the client write succeeds. progress is derived from currentTime and
// duration, so the payload's value is ignored too.
type progressBody struct {
	LibraryItemID             string   `json:"libraryItemId"`
	EpisodeID                 *string  `json:"episodeId"`
	CurrentTime               *float64 `json:"currentTime"`
	Duration                  *float64 `json:"duration"`
	IsFinished                *bool    `json:"isFinished"`
	HideFromContinueListening *bool    `json:"hideFromContinueListening"`
	Progress                  *float64 `json:"progress"`
	EbookProgress             *float64 `json:"ebookProgress"`
	EbookLocation             *string  `json:"ebookLocation"`
	// LastUpdate is the client's time for the update in Unix milliseconds;
	// Audiobookshelf stores it as the progress's update time.
	LastUpdate *float64 `json:"lastUpdate"`
}

// patch is the progress update the body asks for on a book.
func (b progressBody) patch(a ctxAuth, contentID string) ProgressPatch {
	p := ProgressPatch{
		UserID:           a.UserID,
		ProfileID:        a.ProfileID,
		ContentID:        contentID,
		CurrentTime:      b.CurrentTime,
		Duration:         b.Duration,
		IsFinished:       b.IsFinished,
		HideFromContinue: b.HideFromContinueListening,
	}
	if b.LastUpdate != nil {
		if ts, ok := parseABSUnixMillis(*b.LastUpdate, time.Now()); ok {
			p.LastUpdate = ts
		}
	}
	return p
}

// handleSetItemProgress — PATCH /api/me/progress/{libraryItemId}
// Creates or updates the caller's progress on a book with Audiobookshelf's
// rules (ApplyProgressPatch): un-finishing resets the position, a rewind is
// kept, and a position within the finish threshold finishes the book. Like
// MeController.createUpdateMediaProgress it answers a plain 200 "OK".
func (h *Handler) handleSetItemProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	contentID := chi.URLParam(r, "libraryItemId")
	var body progressBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if h.deps.ProgressStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	item, err := h.visibleAudiobook(r.Context(), a, contentID)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "lookup item", err)
		return
	}
	if item == nil {
		writeABSText(w, http.StatusNotFound, "Library item not found")
		return
	}
	row, err := h.deps.ProgressStore.ApplyProgress(r.Context(), body.patch(a, contentID))
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	h.emitUserUpdated(r.Context(), a)
	if row != nil {
		h.publishUserState(r.Context(), a, []userStateChange{body.stateChange(*row)}, false)
	}
	writeABSStatus(w, http.StatusOK)
}

// stateChange is the change a progress write made to the book: a watched
// change when the body set the finished state, else a progress change.
func (b progressBody) stateChange(row ProgressRow) userStateChange {
	if b.IsFinished != nil {
		return bookStateChange(row.ContentID, &row.IsFinished)
	}
	return bookStateChange(row.ContentID, nil)
}

// handleBatchUpdateProgress — PATCH /api/me/progress/batch/update
// Applies each payload of the array body to the book its libraryItemId
// names, like MeController.batchUpdateMediaProgress: a payload that fails
// (unknown book, an episode) is skipped, and the reply is 200 "OK". An empty
// or missing array is 400.
func (h *Handler) handleBatchUpdateProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	var bodies []progressBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&bodies); err != nil || len(bodies) == 0 {
		writeABSText(w, http.StatusBadRequest, "Missing request payload")
		return
	}
	if h.deps.ProgressStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	updated := false
	var changes []userStateChange
	for _, body := range bodies {
		if body.EpisodeID != nil && *body.EpisodeID != "" {
			continue // a book has no episodes
		}
		item, err := h.visibleAudiobook(r.Context(), a, body.LibraryItemID)
		if err != nil {
			slog.WarnContext(r.Context(), "abs batch progress lookup failed", "component", "audiobooks",
				"content_id", body.LibraryItemID, "error", err)
			continue
		}
		if item == nil {
			continue
		}
		row, err := h.deps.ProgressStore.ApplyProgress(r.Context(), body.patch(a, body.LibraryItemID))
		if err != nil {
			slog.WarnContext(r.Context(), "abs batch progress update failed", "component", "audiobooks",
				"content_id", body.LibraryItemID, "error", err)
			continue
		}
		updated = true
		if row != nil {
			changes = append(changes, body.stateChange(*row))
		}
	}
	if updated {
		h.emitUserUpdated(r.Context(), a)
	}
	h.publishUserState(r.Context(), a, changes, false)
	writeABSStatus(w, http.StatusOK)
}

// syncPayload is the JSON body of POST /api/session/{sid}/sync and the final
// sync a close may carry.
type syncPayload struct {
	CurrentTime float64 `json:"currentTime"`
	// Duration, when the client sends it, is the book's duration; ABS
	// prefers it to the session's.
	Duration float64 `json:"duration"`
	// Accept both spellings: real ABS clients send "timeListened"; an older
	// silo-plugin draft used "timeListening".
	TimeListening float64 `json:"timeListening"`
	TimeListened  float64 `json:"timeListened"`
}

// timeDelta returns the accumulated listening time from whichever spelling
// the client used. Both fields are tried; non-zero wins. It is bounded to
// [0, maxSyncListeningSeconds], so a client cannot lower the stored total or
// overflow it.
func (p syncPayload) timeDelta() float64 {
	delta := p.TimeListened
	if p.TimeListening != 0 {
		delta = p.TimeListening
	}
	return min(max(delta, 0), maxSyncListeningSeconds)
}

// maxSyncListeningSeconds bounds the listening time one sync can report: a
// day, far beyond any interval between syncs.
const maxSyncListeningSeconds = 24 * 60 * 60

// openSession returns the caller's open /play session sid names. Like
// Audiobookshelf's openSessionMiddleware, a closed or unknown session is not
// found; so is another profile's, so a session's existence is not leaked.
// A reported play is not a /play session: its listening and its end come
// from the client's local-session reports.
func (h *Handler) openSession(ctx context.Context, a ctxAuth, sid string) (ABSPlaybackSession, bool) {
	if h.deps.PlaybackSessionStore == nil {
		return ABSPlaybackSession{}, false
	}
	sess, err := h.deps.PlaybackSessionStore.GetPlaybackSession(ctx, sid)
	if err != nil || sess.ReportOnly || sess.ClosedAt != nil || !sameABSPrincipal(a, sess.UserID, sess.ProfileID) {
		return ABSPlaybackSession{}, false
	}
	return sess, true
}

// handleSessionSync — POST /api/session/{sid}/sync
// Heartbeat the ABS clients send every ~10 s during playback
// (SessionController.sync): it adds the listening time to the session and
// saves the position as the caller's progress, rewinds included. A closed or
// unknown session is 404; the reply is 200 "OK".
func (h *Handler) handleSessionSync(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	sess, ok := h.openSession(r.Context(), a, chi.URLParam(r, "sid"))
	if !ok {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	var p syncPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	// ABS answers 500 when the session's book is gone.
	item, err := h.visibleAudiobook(r.Context(), a, sess.ContentID)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "lookup item", err)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	// When this fails the client gets an error and syncs again, so nothing
	// else is written: the retry would count the same listening twice.
	open, err := h.deps.PlaybackSessionStore.SyncPlaybackSession(r.Context(), sess.ID, p.CurrentTime, int(p.timeDelta()))
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if !open {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	h.mirrorSessionSync(r.Context(), a, sess, item, p, true)
	writeABSStatus(w, http.StatusOK)
}

// mirrorSessionSync writes a sync beyond the session row: the caller's
// progress, the mirrored native playback session's position and listening,
// and the realtime event other clients follow.
//
// The progress takes the client's position as it is, so a rewind is saved,
// with the book's duration and Audiobookshelf's finish rules
// (PlaybackSessionManager.syncSession). A play that began before the book's
// progress was reset writes none, so it cannot bring the progress back.
// When requireOpen is true (periodic /sync), the store also checks that the
// session row is still open so a delayed sync cannot overwrite /close.
func (h *Handler) mirrorSessionSync(ctx context.Context, a ctxAuth, sess ABSPlaybackSession, item *models.MediaItem, p syncPayload, requireOpen bool) {
	if h.deps.ProgressStore != nil {
		duration := p.Duration
		if duration <= 0 {
			duration = sess.DurationSeconds
		}
		if duration <= 0 {
			duration = audiobookDurationSeconds(item)
		}
		position := p.CurrentTime
		patch := ProgressPatch{
			UserID:        a.UserID,
			ProfileID:     a.ProfileID,
			ContentID:     sess.ContentID,
			CurrentTime:   &position,
			Duration:      &duration,
			NotResetSince: sess.StartedAt,
		}
		if requireOpen {
			patch.RequireOpenSessionID = sess.ID
		}
		row, err := h.deps.ProgressStore.ApplyProgress(ctx, patch)
		if err != nil {
			slog.WarnContext(ctx, "abs session sync: save progress failed", "component", "audiobooks",
				"session_id", sess.ID, "content_id", sess.ContentID, "error", err)
		}
		h.emitItemProgress(ctx, a, row, sess.ID, storedDeviceDescription(sess.DeviceInfo))
	}
	// The row's listening total after this sync. The native session credits
	// how far it rose since the last total it saw, so a sync another replica
	// handled still counts here.
	total := float64(sess.TimeListeningSeconds + int(p.timeDelta()))
	h.updateNativePlaybackProgress(ctx, sess.ID, p.CurrentTime, total)
}

// handleSessionClose — POST /api/session/{sid}/close
// Ends a play session (SessionController.close). A body is the
// client's final sync: it is applied like a sync before the session closes,
// so playback since the last periodic sync is kept. An empty body closes
// without a sync. A closed or unknown session is 404; the reply is 200 "OK".
func (h *Handler) handleSessionClose(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	sid := chi.URLParam(r, "sid")
	sess, ok := h.openSession(r.Context(), a, sid)
	if !ok {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	final := readFinalSync(r, sid)

	// The final sync needs the same item access a periodic one does; ABS
	// still closes the session when the book is gone.
	var closeSync *FinalSync
	var item *models.MediaItem
	if final != nil {
		var lookupErr error
		item, lookupErr = h.visibleAudiobook(r.Context(), a, sess.ContentID)
		if lookupErr != nil {
			slog.WarnContext(r.Context(), "abs session close: item lookup failed", "component", "audiobooks",
				"session_id", sid, "content_id", sess.ContentID, "error", lookupErr)
		}
		if item != nil {
			closeSync = &FinalSync{PositionSeconds: final.CurrentTime, ListeningSeconds: int(final.timeDelta())}
		}
	}
	// The final sync and the close are one statement. Of concurrent or
	// repeated closes only the one that closes the session applies its final
	// sync, so a stale one never reaches the progress, the native session or
	// the user's other clients; the others find no open session.
	closed, err := h.deps.PlaybackSessionStore.ClosePlaybackSession(r.Context(), sid, closeSync)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if !closed {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if closeSync != nil {
		h.mirrorSessionSync(r.Context(), a, sess, item, *final, false)
		// A close on a replica without the native copy records the play from
		// this row (absDetachedSession), which must include the final sync.
		sess.CurrentPositionSeconds = closeSync.PositionSeconds
		sess.TimeListeningSeconds += closeSync.ListeningSeconds
	}
	h.stopNativePlaybackSession(r.Context(), &sess)
	h.stopTranscodedStream(r.Context(), &sess)

	h.emitSessionClosed(r, a, sess, item)
	// The syncs saved the progress without announcing it, as native
	// playback's heartbeats do; the close announces it, as a native stop.
	h.publishUserState(r.Context(), a, []userStateChange{playStoppedChange(sess.ContentID)}, true)
	writeABSStatus(w, http.StatusOK)
}

// readFinalSync reads the final sync a close may carry. It is best effort: a
// body that cannot be read, or one without a currentTime ({}, null), is no
// final sync, and the session closes at its last synced position.
func readFinalSync(r *http.Request, sid string) *syncPayload {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var p struct {
		syncPayload
		CurrentTime *float64 `json:"currentTime"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.WarnContext(r.Context(), "abs session close: ignoring unreadable final sync", "component", "audiobooks",
			"session_id", sid, "error", err)
		return nil
	}
	if p.CurrentTime == nil {
		return nil
	}
	p.syncPayload.CurrentTime = *p.CurrentTime
	return &p.syncPayload
}

// handleGetSession — GET /api/session/{sid}
// Returns the caller's open session as /play returned it
// (SessionController.getOpenSession); an admin may read any account's. A
// closed or unknown session is 404.
func (h *Handler) handleGetSession(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	sid := chi.URLParam(r, "sid")
	sess, ok := h.openSession(r.Context(), a, sid)
	if !ok {
		sess, ok = h.adminOpenSession(r, a, sid)
	}
	if !ok {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	access, err := h.accessFilterForAuth(r.Context(), ctxAuth{UserID: sess.UserID, ProfileID: sess.ProfileID})
	if err != nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), sess.ContentID, access)
	if err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), sess.ContentID, access)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, h.playbackSessionForClient(r, access, sess, item, files))
}

// visibleAudiobook returns the audiobook when the caller can see it, (nil, nil)
// when absent or outside access, or an error on backend failure.
func (h *Handler) visibleAudiobook(ctx context.Context, a ctxAuth, contentID string) (*models.MediaItem, error) {
	if contentID == "" {
		return nil, nil
	}
	access, err := h.accessFilterForAuth(ctx, a)
	if err != nil {
		return nil, err
	}
	return h.deps.MediaStore.GetAudiobookByID(ctx, contentID, access)
}

// ---------------------------------------------------------------------------
// Serialisation helpers
// ---------------------------------------------------------------------------

// progressRowToABS shapes a ProgressRow into the ABS /me/progress wire format.
// The `id` field is ProgressID, which the progress routes accept back.
func progressRowToABS(p ProgressRow) map[string]any {
	lastMs := p.UpdatedAt.UnixMilli()
	out := map[string]any{
		"id":            ProgressID(p.UserID, p.ProfileID, p.ContentID),
		"libraryItemId": p.ContentID,
		"mediaItemId":   p.ContentID,
		"currentTime":   p.CurrentSeconds,
		"duration":      p.DurationSeconds,
		"isFinished":    p.IsFinished,
		"progress":      p.ProgressPct,
		"startedAt":     lastMs,
		"finishedAt":    nil,
		"lastUpdate":    lastMs,
	}
	// The rest of real ABS MediaProgress.getOldMediaProgress's key set, so
	// strict clients decode the rows the user object carries.
	out["userId"] = p.UserID
	out["episodeId"] = nil
	out["mediaItemType"] = LibraryMediaType
	out["hideFromContinueListening"] = p.HideFromContinue
	out["ebookLocation"] = nil
	out["ebookProgress"] = 0
	if p.IsFinished {
		out["finishedAt"] = lastMs
	}
	return out
}

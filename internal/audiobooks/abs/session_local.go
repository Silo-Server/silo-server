package abs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---------------------------------------------------------------------------
// Offline session sync (ABS SessionController.syncLocal / syncLocalSessions)
// ---------------------------------------------------------------------------
//
// The official ABS mobile app records playback while offline into local
// PlaybackSession objects, then POSTs them back on reconnect so the server's
// media progress catches up. Two endpoints implement this:
//
//   POST /session/local      — one session   (SessionController.syncLocal)
//   POST /session/local-all  — many sessions (SessionController.syncLocalSessions)
//
// Real ABS (server/managers/PlaybackSessionManager.js):
//   - syncLocalSessionRequest: syncLocalSession(one) → 200 on success,
//     500 + error text on failure.
//   - syncLocalSessionsRequest: reads req.body.sessions, loops each through
//     syncLocalSession, replies { results: [ {id, success, error?,
//     progressSynced} ] } with HTTP 200 regardless of per-session outcome.
//   - syncLocalSession returns {id, success:false, error} when the library
//     item can't be found, else {id, success:true, progressSynced}.
//
// Every session's position is saved as the caller's progress the way ABS
// syncLocalSession saves it: the session's currentTime as it is (a rewind
// included), the book's duration, and the finish rules, unless the stored
// progress changed after the session's updatedAt (an offline session
// uploaded late does not overwrite newer progress) or the book's progress was
// reset after it. A progress row the session creates takes the time of the
// write, and one it updates takes the session's updatedAt, as
// Audiobookshelf's createUpdateMediaProgressFromPayload and
// applyProgressUpdate store them; a later upload compares with that time.
//
// Every synced session is also a session record, as Audiobookshelf records
// it (syncLocalSession creates or updates the PlaybackSession by its id), so
// it is in the listening sessions and stats. Some clients (Plappa and
// Prologue on iOS) never call /play: they stream the files directly and post
// their local session every few seconds while playing. A session the client
// updated moments ago is such a live play, and is tracked as a reported play
// (see trackReportedPlay), so admin Activity and Playback History show it; its
// row is the session's record. Any other session (offline listening synced
// late) is recorded by RecordLocalSession, once per client session: a resent
// copy, or an upload of a session first seen live, updates the row the
// session already has. A session id that is another account's or profile's
// session is refused.

// localPlaybackSession is the subset of the ABS PlaybackSession payload the
// client POSTs for offline sync that silo acts on. EpisodeID is a pointer so a
// present-but-null value (audiobook) is distinguishable from a podcast episode.
type localPlaybackSession struct {
	ID            string  `json:"id"`
	LibraryItemID string  `json:"libraryItemId"`
	EpisodeID     *string `json:"episodeId"`
	CurrentTime   float64 `json:"currentTime"`
	StartTime     float64 `json:"startTime"`
	TimeListening float64 `json:"timeListening"`
	DisplayTitle  string  `json:"displayTitle"`
	// PlayMethod and MediaPlayer are stored with the session as sent; a
	// session without a play method is a local one.
	PlayMethod  *float64 `json:"playMethod"`
	MediaPlayer *string  `json:"mediaPlayer"`
	// UpdatedAt and StartedAt are when the client last updated and started
	// the session, in Unix milliseconds. Some clients send a fraction.
	UpdatedAt  unixMillis    `json:"updatedAt"`
	StartedAt  unixMillis    `json:"startedAt"`
	DeviceInfo absDeviceInfo `json:"deviceInfo"`
}

// unixMillis is an optional Unix time in milliseconds. A value that is not a
// number reads as zero (unknown) rather than rejecting the session.
type unixMillis float64

func (m *unixMillis) UnmarshalJSON(data []byte) error {
	var v float64
	if json.Unmarshal(data, &v) == nil {
		*m = unixMillis(v)
	}
	return nil
}

// isLive reports whether the client updated the session within
// liveReportWindow before now, by the device's clock, or at most
// liveReportFutureSkew after it: playback happening now rather than a late
// sync. Both together stay inside the sweep's idle window for reported
// plays, so a late copy of a play's last report cannot start it again.
func (s localPlaybackSession) isLive(now time.Time) bool {
	v := float64(s.UpdatedAt)
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > float64(now.Add(liveReportFutureSkew).UnixMilli()) {
		return false
	}
	age := now.Sub(time.UnixMilli(int64(v)))
	return age <= liveReportWindow && age >= -liveReportFutureSkew
}

// localSyncResult is the per-session object ABS syncLocalSession returns:
// {id, success, progressSynced} on success, {id, success, error} on failure.
type localSyncResult struct {
	ID             string `json:"id"`
	Success        bool   `json:"success"`
	Error          string `json:"error,omitempty"`
	ProgressSynced *bool  `json:"progressSynced,omitempty"`
}

func localSyncFailed(id, reason string) localSyncResult {
	return localSyncResult{ID: id, Error: reason}
}

func localSyncDone(id string, progressSynced bool) localSyncResult {
	return localSyncResult{ID: id, Success: true, ProgressSynced: &progressSynced}
}

// handleSyncLocalSession — POST /session/local
// Syncs a single offline-recorded session. Matches ABS syncLocalSessionRequest:
// 200 on success, 500 + error text when the item can't be resolved.
func (h *Handler) handleSyncLocalSession(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	var sess localPlaybackSession
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&sess); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	res, changed := h.syncOneLocalSession(r, a, access, sess, &reportBudget{left: 1})
	if !res.Success {
		// Real ABS: res.status(500).send(result.error).
		writeABSText(w, http.StatusInternalServerError, res.Error)
		return
	}
	h.publishUserState(r.Context(), a, changed, false)
	// Real ABS: res.sendStatus(200) — plain 200, no JSON body.
	writeABSStatus(w, http.StatusOK)
}

// handleSyncLocalSessions — POST /session/local-all
// Batch-syncs offline-recorded sessions. Matches ABS syncLocalSessionsRequest:
// reads {sessions: [...]}, loops each, always replies 200 with
// {results: [...]}. A bad session never fails the whole batch.
func (h *Handler) handleSyncLocalSessions(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	// Decode into raw messages so one malformed session doesn't sink the batch.
	var body struct {
		Sessions []json.RawMessage `json:"sessions"`
		// DeviceInfo names the client for every session in the batch, as
		// Audiobookshelf clients send it on /session/local-all.
		DeviceInfo absDeviceInfo `json:"deviceInfo"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	results := make([]localSyncResult, 0, len(body.Sessions))
	var changes []userStateChange
	budget := &reportBudget{left: maxReportedPlaysPerAccount}
	for _, raw := range body.Sessions {
		var sess localPlaybackSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			slog.WarnContext(r.Context(), "abs local session sync: skipping malformed session", "component", "audiobooks", "error", err)
			results = append(results, localSyncFailed("", "invalid session"))
			continue
		}
		if sess.DeviceInfo.ClientName == "" {
			sess.DeviceInfo = body.DeviceInfo
		}
		res, changed := h.syncOneLocalSession(r, a, access, sess, budget)
		results = append(results, res)
		changes = append(changes, changed...)
	}
	h.publishUserState(r.Context(), a, changes, false)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// syncOneLocalSession records one local session, applies its position to the
// caller's media progress, and returns the ABS-shaped per-session result with
// the progress change to announce to Silo's clients, if any. A live session's
// reports are a play's heartbeats, which native playback does not announce; a
// late sync of offline listening is announced as native progress syncs are.
// It never panics and never propagates an error to fail a batch.
func (h *Handler) syncOneLocalSession(r *http.Request, a ctxAuth, access catalog.AccessFilter, sess localPlaybackSession, budget *reportBudget) (localSyncResult, []userStateChange) {
	ctx := r.Context()

	// A book has no episodes, so ABS finds no progress to update for an
	// episode session; it still counts as synced.
	if sess.EpisodeID != nil && *sess.EpisodeID != "" {
		return localSyncDone(sess.ID, false), nil
	}
	if sess.LibraryItemID == "" || h.deps.MediaStore == nil {
		return localSyncFailed(sess.ID, "Media item not found"), nil
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(ctx, sess.LibraryItemID, access)
	if err != nil || item == nil {
		if err != nil {
			slog.WarnContext(ctx, "abs local session sync: media lookup failed", "component", "audiobooks",
				"library_item_id", sess.LibraryItemID, "error", err)
		}
		return localSyncFailed(sess.ID, "Media item not found"), nil
	}
	if h.sessionOfAnother(ctx, a, sess.ID) {
		return localSyncFailed(sess.ID, invalidLocalSession), nil
	}

	if !h.trackReportedPlay(r, a, access, sess, budget) {
		owned, err := h.recordLocalSession(r, a, access, sess, item)
		if err != nil {
			return localSyncFailed(sess.ID, "Failed to record session"), nil
		}
		if !owned {
			return localSyncFailed(sess.ID, invalidLocalSession), nil
		}
	}
	if h.deps.ProgressStore == nil {
		return localSyncDone(sess.ID, false), nil
	}
	// ABS compares the progress's update time with the session's updatedAt,
	// else its startedAt.
	now := time.Now()
	lastUpdate := sess.lastUpdate()
	position := sess.CurrentTime
	duration := audiobookDurationSeconds(item)
	patch := ProgressPatch{
		UserID:            a.UserID,
		ProfileID:         a.ProfileID,
		ContentID:         sess.LibraryItemID,
		CurrentTime:       &position,
		Duration:          &duration,
		SkipIfStoredNewer: true,
	}
	if ts, ok := parseABSUnixMillis(float64(lastUpdate), now); ok {
		patch.LastUpdate = ts
		patch.NotResetSince = ts
	}
	row, err := h.deps.ProgressStore.ApplyProgress(ctx, patch)
	if err != nil {
		slog.WarnContext(ctx, "abs local session sync: save progress failed", "component", "audiobooks",
			"library_item_id", sess.LibraryItemID, "error", err)
		return localSyncFailed(sess.ID, "Failed to save progress"), nil
	}
	h.emitItemProgress(ctx, a, row, sess.ID, describeDevice(sess.DeviceInfo.Model, sess.DeviceInfo.SDKVersion, sess.DeviceInfo.ClientVersion))
	var changed []userStateChange
	if row != nil && !sess.isLive(time.Now()) {
		changed = append(changed, bookStateChange(row.ContentID, nil))
	}
	return localSyncDone(sess.ID, row != nil), changed
}

// invalidLocalSession is the error of a local session Silo cannot record.
const invalidLocalSession = "invalid session"

// lastUpdate is the session's updatedAt, else its startedAt, in Unix
// milliseconds, as Audiobookshelf's PlaybackSession takes it.
func (s localPlaybackSession) lastUpdate() unixMillis {
	if s.UpdatedAt > 0 {
		return s.UpdatedAt
	}
	return s.StartedAt
}

// sessionOfAnother reports whether id is another account's or profile's
// session. A failed lookup reports false: RecordLocalSession checks again.
func (h *Handler) sessionOfAnother(ctx context.Context, a ctxAuth, id string) bool {
	if h.deps.PlaybackSessionStore == nil || id == "" {
		return false
	}
	stored, err := h.deps.PlaybackSessionStore.GetPlaybackSession(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			slog.WarnContext(ctx, "abs local session sync: session lookup failed", "component", "audiobooks", "error", err)
		}
		return false
	}
	return !sameABSPrincipal(a, stored.UserID, stored.ProfileID)
}

// recordLocalSession records a session that is not a tracked live play (see
// RecordLocalSession). It reports owned=false when the session's id belongs to
// another account or profile, and returns persistence errors so the caller
// does not acknowledge failed offline syncs as succeeded.
func (h *Handler) recordLocalSession(r *http.Request, a ctxAuth, access catalog.AccessFilter, sess localPlaybackSession, item *models.MediaItem) (bool, error) {
	ctx := r.Context()
	if h.deps.PlaybackSessionStore == nil || sess.ID == "" {
		return true, nil
	}
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, sess.LibraryItemID, access)
	if err != nil {
		slog.WarnContext(ctx, "abs local session sync: load files for the session record failed", "component", "audiobooks",
			"library_item_id", sess.LibraryItemID, "error", err)
	}
	// ABS takes a session's start from its updatedAt when it has no
	// startedAt, and its updatedAt from its startedAt.
	now := time.Now()
	updatedAt := sess.lastUpdate()
	startedAt := sess.StartedAt
	if startedAt <= 0 {
		startedAt = updatedAt
	}
	record := LocalSession{
		UserID:           a.UserID,
		ProfileID:        a.ProfileID,
		ID:               sess.ID,
		ContentID:        sess.LibraryItemID,
		PositionSeconds:  sess.CurrentTime,
		ListeningSeconds: sess.TimeListening,
		StartedAt:        now,
		UpdatedAt:        now,
		Details:          h.localSessionDetails(r, a, access, sess, files, item),
	}
	if ts, ok := parseABSUnixMillis(float64(startedAt), now); ok {
		record.StartedAt = ts
		if uts, uok := parseABSUnixMillis(float64(updatedAt), now); uok {
			record.UpdatedAt = uts
		} else {
			record.UpdatedAt = ts
		}
	}
	owned, err := h.deps.PlaybackSessionStore.RecordLocalSession(ctx, record)
	if err != nil {
		slog.WarnContext(ctx, "abs local session sync: record session failed", "component", "audiobooks",
			"library_item_id", sess.LibraryItemID, "error", err)
		return false, err
	}
	return owned, nil
}

// localSessionDetails are the fields a local session's record keeps: the
// library holding the book, the client's device, the player and play method
// the client sent (a local play when it sent none), where its session
// started, and the book's duration.
func (h *Handler) localSessionDetails(r *http.Request, a ctxAuth, access catalog.AccessFilter, sess localPlaybackSession, files []*models.MediaFile, item *models.MediaItem) LocalSessionDetails {
	device, _ := json.Marshal(sess.DeviceInfo.sessionDevice(a.UserID, requestClientIP(r)))
	playMethod := PlayMethodLocal
	if m := sess.PlayMethod; m != nil && *m >= PlayMethodDirectPlay && *m <= PlayMethodLocal && *m == math.Trunc(*m) {
		playMethod = int(*m)
	}
	duration := bookDurationSeconds(files)
	if duration <= 0 {
		duration = audiobookDurationSeconds(item)
	}
	out := LocalSessionDetails{
		LibraryID:        audiobookLibraryID(h.libraryForFiles(r.Context(), access, files)),
		DeviceInfo:       device,
		PlayMethod:       playMethod,
		StartTimeSeconds: max(sess.StartTime, 0),
		DurationSeconds:  duration,
	}
	if sess.MediaPlayer != nil {
		out.MediaPlayer = *sess.MediaPlayer
	}
	return out
}

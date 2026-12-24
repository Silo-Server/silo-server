package abs

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// PlayMethod values, as Audiobookshelf numbers them (server/utils/constants.js).
const (
	PlayMethodDirectPlay   = 0
	PlayMethodDirectStream = 1
	PlayMethodTranscode    = 2
	PlayMethodLocal        = 3
)

// playRequest is the body of POST /api/items/{id}/play: the options
// Audiobookshelf's PlaybackSessionManager.startSession reads.
type playRequest struct {
	DeviceInfo  absDeviceInfo `json:"deviceInfo"`
	MediaPlayer string        `json:"mediaPlayer"`
	absPlayOptions
}

// handlePlayStart handles POST /api/items/{libraryItemId}/play.
//
// It starts a playback session, as PlaybackSessionManager.startSession does:
// the session starts at the caller's saved position (0 for a finished book),
// records the client's device and player, and answers
// PlaybackSession.toJSONForClient: the session with its audio tracks and the
// expanded library item. A direct play's tracks name the item file route
// (/api/items/{id}/file/{ino}); the ABS apps stream the session's public
// track route instead, which they build from the session id.
func (h *Handler) handlePlayStart(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}

	contentID := chi.URLParam(r, "libraryItemId")

	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), contentID, access)
	if err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}

	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), contentID, access)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}

	// A lookup failure starts at 0, which is always correct for a first listen.
	currentTime, err := resolveResumeTime(r.Context(), h.deps.ProgressStore, a.UserID, a.ProfileID, contentID)
	if err != nil {
		slog.DebugContext(r.Context(), "play: progress lookup failed", "component", "audiobooks", "user", a.UserID, "item", contentID, "err", err)
	}

	// The body is optional, and a malformed field leaves only that field
	// unset.
	var req playRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	// The play-method decision (play_method.go, hls.go).
	transcode := h.hlsPlayback(r.Context(), req.absPlayOptions, files)

	sessionID := uuid.NewString()
	if nativeSession, err := h.startNativePlaybackSession(r, a, files, currentTime, req.DeviceInfo, transcode); err != nil {
		writeNativePlaybackStartError(w, err)
		return
	} else if nativeSession != nil {
		sessionID = nativeSession.ID
	}

	deviceInfo, _ := json.Marshal(req.DeviceInfo.sessionDevice(a.UserID, requestClientIP(r)))
	now := time.Now()
	sess := ABSPlaybackSession{
		ID:                     sessionID,
		UserID:                 a.UserID,
		ProfileID:              a.ProfileID,
		ContentID:              contentID,
		CurrentPositionSeconds: currentTime,
		StartedAt:              now,
		LastSyncAt:             now,
		LibraryID:              audiobookLibraryID(h.libraryForFiles(r.Context(), access, files)),
		DeviceInfo:             deviceInfo,
		MediaPlayer:            cmp.Or(req.MediaPlayer, "unknown"),
		PlayMethod:             PlayMethodDirectPlay,
		StartTimeSeconds:       currentTime,
		DurationSeconds:        bookDurationSeconds(files),
		SignInFamilyID:         a.FamilyID,
		APIKeyID:               a.APIKeyID,
	}
	if len(files) > 0 {
		fid := files[0].ID
		sess.MediaFileID = &fid
	}
	// Persist the session row so syncs, the close and the public track
	// route can find it on any server.
	if h.deps.PlaybackSessionStore != nil {
		if err := h.deps.PlaybackSessionStore.InsertPlaybackSession(r.Context(), sess); err != nil {
			// Non-fatal: log but still return the manifest so the client
			// can play. Heartbeat/close calls will fail with 404 until the
			// next play_start lands cleanly.
			slog.WarnContext(r.Context(), "abs play: persist session failed", "component", "audiobooks",
				"session_id", sessionID, "content_id", contentID, "err", err)
		}
	}

	if transcode {
		// Records the session as a transcode and starts its stream; a session
		// that cannot be transcoded stays a direct play.
		sess.PlayMethod = h.startTranscodedStream(r.Context(), sess, files)
		if sess.PlayMethod == PlayMethodDirectPlay {
			h.downgradeNativePlaybackToDirect(r.Context(), r, sess.ID, files)
		}
	}

	session := h.playbackSessionForClient(r, access, sess, item, files)
	h.emitStreamUpdate(r.Context(), a, session)
	writeJSON(w, http.StatusOK, session)
}

// playbackSessionForClientJSON is Audiobookshelf's
// PlaybackSession.toJSONForClient: the session with the audio tracks a play
// streams and the expanded library item.
type playbackSessionForClientJSON struct {
	playbackSessionJSON
	AudioTracks any         `json:"audioTracks"`
	LibraryItem LibraryItem `json:"libraryItem"`
}

// playbackSessionForClient is the toJSONForClient of a session: its stored
// fields, the tracks a direct play streams, and the expanded library item.
func (h *Handler) playbackSessionForClient(r *http.Request, access catalog.AccessFilter, sess ABSPlaybackSession, item *models.MediaItem, files []*models.MediaFile) playbackSessionForClientJSON {
	return h.playbackSessionForClientWithBase(r.Context(), h.absBaseURL(r), access, sess, item, files)
}

func (h *Handler) playbackSessionForClientWithBase(ctx context.Context, baseURL string, access catalog.AccessFilter, sess ABSPlaybackSession, item *models.MediaItem, files []*models.MediaFile) playbackSessionForClientJSON {
	// The session's tracks, chapters and duration are its library item's,
	// as in ABS (direct play hands out Book.getTracklist).
	libraryItem := siloItemToLibraryItemDetail(item, files, h.libraryForFiles(ctx, access, files), baseURL, h.bookFolders(ctx, access))
	out := playbackSessionForClientJSON{
		playbackSessionJSON: sessionJSON(sess, item, baseURL),
		AudioTracks:         libraryItem.Media.Tracks,
		LibraryItem:         libraryItem,
	}
	if sess.PlayMethod == PlayMethodTranscode {
		// A transcoded session streams one HLS track instead of the files.
		out.AudioTracks = []hlsAudioTrack{hlsSessionTrack(sess.ID, item.Title, libraryItem.Media.Duration)}
	}
	out.Chapters = libraryItem.Media.Chapters
	out.CoverPath = libraryItem.Media.CoverPath
	return out
}

// buildSiloPlayMediaMetadata builds the playbackSession.mediaMetadata object
// from a silo MediaItem. The mobile player reads this for the "Now Playing"
// widget and playback history; missing keys cause the audio loader to abort.
func buildSiloPlayMediaMetadata(item *models.MediaItem) map[string]any {
	title := item.Title

	authors := make([]map[string]any, 0)
	authorNames := make([]string, 0)
	narrators := make([]string, 0)
	for _, p := range item.People {
		switch p.Kind {
		case models.PersonKindAuthor:
			authors = append(authors, map[string]any{
				"id":   strconv.FormatInt(p.ID, 10),
				"name": p.Name,
			})
			authorNames = append(authorNames, p.Name)
		case models.PersonKindNarrator:
			narrators = append(narrators, p.Name)
		}
	}

	authorName := strings.Join(authorNames, ", ")
	lastFirsts := make([]string, len(authorNames))
	for i, n := range authorNames {
		lastFirsts[i] = toLastFirst(n)
	}
	authorNameLF := strings.Join(lastFirsts, ", ")

	publishedYear := ""
	if item.Year > 0 {
		publishedYear = strconv.Itoa(item.Year)
	}
	var publishedDate any
	if item.ReleaseDate != nil && *item.ReleaseDate != "" &&
		(publishedYear == "" || *item.ReleaseDate != publishedYear+"-01-01") {
		publishedDate = nilIfEmpty(*item.ReleaseDate)
	}

	genres := item.Genres
	if genres == nil {
		genres = []string{}
	}
	series := make([]map[string]any, 0, len(item.AudiobookSeries))
	seriesNames := make([]string, 0, len(item.AudiobookSeries))
	for _, membership := range item.AudiobookSeries {
		name := strings.TrimSpace(membership.Name)
		if name == "" {
			continue
		}
		id := membership.Key
		if id == "" {
			id = SeriesID(name)
		}
		obj := map[string]any{"id": id, "name": name}
		label := name
		if membership.Index != nil {
			seq := strconv.FormatFloat(*membership.Index, 'f', -1, 64)
			obj["sequence"] = seq
			label += " #" + seq
		}
		series = append(series, obj)
		seriesNames = append(seriesNames, label)
	}
	var publisher any
	if len(item.Studios) > 0 && strings.TrimSpace(item.Studios[0]) != "" {
		publisher = strings.TrimSpace(item.Studios[0])
	}

	return map[string]any{
		"title":             title,
		"titleIgnorePrefix": titleIgnorePrefix(title),
		"subtitle":          nilIfEmpty(item.Tagline),
		"authors":           authors,
		"authorName":        authorName,
		"authorNameLF":      authorNameLF,
		"narrators":         narrators,
		"narratorName":      strings.Join(narrators, ", "),
		"series":            series,
		"seriesName":        strings.Join(seriesNames, ", "),
		"genres":            genres,
		"tags":              []string{},
		"publishedYear":     nilIfEmpty(publishedYear),
		"publishedDate":     publishedDate,
		"publisher":         publisher,
		"description":       nilIfEmpty(item.Overview),
		"descriptionPlain":  nilIfEmpty(stripHTML(item.Overview)),
		"isbn":              nil,
		"asin":              nil,
		"language":          nilIfEmpty(audiobookLanguage(item)),
		"explicit":          false,
		"abridged":          false,
	}
}

// ---------------------------------------------------------------------------
// Play response helpers
// ---------------------------------------------------------------------------

// nilIfEmpty returns nil when s is blank, otherwise the string itself.
// This mirrors the plugin's pattern: ABS clients treat null and ""
// differently on some fields (publisher, description, isbn, etc.).
func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// toLastFirst converts "First Last" → "Last, First" for the authorNameLF
// field the mobile "Now Playing" widget renders.
func toLastFirst(name string) string {
	parts := strings.Fields(name)
	if len(parts) < 2 {
		return name
	}
	return parts[len(parts)-1] + ", " + strings.Join(parts[:len(parts)-1], " ")
}

// stripHTML removes HTML angle-bracket tags from a description so the mobile
// "Now Playing" body renderer doesn't have to. Cheap and good enough for
// the descriptions silo metadata sources produce.
func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			if !unicode.IsControl(r) {
				b.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// resolveResumeTime returns the position a play starts at: the saved
// currentTime for (userID, profileID, contentID), or 0 when there is none or
// the book is finished (Audiobookshelf restarts a finished book).
// Returned error is propagated so callers can log it; the caller is expected
// to fall back to 0 on error (a fresh-listen start is always correct).
func resolveResumeTime(ctx context.Context, store ProgressStore, userID, profileID, contentID string) (float64, error) {
	if store == nil {
		return 0, nil
	}
	row, err := store.GetProgress(ctx, userID, profileID, contentID)
	if err != nil {
		return 0, err
	}
	if row == nil || row.IsFinished {
		return 0, nil
	}
	return row.CurrentSeconds, nil
}

package abs

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	publicTrackSessionTTL = 24 * time.Hour
	absMediaCacheControl  = "private, no-store"
)

// setABSMediaNoStore marks an authorized ABS byte response non-cacheable by
// shared and private caches, adding any request headers that decide access to
// Vary without overwriting existing fields such as Accept-Encoding or Origin.
func setABSMediaNoStore(h http.Header, cacheControl string, varyHeaders ...string) {
	h.Set("Cache-Control", cacheControl)
	h.Set("CDN-Cache-Control", "no-store")
	h.Set("Surrogate-Control", "no-store")
	for _, field := range varyHeaders {
		httpstream.AddVary(h, field)
	}
}

// trackInoFor is the ino earlier builds sent for the file at a 0-based
// position in a book (a hash of the content ID and the position). Apps that
// saved those inos with their downloads still ask for them, so file routes
// accept them alongside the path-based inoForPath.
func trackInoFor(contentID string, fileIdx int) string {
	sum := md5.Sum([]byte(contentID + "/" + strconv.Itoa(fileIdx)))
	hexStr := hex.EncodeToString(sum[:6])
	n, _ := strconv.ParseUint(hexStr, 16, 64)
	return strconv.FormatUint(n, 10)
}

// handleFileStream serves the audio bytes for one file of an audiobook library
// item. Real ABS uses /api/items/{id}/file/{ino}/download for offline-save
// and /api/items/{id}/file/{ino}?token=<jwt> for iOS streaming; both URL
// patterns share this handler.
//
// Auth is via the bearerAuth middleware, which accepts the Authorization header
// and a ?token= query-param fallback (the iOS streaming variant uses ?token=
// because AVPlayer doesn't add Authorization on its own subrequests).
//
// "ino" in real ABS is the file's filesystem inode. We synthesise an
// MD5-derived inode-shaped string per trackInoFor — the same value emitted by
// handlePlayStart. To reverse: call GetMediaFiles for the item, then find the
// file whose index matches the ino. As a fallback we also accept a bare
// 0-based integer index.
//
// Behaviour:
//   - Validate ABS bearer token (bearerAuth middleware has already done this).
//   - Look up the requested file in silo's media_files table.
//   - Serve the bytes directly with Range-request support via playback.ServeDirectPlay.
//   - Serve /download paths through serveFileDownload instead, which applies
//     the download rules. As in real ABS, only /download needs the download
//     permission: the bare route is a stream, which an account that may not
//     download still plays, as on the native and Jellyfin-compatible APIs.
func (h *Handler) handleFileStream(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Authorization")
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}

	contentID := chi.URLParam(r, "libraryItemId")
	inoStr := chi.URLParam(r, "ino")

	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), contentID, access)
	if err != nil || len(files) == 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}

	fileIdx := audioFileIndexForIno(contentID, files, inoStr)
	if fileIdx < 0 {
		// Not an audio part: one of the book folder's other files (its cover
		// image, an ebook, a metadata file), which ABS serves the same way.
		h.serveItemFolderFile(w, r, a, access, files, inoStr)
		return
	}

	mediaFile := files[fileIdx]
	if strings.HasSuffix(r.URL.Path, "/download") {
		h.serveFileDownload(w, r, a, mediaFile.ID, access)
		return
	}
	// §4.2b: a bare file stream has a user but no stable playback session, so it
	// is a Transfer, never cap-relevant and never subject to per-session rules.
	attachABSTransfer(r.Context(), a.UserID, a.ProfileID, mediaFile.ID)

	// Set Content-Type for audio files. ServeDirectPlay uses MimeFromExtension
	// which covers video containers; we override with audio-specific MIME
	// types because ABS clients pattern-match on Content-Type.
	ext := strings.ToLower(filepath.Ext(mediaFile.FilePath))
	if ct := audioContentType(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
	}

	if err := playback.ServeDirectPlay(w, r, mediaFile.FilePath); err != nil {
		// ServeDirectPlay has already written an error response; just log.
		return
	}
}

// audioFileIndexForIno is the position in files of the audio part an ino
// names: its path-based ino, the position-based ino earlier builds sent, or a
// bare 0-based index some third-party callers pass. -1 when none matches.
func audioFileIndexForIno(contentID string, files []*models.MediaFile, ino string) int {
	for i, f := range files {
		if f != nil && inoForPath(f.FilePath) == ino {
			return i
		}
	}
	for i := range files {
		if trackInoFor(contentID, i) == ino {
			return i
		}
	}
	if n, err := strconv.Atoi(ino); err == nil && n >= 0 && n < len(files) {
		return n
	}
	return -1
}

// serveItemFolderFile serves a file of the book's folder that is not one of
// its audio parts, found by its ino in a listing of the folder (the files
// libraryFiles lists). The /download variant needs the download permission
// and names the file in Content-Disposition, as for audio parts.
func (h *Handler) serveItemFolderFile(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, files []*models.MediaFile, ino string) {
	root := itemRootPath(files)
	listing, _ := h.bookFolders(r.Context(), access)(root, files)
	var entry *folderEntry
	for i := range listing {
		if absFileType(listing[i].Path) != fileTypeAudio && inoForPath(listing[i].Path) == ino {
			entry = &listing[i]
			break
		}
	}
	if root == "" || entry == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	isDownload := strings.HasSuffix(r.URL.Path, "/download")
	if isDownload {
		if err := h.checkDownload(r.Context(), a.UserID); err != nil {
			writeABSStatus(w, http.StatusForbidden)
			return
		}
	}
	f, err := fspath.Open(entry.Path)
	if err != nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	if len(files) > 0 && files[0] != nil {
		attachABSTransfer(r.Context(), a.UserID, a.ProfileID, files[0].ID)
	}
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(entry.Path)))
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if isDownload || isActiveWebContentType(ct) {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{dispositionFilename: fspath.Display(filepath.Base(entry.Path))}))
	}
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Authorization")
	http.ServeContent(httpstream.NewRollingDeadlineWriter(w), r, fspath.Display(filepath.Base(entry.Path)), entry.ModTime, f)
}

func isActiveWebContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch strings.ToLower(mt) {
	case "text/html", "application/xhtml+xml", "image/svg+xml", "text/xml", "application/xml",
		"application/javascript", "text/javascript", "text/css":
		return true
	default:
		return false
	}
}

// serveFileDownload serves the /download variant through Silo's native direct
// download, as jellycompat's /Items/{id}/Download does, so it follows the same
// rules (see Downloads) and answers 403 when they refuse. The direct download
// sets Content-Disposition: attachment and an audio Content-Type.
func (h *Handler) serveFileDownload(w http.ResponseWriter, r *http.Request, a ctxAuth, fileID int, access catalog.AccessFilter) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl)
	userID, err := strconv.Atoi(a.UserID)
	if h.downloads == nil || err != nil {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	ctx := downloads.WithServeAuthorized(downloads.WithoutTransferLimits(r.Context()), func(target downloads.FileTarget) {
		// §4.2b: a download has a user but no stable playback session, so it
		// is a Transfer.
		attachABSTransfer(r.Context(), a.UserID, a.ProfileID, target.MediaFileID)
	})
	// Keep the validator this route sent before it applied the download
	// rules, so a client resuming with If-Range still matches.
	ctx = downloads.WithServeEntityTag(ctx, playback.DirectPlayEntityTag)
	// Keep each track's own file name, as this route did before: the ABS item
	// JSON already shows every caller its file names, and a title-based name
	// would save every track of a multi-file book under the same name.
	ctx = downloads.WithFileNamesVisible(ctx)
	err = h.downloads.ServeDirect(ctx, httpstream.NewRollingDeadlineWriter(w), r, userID, fileID, "", access)
	switch {
	case err == nil, errors.Is(err, downloads.ErrResponseCommitted):
		// Served, or failed after the body started: an error body now would
		// be appended to the file.
	case downloadRefused(err):
		writeABSStatus(w, http.StatusForbidden)
	case errors.Is(err, catalog.ErrItemNotFound):
		writeABSStatus(w, http.StatusNotFound)
	default:
		slog.ErrorContext(r.Context(), "abs download failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSStatus(w, http.StatusInternalServerError)
	}
}

// checkDownload returns nil when userID may download now. Without a download
// service it refuses, as downloads.ErrFeatureDisabled.
func (h *Handler) checkDownload(ctx context.Context, userID string) error {
	if h.downloads == nil {
		return downloads.ErrFeatureDisabled
	}
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return downloads.ErrDownloadNotAllowed
	}
	return h.downloads.CheckDownloadAllowed(ctx, uid)
}

// mayDownload reports the account's download permission for the ABS user
// object. A failed check reports false.
func (h *Handler) mayDownload(ctx context.Context, userID string) bool {
	err := h.checkDownload(ctx, userID)
	if err != nil && !downloadRefused(err) {
		slog.WarnContext(ctx, "abs download permission check failed", "component", "audiobooks", "err", err, "user", userID)
	}
	return err == nil
}

// downloadRefused reports whether err is a download-rule refusal rather than a
// failure to check.
func downloadRefused(err error) bool {
	return errors.Is(err, downloads.ErrFeatureDisabled) ||
		errors.Is(err, downloads.ErrDownloadNotAllowed) ||
		errors.Is(err, downloads.ErrTranscodeDisabled) ||
		errors.Is(err, downloads.ErrQualityUnavailable)
}

// handlePublicTrack serves audio bytes for ONE track of a playback session.
//
// Real ABS Android client (v2.22.0+) builds the streaming URL as
//
//	$serverAddress/public/session/{sessionId}/track/{audioTrack.index}
//
// WITHOUT appending any ?token=. The session ID itself is the capability:
// it's a 128-bit ULID, only known to the client that received it from
// /play, and tied server-side to (userID, contentID). This matches both
// the canonical continuum-plugin handler and booklore-ng's implementation.
//
// See android: PlaybackSession.kt:getContentUri (gte 2.22.0 + DirectPlay branch).
//
// Resolution:
//  1. Look up the session by sid via PlaybackSessionStore.
//  2. Load the ordered media-files list for the session's contentID.
//  3. files[idx-1] is the requested track (silo emits 1-based wireIndex).
//  4. Stream via playback.ServeDirectPlay (handles Range + HEAD).
//
// Mounted OUTSIDE bearerAuth: the client sends no Authorization header on
// this endpoint, and the session ID alone authorises access.
func (h *Handler) handlePublicTrack(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl)
	sid := chi.URLParam(r, "sid")
	idxStr := chi.URLParam(r, "idx")
	if sid == "" || idxStr == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	// As in ABS SessionController.getTrack: an index that is not a number
	// is 400, one that names no track is 404.
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if idx < 1 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if h.deps.PlaybackSessionStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}

	// A reported play's id is no capability: the server serves nothing for
	// a play it only hears about, which also keeps such plays, outside
	// stream limits, from becoming a way around them.
	sess, err := h.deps.PlaybackSessionStore.GetPlaybackSession(r.Context(), sid)
	if err != nil || sess.ReportOnly {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	// ABS serves only open sessions; a closed or stale one is not found.
	if sess.ClosedAt != nil || publicTrackSessionExpired(sess, time.Now()) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if h.beginNativePlaybackTransport(sid) {
		defer h.endNativePlaybackTransport(sid)
	}
	if h.deps.NativeSessions != nil {
		w = httpstream.NotifyDelivery(w, r, func() {
			h.deps.NativeSessions.TouchPlayback(sid, playback.WholeStream)
		})
	}

	access, err := h.sessionPlaybackOwnerAccess(r.Context(), sess)
	if err != nil {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), sess.ContentID, access)
	if err != nil || len(files) == 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if idx > len(files) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	mediaFile := files[idx-1]
	// The session id IS the capability on this route, and it is also the
	// canonical session key. Everything above this point is authorization.
	attachABSSession(r.Context(), sid, sess.UserID, sess.ProfileID, mediaFile.ID, sess.StartedAt)

	ext := strings.ToLower(filepath.Ext(mediaFile.FilePath))
	if ct := audioContentType(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	_ = playback.ServeDirectPlay(w, r, mediaFile.FilePath)
}

func publicTrackSessionExpired(sess ABSPlaybackSession, now time.Time) bool {
	anchor := sess.StartedAt
	if sess.LastSyncAt.After(anchor) {
		anchor = sess.LastSyncAt
	}
	return !anchor.IsZero() && now.After(anchor.Add(publicTrackSessionTTL))
}

// audioContentType is the Content-Type ABS sends for an audio file with the
// given extension (including the dot): its AudioMimeType entry, or for an
// extension without one (WAV), the standard type. Empty for unknown
// extensions, letting ServeDirectPlay fall back to its own MIME detection.
func audioContentType(ext string) string {
	if mt, ok := absAudioMimeTypes[strings.ToUpper(strings.TrimPrefix(ext, "."))]; ok {
		return mt
	}
	if strings.EqualFold(ext, ".wav") {
		return "audio/wav"
	}
	return ""
}

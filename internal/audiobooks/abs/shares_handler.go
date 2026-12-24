package abs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// Media item shares follow Audiobookshelf's ShareController: an
// administrator shares one book under a slug, optionally until a time and
// optionally downloadable, and anyone with /public/share/{slug} can listen.
// The share serves only what the administrator who made it may read today,
// and only while they are an acting administrator; its download route also
// needs them to be allowed to download (Silo's download rules).
//
// Opening the share page starts a listener session named by the
// share_session_id cookie, which the track, cover, download and progress
// routes require. Sessions are stored, so any server answers them.
//
// The slug is a capability an administrator may have chosen to be easy to
// type, so requests that do not carry a session on the slug's share count
// against a per-address attempt limit (shareAttemptPolicy).

const shareSessionCookie = "share_session_id"

// dispositionFilename is the Content-Disposition parameter naming a
// download.
const dispositionFilename = "filename"

// shareAttemptPolicy bounds slug lookups per client address that no
// session on the share vouches for. Opening a share takes one; a listener
// then streams on its session without spending any.
var shareAttemptPolicy = ratelimit.AttemptPolicy{MaxAttempts: 30, Window: 10 * time.Minute}

// shareCreateBody is the body of POST /api/share/mediaitem. Fields are
// untyped because Audiobookshelf checks their JavaScript types itself.
type shareCreateBody struct {
	Slug           any `json:"slug"`
	ExpiresAt      any `json:"expiresAt"`
	MediaItemType  any `json:"mediaItemType"`
	MediaItemID    any `json:"mediaItemId"`
	IsDownloadable any `json:"isDownloadable"`
}

// shareExpiry reads expiresAt as Audiobookshelf does: a non-negative number
// of milliseconds (0 means never), refusing null, a missing value, and
// anything that is not a number.
func shareExpiry(v any) (*time.Time, bool) {
	var ms float64
	switch x := v.(type) {
	case float64:
		ms = x
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil, false
		}
		ms = f
	default:
		return nil, false
	}
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return nil, false
	}
	if ms == 0 {
		return nil, true
	}
	t := time.UnixMilli(int64(ms))
	return &t, true
}

// handleCreateShare — POST /api/share/mediaitem.
func (h *Handler) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if h.deps.ShareStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	var body shareCreateBody
	_ = decodeABSBody(r, &body)
	slug, okSlug := body.Slug.(string)
	mediaType, okType := body.MediaItemType.(string)
	mediaID, okID := body.MediaItemID.(string)
	if !okSlug || strings.TrimSpace(slug) == "" || !okType || !okID {
		writeABSText(w, http.StatusBadRequest, "Missing or invalid required fields")
		return
	}
	expiresAt, okExp := shareExpiry(body.ExpiresAt)
	if !okExp {
		writeABSText(w, http.StatusBadRequest, "Invalid expiration date")
		return
	}
	if mediaType != LibraryMediaType && mediaType != "podcastEpisode" {
		writeABSText(w, http.StatusBadRequest, "Invalid media item type")
		return
	}
	ctx := r.Context()
	existing, err := h.deps.ShareStore.SharesForItems(ctx, []string{mediaID})
	if err != nil {
		h.shareFailure(w, r, "share lookup", err)
		return
	}
	if _, ok := existing[mediaID]; ok {
		writeABSText(w, http.StatusConflict, "Item is already shared")
		return
	}
	if _, err := h.deps.ShareStore.GetShareBySlug(ctx, slug); err == nil {
		writeABSText(w, http.StatusConflict, "Slug is already in use")
		return
	} else if !errors.Is(err, ErrNotFound) {
		h.shareFailure(w, r, "share slug lookup", err)
		return
	}
	// Silo serves no podcasts, so no episode can be shared.
	if mediaType != LibraryMediaType {
		writeABSText(w, http.StatusNotFound, "Media item not found")
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(ctx, mediaID, access)
	if err != nil {
		h.shareFailure(w, r, "share item lookup", err)
		return
	}
	if item == nil {
		writeABSText(w, http.StatusNotFound, "Media item not found")
		return
	}
	downloadable, _ := body.IsDownloadable.(bool)
	now := time.Now()
	share := MediaItemShare{
		ID:             uuid.NewString(),
		Slug:           slug,
		MediaItemID:    mediaID,
		MediaItemType:  mediaType,
		UserID:         a.UserID,
		ProfileID:      a.ProfileID,
		IsDownloadable: downloadable,
		ExpiresAt:      expiresAt,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	switch err := h.deps.ShareStore.CreateShare(ctx, share); {
	case errors.Is(err, ErrItemAlreadyShared):
		writeABSText(w, http.StatusConflict, "Item is already shared")
	case errors.Is(err, ErrSlugInUse):
		writeABSText(w, http.StatusConflict, "Slug is already in use")
	case err != nil:
		h.shareFailure(w, r, "share create", err)
	default:
		writeJSON(w, http.StatusCreated, mediaItemShareToJSON(share))
	}
}

// handleDeleteShare — DELETE /api/share/mediaitem/{id}: 204 when removed.
func (h *Handler) handleDeleteShare(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if h.deps.ShareStore == nil {
		writeABSText(w, http.StatusNotFound, "Media item share not found")
		return
	}
	removed, err := h.deps.ShareStore.DeleteShare(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.shareFailure(w, r, "share delete", err)
		return
	}
	if !removed {
		writeABSText(w, http.StatusNotFound, "Media item share not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// shareFailure logs err and answers Audiobookshelf's 500.
func (h *Handler) shareFailure(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), "abs share request failed", "component", "audiobooks", "step", what, "err", err)
	writeABSText(w, http.StatusInternalServerError, "Internal server error")
}

// itemShares returns the share of each of ids that has one, for an
// administrator's include=share. A failed read is logged and yields none.
func (h *Handler) itemShares(ctx context.Context, ids []string) map[string]MediaItemShare {
	if h.deps.ShareStore == nil || len(ids) == 0 {
		return nil
	}
	shares, err := h.deps.ShareStore.SharesForItems(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "abs share lookup failed", "component", "audiobooks", "err", err)
		return nil
	}
	return shares
}

// itemShareJSON is the mediaItemShare an item carries for include=share:
// the book's share, or nil.
func (h *Handler) itemShareJSON(ctx context.Context, contentID string) *mediaItemShareJSON {
	s, ok := h.itemShares(ctx, []string{contentID})[contentID]
	if !ok {
		return nil
	}
	out := mediaItemShareToJSON(s)
	return &out
}

// ---------------------------------------------------------------------------
// Public share routes
// ---------------------------------------------------------------------------

// reserveShareAttempt counts one slug lookup for the client's address,
// answering 429 and returning false once the address is locked out.
func (h *Handler) reserveShareAttempt(w http.ResponseWriter, r *http.Request) bool {
	retry, ok := h.shareAttempts.Reserve(r.Context(), "abs_share:"+clientIP(r))
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(retry)))
		writeABSText(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
		return false
	}
	return true
}

// shareRequest is a public share request resolved: the share, the owner's
// access, and the caller's session when it is on this share.
type shareRequest struct {
	share   MediaItemShare
	access  catalog.AccessFilter
	session *ShareSession
}

// resolveShare finds the share for slug and the cookie's session on it. A
// session on the slug's share vouches for the request; any other lookup
// counts against the address's attempts. An unknown slug, and a share whose
// owner may no longer serve it, answer 404 "Not Found". On false the
// response is written.
func (h *Handler) resolveShare(w http.ResponseWriter, r *http.Request, slug string) (shareRequest, bool) {
	ctx := r.Context()
	if h.deps.ShareStore == nil {
		writeABSStatus(w, http.StatusNotFound)
		return shareRequest{}, false
	}
	var req shareRequest
	found := false
	if c, err := r.Cookie(shareSessionCookie); err == nil && c.Value != "" {
		sess, err := h.deps.ShareStore.GetShareSession(ctx, c.Value)
		switch {
		case err == nil:
			if share, err := h.deps.ShareStore.GetShare(ctx, sess.ShareID); err == nil && share.Slug == slug {
				req.share, req.session, found = share, &sess, true
			} else if err != nil && !errors.Is(err, ErrNotFound) {
				h.shareFailure(w, r, "share get", err)
				return shareRequest{}, false
			}
		case !errors.Is(err, ErrNotFound):
			h.shareFailure(w, r, "share session get", err)
			return shareRequest{}, false
		}
	}
	if !found {
		if !h.reserveShareAttempt(w, r) {
			return shareRequest{}, false
		}
		share, err := h.deps.ShareStore.GetShareBySlug(ctx, slug)
		if errors.Is(err, ErrNotFound) {
			writeABSStatus(w, http.StatusNotFound)
			return shareRequest{}, false
		}
		if err != nil {
			h.shareFailure(w, r, "share get", err)
			return shareRequest{}, false
		}
		req.share = share
	}
	access, ok, err := h.ownerAccess(ctx, req.share.UserID, req.share.ProfileID)
	if err != nil {
		h.shareFailure(w, r, "share owner access", err)
		return shareRequest{}, false
	}
	if !ok {
		writeABSStatus(w, http.StatusNotFound)
		return shareRequest{}, false
	}
	req.access = access
	return req, true
}

// shareBook loads the shared book as its owner may read it; ok is false
// when they no longer can.
func (h *Handler) shareBook(ctx context.Context, req shareRequest) (feedBook, bool, error) {
	item, err := h.deps.MediaStore.GetAudiobookByID(ctx, req.share.MediaItemID, req.access)
	if err != nil || item == nil {
		return feedBook{}, false, err
	}
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, item.ContentID, req.access)
	if err != nil {
		return feedBook{}, false, err
	}
	book, err := h.feedBookFor(ctx, item, files, req.access)
	if err != nil {
		return feedBook{}, false, err
	}
	return book, true, nil
}

// handlePublicShare — GET /public/share/{slug}: the share with the
// listener's playback session, started (and the cookie set) when the
// listener has none on this share. ?t= sets the start position.
func (h *Handler) handlePublicShare(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	req, ok := h.resolveShare(w, r, slug)
	if !ok {
		return
	}
	ctx := r.Context()
	startTime := 0.0
	if t := r.URL.Query().Get("t"); t != "" {
		if f, err := strconv.ParseFloat(t, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			startTime = max(0, math.Trunc(f))
		}
	}
	book, found, err := h.shareBook(ctx, req)
	if err != nil {
		h.shareFailure(w, r, "share book", err)
		return
	}
	if !found {
		writeABSText(w, http.StatusNotFound, "Media item not found")
		return
	}
	if sess := req.session; sess != nil {
		if startTime > 0 && startTime < sess.Duration {
			sess.CurrentTime = startTime
			if err := h.deps.ShareStore.UpdateShareSessionTime(ctx, sess.ID, startTime); err != nil {
				h.shareFailure(w, r, "share session update", err)
				return
			}
		}
		writeJSON(w, http.StatusOK, h.publicShareJSON(r, req.share, *sess, book))
		return
	}

	duration := book.li.Media.Duration
	if startTime > duration {
		startTime = 0
	}
	sessionID := uuid.NewString()
	now := time.Now()
	sess := ShareSession{
		ID:          sessionID,
		ShareID:     req.share.ID,
		CurrentTime: startTime,
		StartTime:   startTime,
		Duration:    duration,
		IPAddress:   requestClientIP(r),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := h.deps.ShareStore.PutShareSession(ctx, sess); err != nil {
		h.shareFailure(w, r, "share session create", err)
		return
	}
	// Secure follows the request's scheme, as the refresh cookie's does:
	// share links are also opened over plain HTTP on home networks. Scope
	// Path to this share so opening a second share does not clobber the first.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure is set for HTTPS requests
		Name:     shareSessionCookie,
		Value:    sessionID,
		Path:     shareCookiePath(r, req.share.Slug),
		MaxAge:   int((30 * 24 * time.Hour).Seconds()),
		Expires:  now.Add(30 * 24 * time.Hour),
		HttpOnly: true,
		Secure:   refreshCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, h.publicShareJSON(r, req.share, sess, book))
}

func shareRoutePrefix(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/abs/") {
		return "/abs/public/share/"
	}
	return "/public/share/"
}

func shareCookiePath(r *http.Request, slug string) string {
	return shareRoutePrefix(r) + url.PathEscape(slug)
}

// shareDeviceJSON is the device of a share listener's session.
type shareDeviceJSON struct {
	ID            string `json:"id"`
	DeviceID      string `json:"deviceId"`
	IPAddress     string `json:"ipAddress"`
	ClientVersion string `json:"clientVersion"`
	ClientName    string `json:"clientName"`
}

// shareTrackJSON is one track of a share session (ShareController's
// publicTracks): the file streamed from the share's track route.
type shareTrackJSON struct {
	Index       int          `json:"index"`
	StartOffset float64      `json:"startOffset"`
	Duration    float64      `json:"duration"`
	Title       string       `json:"title"`
	ContentURL  string       `json:"contentUrl"`
	MimeType    string       `json:"mimeType"`
	Codec       *string      `json:"codec"`
	Metadata    FileMetadata `json:"metadata"`
}

// publicShareJSON is the share as ShareManager.findBySlug lists it, with the
// listener's PlaybackSession.toJSONForClient: no user, the share's tracks,
// and no library item.
func (h *Handler) publicShareJSON(r *http.Request, share MediaItemShare, sess ShareSession, book feedBook) map[string]any {
	media := book.li.Media
	device, _ := json.Marshal(shareDeviceJSON{
		ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte(sess.ID)).String(),
		DeviceID:      sess.ID,
		IPAddress:     sess.IPAddress,
		ClientVersion: ServerVersion,
		ClientName:    "Abs Web Share",
	})
	playback := toWireMap(sessionJSON(ABSPlaybackSession{
		ID:                     sess.ID,
		ContentID:              book.item.ContentID,
		LibraryID:              book.li.LibraryID,
		DurationSeconds:        sess.Duration,
		StartTimeSeconds:       sess.StartTime,
		CurrentPositionSeconds: sess.CurrentTime,
		StartedAt:              sess.CreatedAt,
		LastSyncAt:             sess.UpdatedAt,
		PlayMethod:             PlayMethodDirectPlay,
		MediaPlayer:            "web-share",
		DeviceInfo:             device,
	}, book.item, ""))
	trackBase := shareRoutePrefix(r) + url.PathEscape(share.Slug) + "/track/"
	tracks := make([]shareTrackJSON, 0, len(media.Tracks))
	for _, t := range media.Tracks {
		tracks = append(tracks, shareTrackJSON{
			Index:       t.Index,
			StartOffset: t.StartOffset,
			Duration:    t.Duration,
			Title:       t.Metadata.Filename,
			ContentURL:  trackBase + strconv.Itoa(t.Index),
			MimeType:    t.MimeType,
			Codec:       t.Codec,
			Metadata:    t.Metadata,
		})
	}
	playback["userId"] = nil
	playback["chapters"] = media.Chapters
	playback["coverPath"] = media.CoverPath
	playback["audioTracks"] = tracks
	playback["libraryItem"] = nil
	playback["coverAspectRatio"] = 1

	out := toWireMap(mediaItemShareToJSON(share))
	out["playbackSession"] = playback
	return out
}

// openShareSessionJSON renders one active public share listener session for
// GET /api/sessions/open.
func openShareSessionJSON(ss OpenShareSession, item *models.MediaItem, baseURL string) map[string]any {
	device, _ := json.Marshal(shareDeviceJSON{
		ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte(ss.Session.ID)).String(),
		DeviceID:      ss.Session.ID,
		IPAddress:     ss.Session.IPAddress,
		ClientVersion: ServerVersion,
		ClientName:    "Abs Web Share",
	})
	out := toWireMap(sessionJSON(ABSPlaybackSession{
		ID:                     ss.Session.ID,
		ContentID:              ss.Share.MediaItemID,
		DurationSeconds:        ss.Session.Duration,
		StartTimeSeconds:       ss.Session.StartTime,
		CurrentPositionSeconds: ss.Session.CurrentTime,
		StartedAt:              ss.Session.CreatedAt,
		LastSyncAt:             ss.Session.UpdatedAt,
		PlayMethod:             PlayMethodDirectPlay,
		MediaPlayer:            "web-share",
		DeviceInfo:             device,
	}, item, baseURL))
	out["userId"] = nil
	out["mediaItemShareId"] = ss.Share.ID
	out["shareSessionId"] = ss.Session.ID
	return out
}

// shareSessionRequest resolves a track, cover, download or progress request:
// the cookie must name a session, else 404 "Share session not set", as in
// Audiobookshelf, before the slug is looked up.
func (h *Handler) shareSessionRequest(w http.ResponseWriter, r *http.Request) (shareRequest, bool) {
	if c, err := r.Cookie(shareSessionCookie); err != nil || c.Value == "" {
		writeABSText(w, http.StatusNotFound, "Share session not set")
		return shareRequest{}, false
	}
	return h.resolveShare(w, r, chi.URLParam(r, "slug"))
}

// requireShareSession answers 404 "Share session not found" unless the
// cookie's session is on the share.
func requireShareSession(w http.ResponseWriter, req shareRequest) bool {
	if req.session == nil {
		writeABSText(w, http.StatusNotFound, "Share session not found")
		return false
	}
	return true
}

// handlePublicShareTrack — GET /public/share/{slug}/track/{index}.
func (h *Handler) handlePublicShareTrack(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Cookie")
	req, ok := h.shareSessionRequest(w, r)
	if !ok || !requireShareSession(w, req) {
		return
	}
	book, found, err := h.shareBook(r.Context(), req)
	if err != nil {
		h.shareFailure(w, r, "share book", err)
		return
	}
	index, err := strconv.Atoi(chi.URLParam(r, "index"))
	if !found || err != nil || index < 1 || index > len(book.files) {
		writeABSText(w, http.StatusNotFound, "Track not found")
		return
	}
	file := book.files[index-1]
	attachABSTransfer(r.Context(), req.share.UserID, req.share.ProfileID, file.ID)
	if ct := audioContentType(filepath.Ext(file.FilePath)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	_ = playback.ServeDirectPlay(w, r, file.FilePath)
}

// handlePublicShareCover — GET /public/share/{slug}/cover.
func (h *Handler) handlePublicShareCover(w http.ResponseWriter, r *http.Request) {
	req, ok := h.shareSessionRequest(w, r)
	if !ok || !requireShareSession(w, req) {
		return
	}
	book, found, err := h.shareBook(r.Context(), req)
	if err != nil {
		h.shareFailure(w, r, "share book", err)
		return
	}
	if !found || book.item.PosterPath == "" {
		writeABSText(w, http.StatusNotFound, "Cover image not found")
		return
	}
	h.redirectToCover(w, r, book.item.PosterPath)
}

// handlePublicShareDownload — GET /public/share/{slug}/download: the book as
// its file or a zip of its folder, when the share allows downloads and its
// owner may download under Silo's rules.
func (h *Handler) handlePublicShareDownload(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Cookie")
	req, ok := h.shareSessionRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !req.share.IsDownloadable {
		writeABSText(w, http.StatusForbidden, "Download is not allowed for this item")
		return
	}
	if err := h.checkDownload(ctx, req.share.UserID); err != nil {
		if !downloadRefused(err) {
			slog.WarnContext(ctx, "abs share download: permission check failed", "component", "audiobooks", "err", err)
		}
		writeABSText(w, http.StatusForbidden, "Download is not allowed for this item")
		return
	}
	if !requireShareSession(w, req) {
		return
	}
	book, found, err := h.shareBook(ctx, req)
	if err != nil {
		h.shareFailure(w, r, "share book", err)
		return
	}
	if !found || len(book.files) == 0 {
		writeABSText(w, http.StatusNotFound, "Library item not found")
		return
	}
	owner := ctxAuth{UserID: req.share.UserID, ProfileID: req.share.ProfileID}
	root := itemRootPath(book.files)
	if len(book.files) == 1 && book.files[0].FilePath == root {
		h.serveFileDownload(w, r, owner, book.files[0].ID, req.access)
		return
	}
	listing, err := h.bookFolders(ctx, req.access)(root, book.files)
	if errors.Is(err, errItemFolderTooLarge) {
		writeABSStatus(w, http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil || len(listing) == 0 {
		writeABSText(w, http.StatusNotFound, "Library item not found")
		return
	}
	attachABSTransfer(ctx, owner.UserID, owner.ProfileID, book.files[0].ID)
	title := strings.TrimSpace(book.item.Title)
	if title == "" {
		title = fspath.Display(filepath.Base(root))
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{dispositionFilename: title + ".zip"}))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if err := writeItemZip(httpstream.NewRollingDeadlineWriter(w), root, listing); err != nil {
		slog.WarnContext(ctx, "abs share download cut short", "component", "audiobooks", "share", req.share.ID, "err", err)
	}
}

// handlePublicShareProgress — PATCH /public/share/{slug}/progress: records
// the listener's position, 204.
func (h *Handler) handlePublicShareProgress(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(shareSessionCookie); err != nil || c.Value == "" {
		writeABSText(w, http.StatusNotFound, "Share session not set")
		return
	}
	var body struct {
		CurrentTime any `json:"currentTime"`
	}
	_ = decodeABSBody(r, &body)
	current, ok := body.CurrentTime.(float64)
	if !ok || math.IsNaN(current) || math.IsInf(current, 0) || current < 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid current time")
		return
	}
	req, ok := h.resolveShare(w, r, chi.URLParam(r, "slug"))
	if !ok || !requireShareSession(w, req) {
		return
	}
	if err := h.deps.ShareStore.UpdateShareSessionTime(r.Context(), req.session.ID, min(current, req.session.Duration)); err != nil {
		h.shareFailure(w, r, "share session update", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// isActingAdmin reports whether the caller is an acting administrator, for
// includes only administrators get. A failed check is logged and reports
// false.
func (h *Handler) isActingAdmin(ctx context.Context, a ctxAuth) bool {
	ok, err := h.absActingAdmin(ctx, a)
	if err != nil {
		slog.WarnContext(ctx, "abs admin check failed", "component", "audiobooks", "user", a.UserID, "err", err)
		return false
	}
	return ok
}

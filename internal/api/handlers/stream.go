package handlers

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const (
	subtitleFormatASS  = "ass"
	subtitleFormatSSA  = "ssa"
	subtitleFormatSUP  = "sup"
	subtitleFormatSRT  = "srt"
	subtitleMIMESubRip = "application/x-subrip"
)

// FilePathResolver looks up a media file by its ID.
type FilePathResolver interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
}

// StreamHandler handles HTTP endpoints for streaming media content.
type StreamHandler struct {
	sessionMgr    SessionManagerInterface
	fileResolver  FilePathResolver
	MissingMarker MissingFileMarker
	EventsHub     *evt.Hub
	AdminStore    PlaybackAdminStore
	SessionSyncer PlaybackSessionSyncer
	// TM is the shared transcode/reconstruct manager (same instance as the
	// PlaybackHandler's). It lets a direct/remux stream rebuild its playback
	// Session from the recipe card after a server restart instead of 404-ing.
	// May be nil (tests / minimal setups) — reconstruct is then simply off.
	TM *playback.TranscodeManager
	// JWTSecret verifies the stream token carried on the serve URL (?st=), which
	// is the reconstruction descriptor for direct/remux after a restart. Empty
	// disables token-based reconstruct (tests / minimal setups).
	JWTSecret string
	// StreamTokens verifies the token in both formats; nil verifies the
	// shared-secret one under JWTSecret.
	StreamTokens *auth.StreamTokens
	// StreamDeny is the shared session-deny marker (same instance as the
	// PlaybackHandler's). A denied session is answered 410 and never
	// reconstructed. Nil-safe: without Redis nothing is ever denied.
	StreamDeny *playback.StreamDeny
	// OpenStreams is the server's registry of media responses in flight. A
	// direct-play or progressive response registers there, so a deny or a
	// revoked login session ends it mid-write. Nil ends none.
	OpenStreams *playback.OpenStreams
	// PlanStoreV3 is the shared attempt store (same instance as the
	// PlaybackHandler's); an aborted session's attempt row is marked stopped
	// through it. May be nil (tests / minimal setups).
	PlanStoreV3 playback.PlanStoreV3
	// SessionRecipeStore is the PlaybackHandler's store of session recipes
	// (same instance), the only reconstruction source here for a session whose
	// URLs carry no stream token. May be nil.
	SessionRecipeStore sessionRecipeStoreV3
	// FinishOtherEnd is the PlaybackHandler's finisher for a stop an abort
	// here took over (same instance). May be nil; the finish hook then
	// records the stop's history without its provider event.
	FinishOtherEnd func(ctx context.Context, claim nativeEndClaim, sessionID string)
	// TeardownSession is the PlaybackHandler's teardown of what an aborted
	// session still runs, here or on a node (same instance). May be nil
	// (tests); an abort then leaves the session's transcode running.
	TeardownSession func(ctx context.Context, session *playback.Session)
	// PlaybackConfig returns the current playback config; read it through
	// ffmpegPath(). May be nil (tests).
	PlaybackConfig func() config.PlaybackConfig
	// SubtitleCache stores complete embedded subtitle extracts under the transcode
	// dir so repeat selections skip the whole-file ffmpeg demux. May be nil
	// (tests / minimal setups) — extraction then always streams uncached.
	SubtitleCache *playback.SubtitleCache
	SubtitleRepo  subtitles.Repository // optional; enables S3-sourced subtitles
	SubtitleBlobs subtitles.BlobStore  // optional; backs downloaded subtitle reads
	// ExternalTimings finds sidecar timing corrections; nil serves sidecars as
	// they are on disk.
	ExternalTimings subtitles.ExternalTimingLookup
	// PlaySync aligns a subtitle the first time a player is served it, when
	// it was never synced; nil leaves that to a request.
	PlaySync subtitles.PlaySyncer

	liveFilesMu sync.RWMutex
	liveFiles   map[handlerSessionFileKey]handlerSessionFileEntry
}

// subtitlePlayed hands a subtitle a player is being served to PlaySync.
func (h *StreamHandler) subtitlePlayed(r *http.Request, target subtitles.SyncTarget) {
	if h.PlaySync != nil {
		h.PlaySync.SubtitlePlayed(r.Context(), target)
	}
}

// ffmpegPath returns the currently configured ffmpeg binary path.
func (h *StreamHandler) ffmpegPath() string {
	if h.PlaybackConfig != nil {
		return h.PlaybackConfig().FFmpegPath
	}
	return ""
}

// NewStreamHandler creates a new StreamHandler backed by the given session
// manager and file resolver.
func NewStreamHandler(sessionMgr SessionManagerInterface, fileResolver FilePathResolver) *StreamHandler {
	return &StreamHandler{
		sessionMgr:   sessionMgr,
		fileResolver: fileResolver,
		// A bare manager (no recipe store) behaves as "no reconstruct" — plain
		// GetSession + ownership — so HandleStream has a single code path. The
		// router overwrites this with the shared manager to enable reconstruct.
		TM: playback.NewTranscodeManager(),
	}
}

// HandleStream serves the video stream for a playback session.
// For direct play: serves the file with HTTP byte-range support.
// For remux: starts an ffmpeg remux and streams the output.
// For transcode: returns 400 (transcode uses manifest/segment endpoints).
func (h *StreamHandler) HandleStream(w http.ResponseWriter, r *http.Request) {
	userID := apimw.GetUserID(r.Context())
	if userID == 0 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	sessionID := chi.URLParam(r, "session_id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "Session ID is required")
		return
	}
	setPlaybackSessionLogContext(r, sessionID)
	// Before the deny answer, which tells the attempt's owner how it ended,
	// and before the session is looked up or reconstructed from its recipe.
	if !requireGrantedAppOwnStream(w, r, h.PlanStoreV3, sessionID) {
		return
	}

	// Fast path for live sessions in memory: check GetSession once and overlap
	// the Redis deny check with the Postgres media file lookup instead of
	// running them serially or calling GetSession twice.
	var (
		session *playback.Session
		claims  *streamtoken.Claims
		file    *models.MediaFile
		fileErr error
	)
	if rawToken := r.URL.Query().Get(streamTokenParam); rawToken != "" && h.JWTSecret != "" {
		_, claims = h.verifiedStreamCard(rawToken, sessionID)
	}
	if liveSession, getErr := h.sessionMgr.GetSession(sessionID); getErr == nil {
		var ok bool
		session, file, fileErr, ok = h.resolveLiveStreamSession(w, r, liveSession, sessionID, userID)
		if !ok {
			return
		}
	} else {
		var ok bool
		session, claims, file, fileErr, ok = h.resolveReconstructedStreamSession(w, r, sessionID, userID, getErr, claims)
		if !ok {
			return
		}
	}

	if fileErr != nil {
		if isPlaybackFileLookupMissing(fileErr) {
			h.abortPlaybackSession(r.Context(), session)
			writeError(w, http.StatusNotFound, "not_found", "Media file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load media file")
		return
	}
	if file == nil {
		h.abortPlaybackSession(r.Context(), session)
		writeError(w, http.StatusNotFound, "not_found", "Media file not found")
		return
	}
	if session.PlayMethod == playback.PlayDirect {
		if file.MissingSince != nil || sourceOutOfReachV3(r.Context(), file) {
			if err := preflightPlaybackFile(r.Context(), file, h.MissingMarker, h.EventsHub); err != nil {
				if isPlaybackFileMissing(err) {
					h.abortPlaybackSession(r.Context(), session)
				}
				writePlaybackFilePreflightError(w, err)
				return
			}
		}
	} else if err := preflightPlaybackFile(r.Context(), file, h.MissingMarker, h.EventsHub); err != nil {
		if isPlaybackFileMissing(err) {
			h.abortPlaybackSession(r.Context(), session)
		}
		writePlaybackFilePreflightError(w, err)
		return
	}
	attachPlaybackSession(r.Context(), session, claims)
	w = httpstream.NotifyDelivery(w, r, func() {
		h.sessionMgr.TouchPlayback(sessionID, playback.WholeStream)
	})
	// Both branches below can be one response for the rest of the title, which
	// no later entry check reaches.
	revoked, releaseRevoked := h.OpenStreams.Watch(openStreamForRequest(r, sessionID))
	defer releaseRevoked()

	switch session.PlayMethod {
	case playback.PlayDirect:
		if err := h.sessionMgr.BeginTransport(sessionID); err == nil {
			defer func() {
				_ = h.sessionMgr.EndTransport(sessionID)
			}()
		}
		f, openErr := fspath.Open(file.FilePath)
		if openErr != nil {
			if os.IsNotExist(openErr) {
				if preflightErr := preflightPlaybackFile(r.Context(), file, h.MissingMarker, h.EventsHub); preflightErr != nil {
					if isPlaybackFileMissing(preflightErr) {
						h.abortPlaybackSession(r.Context(), session)
					}
					writePlaybackFilePreflightError(w, preflightErr)
					return
				}
				// File returned between Open and preflight; retry once.
				f, openErr = fspath.Open(file.FilePath)
			}
			if openErr != nil {
				if os.IsNotExist(openErr) {
					writeError(w, http.StatusNotFound, "not_found", "Source media file is missing")
				} else {
					writeError(w, http.StatusInternalServerError, "internal_error", "Failed to access source media file")
				}
				h.handleTransportStartFailure(r.Context(), session, file, openErr)
				return
			}
		}
		defer func() { _ = f.Close() }()
		stat, statErr := f.Stat()
		if statErr != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to access source media file")
			h.handleTransportStartFailure(r.Context(), session, file, statErr)
			return
		}
		if err := playback.ServeDirectPlayWithOptions(w, r, file.FilePath, playback.DirectPlayOptions{
			Abort:    revoked,
			File:     f,
			FileInfo: stat,
		}); err != nil {
			h.handleTransportStartFailure(r.Context(), session, file, err)
		}

	case playback.PlayRemux:
		// A refused mid-stream range leaves the session as it is: the client
		// reopens it at its current position. Only the /api/v2 stream route
		// opts in to the refusal.
		if isNativeAPIV2(r.Context()) && playback.RefusesRemuxRange(r) {
			writeError(w, http.StatusConflict, "conflict", playback.RemuxRangeRefusedMessage)
			return
		}
		if setter, ok := h.sessionMgr.(interface {
			SetOutputFormat(string, string, string) error
		}); ok {
			_ = setter.SetOutputFormat(sessionID, playback.OutputContainerFMP4, playback.OutputProtocolHTTP)
		}
		if err := h.sessionMgr.BeginTransport(sessionID); err == nil {
			defer func() {
				_ = h.sessionMgr.EndTransport(sessionID)
			}()
		}
		// A progressive remux runs for the length of the title behind a single
		// response, so a stop decided while it is playing — a copy-safety
		// verdict withdrawing the route, an admin kill — has to reach the
		// stream itself. Nothing else can: the ffmpeg belongs to this request.
		stopped, releaseStopped := h.sessionMgr.WatchTransportStop(sessionID)
		defer releaseStopped()
		// That reaches the replica that stopped the session. A deny another
		// server wrote, or a revoked login, arrives through the registry.
		abort, releaseAbort := playback.FirstClosed(stopped, revoked)
		defer releaseAbort()
		seekSeconds := 0.0
		if seekStr := r.URL.Query().Get("seek"); seekStr != "" {
			if s, err := strconv.ParseFloat(seekStr, 64); err == nil && s >= 0 {
				seekSeconds = s
			}
		}
		// An audio-only source muxes an audio-only fMP4. The v3 plan promises
		// audio/mp4 for it, and a declared-tier client refuses to attach a
		// source buffer whose advertised type its probe rejected — so the
		// response has to keep the same promise the plan made.
		if err := playback.ServeRemuxWithOptions(w, r, file.FilePath, "mp4", seekSeconds, session.TranscodeAudio, session.AudioTrackIndex, file.PrimaryDVProfile(), playback.RemuxServeOptions{
			DVMode:                    session.RemuxDVMode,
			FFmpegPath:                h.ffmpegPath(),
			SourceContainer:           file.Container,
			DropResumeLeadingPictures: session.RemuxResumeLeadingPictureDrop,
			StreamOriginSeconds:       playback.RemuxStreamOrigin(r.URL.Query()),
			ContentType:               playback.RemuxContentType(file.IsAudioOnly()),
			AudioOnly:                 file.IsAudioOnly(),
			SourceAudioChannels:       session.SourceAudioChannels,
			TargetAudioChannels:       session.TargetAudioChannels,
			TargetAudioBitrateKbps:    session.TargetAudioBitrateKbps,
			// For a copied track the planned codec is the source's.
			CopyAudioCodec: session.TargetAudioCodec,
			Abort:          abort,
		}); err != nil {
			h.handleTransportStartFailure(r.Context(), session, file, err)
		}

	case playback.PlayTranscode:
		writeError(w, http.StatusBadRequest, "bad_request",
			"Transcode streams use manifest/segment endpoints")

	default:
		writeError(w, http.StatusInternalServerError, "internal_error",
			"Unknown play method")
	}
}

// openStreamForRequest names what can revoke the media response to r: the
// playback session, and the login session whose access token authenticated
// the request. An API key or a signed stream reference is no login session,
// so a request that carries one binds only the first.
func openStreamForRequest(r *http.Request, sessionID string) playback.OpenStream {
	stream := playback.OpenStream{SessionID: sessionID}
	if claims := apimw.GetClaims(r.Context()); claims != nil && claims.TokenType == auth.TokenTypeAccess && claims.SessionID != "" {
		stream.UserID, stream.LoginSessionID = claims.UserID, claims.SessionID
	}
	return stream
}

// loadSidecarSession resolves the session a subtitle or font request names.
// It reconstructs from the signed stream reference after a restart or on a
// replica that never served the media, and checks account and selected-profile
// ownership before exposing a sidecar.
func (h *StreamHandler) loadSidecarSession(ctx context.Context, reference, sessionID string, userID int) (*playback.Session, *streamtoken.Claims, error) {
	// Before the session is looked up or reconstructed from its recipe.
	if err := grantedAppStreamError(ctx, h.PlanStoreV3, sessionID); err != nil {
		return nil, nil, err
	}
	card, claims := h.verifiedStreamCard(reference, sessionID)
	loadCard := card
	if _, err := h.sessionMgr.GetSession(sessionID); err == nil {
		loadCard = nil
	} else if !errors.Is(err, playback.ErrSessionNotFound) {
		loadCard = nil
	} else if loadCard == nil {
		// A header-authenticated session's sidecar URLs carry no reference either.
		var recipeErr error
		if loadCard, recipeErr = h.storedSessionRecipeV3(ctx, sessionID, userID); recipeErr != nil {
			return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load playback session")
		}
	}
	session, status, _ := h.TM.LoadOrReconstructSessionDetail(ctx, h.sessionMgr.GetSession, sessionID, userID, loadCard)
	switch status {
	case playback.SessionMissing:
		return nil, nil, apiError(http.StatusNotFound, playbackSessionNotFoundErrorCode, "Playback session not found")
	case playback.SessionLoadFailed:
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load playback session")
	case playback.SessionForbidden:
		return nil, nil, apiError(http.StatusForbidden, "forbidden", "Session belongs to another user")
	case playback.SessionUnauthorized:
		return nil, nil, apiError(http.StatusUnauthorized, "unauthorized", "Authentication required")
	}
	if session == nil {
		return nil, nil, apiError(http.StatusNotFound, playbackSessionNotFoundErrorCode, "Playback session not found")
	}
	if profileID := apimw.GetProfileID(ctx); profileID != "" && session.ProfileID != "" && profileID != session.ProfileID {
		return nil, nil, apiError(http.StatusForbidden, "forbidden", "Session belongs to another profile")
	}
	return session, claims, nil
}

// HandleSubtitle extracts a subtitle track from the media file associated with
// a playback session and serves it as WebVTT or raw ASS depending on the
// URL extension (e.g. /subtitles/2.ass or /subtitles/2.vtt).
func (h *StreamHandler) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	userID := apimw.GetUserID(r.Context())
	if userID == 0 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}

	sessionID := chi.URLParam(r, "session_id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "Session ID is required")
		return
	}
	setPlaybackSessionLogContext(r, sessionID)
	// Before the deny answer, which tells the attempt's owner how it ended.
	if !requireGrantedAppOwnStream(w, r, h.PlanStoreV3, sessionID) {
		return
	}
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return
	}

	trackParam := chi.URLParam(r, "track")
	trackIndex, requestedFormat, err := playback.ParseSubtitleTrackParam(trackParam)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid subtitle track index")
		return
	}

	session, claims, err := h.loadSidecarSession(r.Context(), r.URL.Query().Get(streamTokenParam), sessionID, userID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	attachPlaybackSession(r.Context(), session, claims)

	fileID, err := subtitleSourceFileID(r, session)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	file, err := h.fileResolver.GetByID(r.Context(), fileID)
	if err != nil || file == nil {
		writeError(w, http.StatusNotFound, "not_found", "Media file not found")
		return
	}

	trackIndex, err = subtitleRouteIndex(file, trackIndex, r.URL.Query())
	if err != nil {
		if errors.Is(err, errSubtitleIdentityInvalid) {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		} else {
			writeError(w, http.StatusNotFound, "not_found", err.Error())
		}
		return
	}

	// trackIndex is a combined ordinal, resolved through the same three
	// consecutive ranges playback.BuildSubtitleInventoryV3 assigns them from:
	// externals, then embedded container tracks, then downloaded ones. The
	// ranges cover the full track arrays — including bitmap tracks that have no
	// sidecar shape — so an ordinal always names the same track here as it does
	// in the published inventory.
	// Downloaded subtitle URLs additionally bind that ordinal to a stable row
	// identity. The path ordinal remains for compatibility and display, but it
	// must not be re-resolved against a mutable inventory after a seek reanchor.
	if rawID := strings.TrimSpace(r.URL.Query().Get(playback.DownloadedSubtitleIDParamV3)); rawID != "" {
		downloadedID, parseErr := strconv.Atoi(rawID)
		if parseErr != nil || downloadedID <= 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "Invalid downloaded subtitle identity")
			return
		}
		if h.SubtitleRepo == nil || h.SubtitleBlobs == nil {
			writeError(w, http.StatusNotFound, "not_found", "Subtitle track not found")
			return
		}
		downloaded, lookupErr := h.SubtitleRepo.GetDownloadedSubtitle(r.Context(), downloadedID)
		if lookupErr != nil {
			slog.ErrorContext(r.Context(), "get downloaded subtitle failed", "component", "api",
				"file_id", file.ID,
				"downloaded_subtitle_id", downloadedID,
				"error", lookupErr,
			)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load downloaded subtitle")
			return
		}
		if downloaded == nil || downloaded.MediaFileID != file.ID {
			writeError(w, http.StatusNotFound, "not_found", "Subtitle track not found")
			return
		}
		if r.Method == http.MethodHead {
			writeSubtitleRepresentationHead(w, subtitleRepresentationFormat(requestedFormat, servesOriginalSubRip(r, string(downloaded.Format), requestedFormat)))
			return
		}
		h.serveDownloadedSubtitle(w, r, *downloaded, requestedFormat)
		return
	}
	externalCount := len(file.ExternalSubtitles)
	if trackIndex < externalCount {
		sub := file.ExternalSubtitles[trackIndex]
		if !subtitleSidecarFormatSupported(sub.Format, requestedFormat, false) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
				"Requested subtitle extension does not match the selected track")
			return
		}
		if r.Method == http.MethodHead {
			writeSubtitleRepresentationHead(w, subtitleRepresentationFormat(requestedFormat, servesOriginalSubRip(r, sub.Format, requestedFormat)))
			return
		}

		// A sidecar's timing correction can change behind the same URL.
		w.Header().Set("Cache-Control", "private, no-cache")
		if subtitles.SupportsRetime(subtitles.SubtitleFormat(sub.Format)) {
			data, err := playback.LoadExternalSubtitle(r.Context(), h.ExternalTimings, file.ID, sub)
			if err != nil {
				slog.ErrorContext(r.Context(), "load sidecar subtitle failed", "component", "api",
					"file_id", file.ID, "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error",
					"Failed to load external subtitle")
				return
			}
			h.subtitlePlayed(r, subtitles.SyncTarget{MediaFileID: file.ID, ExternalPath: sub.Path})
			h.serveSubtitleData(w, r, sub.Format, data, requestedFormat)
			return
		}

		// Other formats (MicroDVD .sub) cannot be retimed; ffmpeg converts
		// them from the file.
		vttData, err := playback.LoadExternalSubtitleAsVTT(r.Context(), sub, h.ffmpegPath())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error",
				"Failed to load external subtitle")
			return
		}
		serveSubtitleVTT(w, r, vttData)
		return
	}

	embeddedIndex := trackIndex - externalCount

	// Check embedded tracks.
	if embeddedIndex < len(file.SubtitleTracks) {
		track := file.SubtitleTracks[embeddedIndex]
		// PGS is the one bitmap codec we can deliver without burn-in: the
		// track is copied losslessly into a .sup stream and rendered
		// client-side. DVD/DVB bitmap subs still require burn-in.
		if playback.NeedsBurnIn(track.Codec) && !playback.IsPGS(track.Codec) {
			writeError(w, http.StatusBadRequest, "bad_request",
				"Bitmap subtitle tracks cannot be extracted as text")
			return
		}
		if !subtitleSidecarFormatSupported(track.Codec, requestedFormat, true) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
				"Requested subtitle extension does not match the selected track")
			return
		}
		if r.Method == http.MethodHead && requestedFormat != subtitleFormatSUP {
			// Embedded text streams as WebVTT whatever the extension.
			writeSubtitleRepresentationHead(w, subtitleRepresentationFormat(requestedFormat, false))
			return
		}

		// Dedicated streaming extract — ffmpeg seeks to the current
		// playback position and pipes cues to the response as they're
		// demuxed, so the first byte lands within ~1s even on network
		// storage. Works identically for direct-play, remux, and
		// transcode because it doesn't depend on any other ffmpeg.
		h.streamEmbeddedSubtitle(w, r, file, embeddedIndex, requestedFormat)
		return
	}

	// Check downloaded subtitles (from blob storage).
	if h.SubtitleRepo != nil && h.SubtitleBlobs != nil {
		downloaded, err := h.SubtitleRepo.ListDownloadedSubtitles(r.Context(), file.ID)
		if err != nil {
			// A DB failure here must not masquerade as "track not found":
			// surface it as an internal error (with a server-side signal)
			// so the real failure is diagnosable instead of looking like an
			// intermittent 404 to the client.
			slog.ErrorContext(r.Context(), "list downloaded subtitles failed", "component", "api",
				"file_id", file.ID,
				"track", trackIndex,
				"error", err,
			)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to list downloaded subtitles")
			return
		}

		downloadedIndex := embeddedIndex - len(file.SubtitleTracks)
		if downloadedIndex >= 0 && downloadedIndex < len(downloaded) {
			if r.Method == http.MethodHead {
				writeSubtitleRepresentationHead(w, subtitleRepresentationFormat(requestedFormat, servesOriginalSubRip(r, string(downloaded[downloadedIndex].Format), requestedFormat)))
				return
			}
			h.serveDownloadedSubtitle(w, r, downloaded[downloadedIndex], requestedFormat)
			return
		}
	}

	writeError(w, http.StatusNotFound, "not_found", "Subtitle track not found")
}

func (h *StreamHandler) serveDownloadedSubtitle(w http.ResponseWriter, r *http.Request, subtitle subtitles.DownloadedSubtitle, requestedFormat string) {
	if !subtitleSidecarFormatSupported(string(subtitle.Format), requestedFormat, false) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"Requested subtitle extension does not match the selected track")
		return
	}
	data, err := h.SubtitleBlobs.Get(r.Context(), subtitle.S3Key)
	if err != nil {
		writeError(w, http.StatusBadGateway, "s3_error", "Failed to load subtitle from storage")
		return
	}
	// Both routes to a stored subtitle (the pinned ID and the ordinal) are
	// plays; callers answer HEAD requests before this.
	h.subtitlePlayed(r, subtitles.SyncTarget{MediaFileID: subtitle.MediaFileID, StoredID: subtitle.ID})
	// The stored timing correction can change behind the same URL; a player
	// refetching after a sync or reset must not get a cached copy.
	w.Header().Set("Cache-Control", "private, no-cache")
	// Apply the stored timing correction to the original bytes, before any
	// conversion; a per-request timestamp_offset still stacks on top.
	data, err = subtitles.DeliveryBytes(&subtitle, data)
	if err != nil {
		slog.ErrorContext(r.Context(), "apply downloaded subtitle timing failed", "component", "api",
			"downloaded_subtitle_id", subtitle.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to prepare subtitle")
		return
	}
	h.serveSubtitleData(w, r, string(subtitle.Format), data, requestedFormat)
}

// serveSubtitleData answers a subtitle request from text subtitle bytes that
// already carry their timing correction: ASS/SSA raw, and SRT as stored when
// the URL asks for .srt; anything else as WebVTT.
func (h *StreamHandler) serveSubtitleData(w http.ResponseWriter, r *http.Request, format string, data []byte, requestedFormat string) {
	if servesOriginalSubRip(r, format, requestedFormat) {
		serveOriginalSubRip(w, r, data)
		return
	}
	if playback.IsASS(format) && requestedFormat != subtitleFormatVTTV3 {
		playback.ServeSubtitle(w, r, data, subtitleFormatASS)
		return
	}

	// If the subtitle is already VTT, serve directly.
	if subtitles.SubtitleFormat(strings.ToLower(format)) == subtitles.FormatVTT {
		serveSubtitleVTT(w, r, data)
		return
	}

	// Convert other text formats to VTT using the playback conversion pipeline.
	vttData, err := playback.ConvertToVTTWithFFmpeg(r.Context(), data, format, h.ffmpegPath())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "convert_error", "Failed to convert subtitle")
		return
	}
	serveSubtitleVTT(w, r, vttData)
}

// subtitleSidecarFormatSupported keeps bitmap and styled-text requests within
// the representations the server can produce. Plain text tracks preserve the
// v1 endpoint's permissive extension behavior and are always returned as VTT;
// ASS/SSA may also be served losslessly, and only an embedded PGS track has a
// binary .sup representation.
func subtitleSidecarFormatSupported(codec, requestedFormat string, embeddedPGS bool) bool {
	requestedFormat = strings.ToLower(strings.TrimSpace(requestedFormat))
	if requestedFormat == "" {
		return true
	}
	if playback.IsPGS(codec) {
		return embeddedPGS && requestedFormat == subtitleFormatSUP
	}
	if playback.NeedsBurnIn(codec) {
		return false
	}
	if playback.IsASS(codec) {
		return requestedFormat == subtitleFormatASS || requestedFormat == subtitleFormatSSA || requestedFormat == "vtt"
	}
	return true
}

// servesOriginalSubRip reports whether a sidecar request is answered with the
// original SRT bytes: only a SubRip track requested as .srt with original=1,
// which is the URL subrip_sidecar_v1 publishes. Every other request for a
// SubRip track keeps the WebVTT response.
func servesOriginalSubRip(r *http.Request, codec, requestedFormat string) bool {
	return playback.IsSubRip(codec) &&
		strings.EqualFold(strings.TrimSpace(requestedFormat), subtitleFormatSRT) &&
		r.URL.Query().Get(playback.SubtitleOriginalParamV3) == "1"
}

// serveSubtitleVTT writes a sidecar or downloaded subtitle as WebVTT. Files
// written for left-to-right players get their right-to-left lines marked so
// the punctuation lands where the author put it.
func serveSubtitleVTT(w http.ResponseWriter, r *http.Request, data []byte) {
	playback.ServeSubtitle(w, r, subtitles.MarkLTRAuthoredLines(data), "vtt")
}

// serveOriginalSubRip writes stored SRT bytes as they are. SRT declares no
// encoding, so the response claims UTF-8 only when the bytes are valid UTF-8;
// a legacy-encoded file is labeled without a charset rather than mislabeled.
func serveOriginalSubRip(w http.ResponseWriter, r *http.Request, data []byte) {
	contentType := subtitleMIMESubRip
	if utf8.Valid(data) {
		contentType += "; charset=utf-8"
	}
	playback.ServeSubtitleBytes(w, r, contentType, data)
}

// subtitleRepresentationFormat names the representation a GET would serve, so
// a HEAD reports the same content type: a .srt request that is not answered
// with the original SRT is answered with WebVTT.
func subtitleRepresentationFormat(requestedFormat string, servesOriginalSRT bool) string {
	if strings.EqualFold(strings.TrimSpace(requestedFormat), subtitleFormatSRT) && !servesOriginalSRT {
		return "vtt"
	}
	return requestedFormat
}

func writeSubtitleRepresentationHead(w http.ResponseWriter, requestedFormat string) {
	switch strings.ToLower(strings.TrimSpace(requestedFormat)) {
	case subtitleFormatASS, subtitleFormatSSA:
		w.Header().Set("Content-Type", "text/x-ssa; charset=utf-8")
	case subtitleFormatSRT:
		// HEAD does not read the stored bytes, so it cannot vouch for UTF-8.
		w.Header().Set("Content-Type", subtitleMIMESubRip)
	case subtitleFormatSUP:
		w.Header().Set("Content-Type", "application/octet-stream")
	default:
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
}

// subtitleSourceFileID pins a subtitle URL to the file whose track list was
// used to create it. A quality/seek restart may change session.MediaFileID to
// an alternate version; interpreting the old combined track index against the
// alternate file can silently serve a different language. Only the session's
// requested or current effective file may be named by the authenticated URL.
func subtitleSourceFileID(r *http.Request, session *playback.Session) (int, error) {
	return subtitleSourceFile(r.URL.Query().Get("file_id"), session)
}

func subtitleSourceFile(raw string, session *playback.Session) (int, error) {
	if session == nil {
		return 0, errors.New("playback session is required")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return session.MediaFileID, nil
	}
	fileID, err := strconv.Atoi(raw)
	if err != nil || fileID <= 0 {
		return 0, errors.New("invalid subtitle source file")
	}
	if fileID != session.MediaFileID && fileID != session.RequestedMediaFileID {
		return 0, errors.New("subtitle source file does not belong to playback session")
	}
	return fileID, nil
}

// SubtitleFontRequest identifies the session and frozen subtitle inventory
// selection. Query preserves repeated identity parameters so validation cannot
// silently choose one of conflicting stream pins.
type SubtitleFontRequest struct {
	SessionID string
	Track     string
	Query     url.Values
}

// SubtitleFonts loads a bounded bundle of embedded ASS/SSA fonts. Both API
// transports use this operation so reconstruction, deny markers and source-file
// admission stay identical without invoking another transport's HTTP handler.
func (h *StreamHandler) SubtitleFonts(ctx context.Context, in SubtitleFontRequest) ([]playback.SubtitleFontBundleItem, error) {
	userID := apimw.GetUserID(ctx)
	if userID == 0 {
		return nil, apiError(http.StatusUnauthorized, "unauthorized", "Authentication required")
	}
	if in.SessionID == "" {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Session ID is required")
	}
	if lc := activitylog.GetPlaybackLogContext(ctx); lc != nil {
		lc.PlaybackSessionID = in.SessionID
	}
	// Before the deny answer, which tells the attempt's owner how it ended.
	if err := grantedAppStreamError(ctx, h.PlanStoreV3, in.SessionID); err != nil {
		return nil, err
	}
	if h.StreamDeny.Denied(ctx, in.SessionID) {
		return nil, deniedPlaybackSessionError(ctx, h.PlanStoreV3, in.SessionID)
	}
	session, claims, err := h.loadSidecarSession(ctx, in.Query.Get(streamTokenParam), in.SessionID, userID)
	if err != nil {
		return nil, err
	}
	attachPlaybackSession(ctx, session, claims)

	fileID, err := subtitleSourceFile(in.Query.Get("file_id"), session)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, "bad_request", err.Error())
	}
	file, err := h.fileResolver.GetByID(ctx, fileID)
	if err != nil || file == nil {
		return nil, apiError(http.StatusNotFound, "not_found", "Media file not found")
	}
	// As for a subtitle, a missing file fails this request and not the play:
	// the file may be back in a moment or be a version the session is not
	// playing, and a running transcode can still have it open.
	if err := preflightPlaybackFile(ctx, file, h.MissingMarker, h.EventsHub); err != nil {
		if isPlaybackFileMissing(err) {
			return nil, apiError(http.StatusNotFound, "not_found", playbackFileMissingMessage(err))
		}
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access source media file")
	}

	trackIndex, _, err := playback.ParseSubtitleTrackParam(in.Track)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Invalid subtitle track index")
	}
	trackIndex, err = subtitleRouteIndex(file, trackIndex, in.Query)
	if err != nil {
		if errors.Is(err, errSubtitleIdentityInvalid) {
			return nil, apiError(http.StatusBadRequest, "bad_request", err.Error())
		}
		return nil, apiError(http.StatusNotFound, "not_found", err.Error())
	}

	embeddedIndex := trackIndex - len(file.ExternalSubtitles)
	if embeddedIndex < 0 || embeddedIndex >= len(file.SubtitleTracks) {
		return nil, apiError(http.StatusNotFound, "not_found", "Embedded subtitle track not found")
	}
	if !playback.IsASS(file.SubtitleTracks[embeddedIndex].Codec) {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Subtitle font bundles are only available for ASS/SSA tracks")
	}
	fonts, err := playback.ExtractAttachedSubtitleFonts(ctx, file.FilePath, h.ffmpegPath(), embeddedIndex, h.SubtitleCache)
	if err != nil {
		slog.WarnContext(ctx, "subtitle font extraction failed", "component", "api",
			"file_id", file.ID, "track", trackIndex, "error", err)
		return nil, apiError(http.StatusInternalServerError, "font_extract_failed", "Failed to extract subtitle fonts")
	}
	return playback.EncodeSubtitleFontBundle(fonts), nil
}

func (h *StreamHandler) syncSessionsNow(ctx context.Context, reason string) {
	if h == nil || h.SessionSyncer == nil {
		return
	}
	if err := h.SessionSyncer.SyncNow(ctx); err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "failed to sync sessions", "component", "api", "reason", reason, "error", err)
	}
}

func (h *StreamHandler) finalizeSessionAbort(ctx context.Context, session *playback.Session, syncNow bool, syncReason string) {
	if h == nil || session == nil || session.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if h.AdminStore != nil {
		if err := h.AdminStore.DeleteSession(ctx, session.ID); err != nil {
			slog.ErrorContext(ctx, "failed to delete synced session", "component", "api", "session", session.ID, "error", err)
		}
	}
	if syncNow {
		h.syncSessionsNow(ctx, syncReason)
	}
}

func (h *StreamHandler) abortPlaybackSession(ctx context.Context, session *playback.Session) {
	if h == nil || session == nil || session.ID == "" {
		return
	}
	// session is from the start of the request. A replan holds the lifecycle
	// lock until it has moved the play to its new transcode, so wait for one
	// and reload: that transcode is the one to tear down.
	unlock := func() {}
	if h.TM != nil {
		unlock = h.TM.LockSessionLifecycle(session.ID)
	}
	live, err := h.sessionMgr.GetSession(session.ID)
	if err != nil || live.MediaFileID != session.MediaFileID {
		// Already ended, or moved to a file other than the missing one.
		unlock()
		return
	}
	session = live
	err = h.sessionMgr.StopSession(session.ID)
	unlock()
	if err != nil {
		return
	}
	h.evictCachedLiveSessionFile(session.ID)
	// The play ends even if its client hangs up: a teardown without a recorded
	// end would leave other servers an attempt whose transcode is gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pausedTimeoutTeardownTimeout)
	defer cancel()
	claim := claimNativeEnd(ctx, h.PlanStoreV3, h.StreamDeny, session.ID, abortStopID(session.ID))
	// StopSession removed the only record of the session's transcode that a
	// later stop or expiry would close it from. This runs after the end is
	// recorded, because stopping a node can take seconds.
	if h.TeardownSession != nil {
		defer h.TeardownSession(ctx, session)
	}
	h.finalizeSessionAbort(ctx, session, true, "stream_abort")
	// An earlier stop that won the row and never finished is finished as
	// that stop by the playback handler, which has its writers.
	if claim.owned && !claim.ownEnd(abortStopID(session.ID)) && h.FinishOtherEnd != nil {
		h.FinishOtherEnd(withEndWatch(ctx, session), claim, session.ID)
		deleteSessionRecipeV3(ctx, h.SessionRecipeStore, session.ID)
		return
	}
	// The playback handler's finish hook writes the play's history, as it
	// does for every other end, unless another stop already owns it.
	if finisher, ok := h.sessionMgr.(detachedFinisher); ok && claim.owned {
		snapshot := *session
		claim.applyAccepted(&snapshot)
		finisher.FinishDetached(playback.WithEndReason(ctx, string(claim.reason(session.ID, PlaybackEndAborted))), snapshot)
		claim.finish(ctx, session.ID, "")
	}
	deleteSessionRecipeV3(ctx, h.SessionRecipeStore, session.ID)
}

func (h *StreamHandler) handleTransportStartFailure(ctx context.Context, session *playback.Session, file *models.MediaFile, err error) {
	if ctx == nil || session == nil || err == nil {
		return
	}
	// A request that already ended cannot stat the file; keep the transport's
	// own error for the log instead of the preflight's context error.
	if preflightErr := preflightPlaybackFile(ctx, file, h.MissingMarker, h.EventsHub); preflightErr != nil && ctx.Err() == nil {
		err = preflightErr
	}
	if isPlaybackFileMissing(err) || errors.Is(err, os.ErrNotExist) {
		h.abortPlaybackSession(ctx, session)
		return
	}
	slog.WarnContext(ctx, "stream transport startup failed", "component", "api",
		"session", session.ID,
		"file_id", session.MediaFileID,
		"error", err,
		"playback_session_id", session.ID,
	)
}

// streamEmbeddedSubtitle serves a single embedded track, optionally windowed
// by explicit client parameters: from the subtitle cache, a kept copy, or
// the container's index when it can, else from a dedicated ffmpeg demux of
// the source that pipes its stdout to w (SubtitleCache.ServeExtract).
// Because none of these depends on the video pipeline, it works the same for
// direct play, remux, and transcode.
func (h *StreamHandler) streamEmbeddedSubtitle(w http.ResponseWriter, r *http.Request, file *models.MediaFile, embeddedIndex int, requestedFormat ...string) {
	track := file.SubtitleTracks[embeddedIndex]
	outFormat := "vtt"
	switch {
	case playback.IsASS(track.Codec):
		outFormat = subtitleFormatASS
	case playback.IsPGS(track.Codec):
		outFormat = subtitleFormatSUP
	}

	// A subtitle URL describes the complete track unless the caller supplies
	// an explicit window. Native players fetch once and must retain cues beyond
	// ten minutes and before a resumed playback position. ASS stays whole;
	// PGS window consumers opt in with windowed=1.
	var seek, duration float64
	var allowWindow bool
	switch outFormat {
	case "vtt":
		seek = subtitleSeekPosition(r)
		duration = subtitleWindowDuration(r)
	case subtitleFormatSUP:
		allowWindow, seek, duration = playback.PGSWindowRequest(r.URL.Query())
	}
	slog.InfoContext(r.Context(), "subtitle stream requested", "component", "api",
		"file_id", file.ID,
		"embedded_index", embeddedIndex,
		"track_language", track.Language,
		"track_codec", track.Codec,
		"track_probed_index", track.Index,
		"seek_seconds", seek,
		"duration_seconds", duration,
	)

	opts := playback.StreamExtractOpts{
		InputPath:       file.FilePath,
		TrackIndex:      embeddedIndex,
		SourceCodec:     track.Codec,
		SeekSeconds:     seek,
		DurationSeconds: duration,
		AllowWindow:     allowWindow,
		Embedded:        playback.EmbeddedSubtitleRefFor(file, embeddedIndex),
		FFmpegPath:      h.ffmpegPath(),
	}
	if len(requestedFormat) > 0 && requestedFormat[0] == "vtt" {
		// Only text sources can be converted to WebVTT. A bitmap track (PGS
		// reaches here because it is deliverable as .sup; DVD/DVB are rejected
		// upstream) carries no text, so honoring the override would spawn an
		// ffmpeg that always fails after the 200 and headers are committed.
		// Reject before any spawn or header write.
		if playback.NeedsBurnIn(track.Codec) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
				"Bitmap subtitle tracks cannot be converted to WebVTT")
			return
		}
		opts.TargetFormat = "vtt"
	}

	// Only complete successful extracts enter the cache; explicit windows
	// remain streamed. Keep failures distinguishable from a clean subtitle EOF.
	response := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	if err := h.SubtitleCache.ServeExtract(response, r, opts, playback.StreamExtractSubtitle); err != nil {
		playback.LogSubtitleStreamError(r.Context(), err, file.ID, embeddedIndex)
		if r.Context().Err() != nil {
			return
		}
		if response.Status() == 0 && errors.Is(err, playback.ErrSubtitleReadsBusy) {
			writeSubtitleReadsBusy(w)
			return
		}
		if response.Status() == 0 {
			writeError(w, http.StatusInternalServerError, "subtitle_extract_failed", "Failed to extract subtitles")
			return
		}
		// A successful HTTP EOF would make clients accept the partial track.
		panic(http.ErrAbortHandler)
	}
}

// writeSubtitleReadsBusy answers a subtitle the node had no room to read
// (playback.ErrSubtitleReadsBusy) as a retryable 503.
func writeSubtitleReadsBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(playback.SubtitleReadsRetryAfter))
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "The server is busy; try again in a moment")
}

// subtitleSeekPosition uses only the caller's explicit position. Session
// progress must never silently remove cues from a complete subtitle artifact.
func subtitleSeekPosition(r *http.Request) float64 {
	if raw := r.URL.Query().Get("position"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
			return v
		}
	}
	return 0
}

// subtitleWindowDuration bounds extraction only when the client explicitly
// requests a valid duration. Ordinary artifact consumers fetch the whole track.
func subtitleWindowDuration(r *http.Request) float64 {
	const maxDuration = 3600.0
	if raw := r.URL.Query().Get("duration"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && v <= maxDuration {
			return v
		}
	}
	return 0
}

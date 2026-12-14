package handlers

import (
	"errors"
	"net/http"
	"sync"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

func (h *StreamHandler) rejectLiveStreamMismatch(w http.ResponseWriter, r *http.Request, liveSession *playback.Session, sessionID string, userID int) bool {
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return true
	}
	if liveSession.UserID != userID {
		writeError(w, http.StatusForbidden, "forbidden", "Session belongs to another user")
		return true
	}
	if !requireNativeSessionAPIEgressV3(w, liveSession) {
		return true
	}
	return !requireOwningProfile(w, r, liveSession)
}

func (h *StreamHandler) resolveLiveStreamSession(w http.ResponseWriter, r *http.Request, liveSession *playback.Session, sessionID string, userID int) (*playback.Session, *models.MediaFile, error, bool) {
	profileID := apimw.GetProfileID(r.Context())
	profileMismatch := profileID != "" && liveSession.ProfileID != "" && profileID != liveSession.ProfileID
	egressStatus := nativeAPIEgressStatusV3(liveSession.RoutingWorkload, liveSession.RoutingExecution, liveSession.RoutingEgress)
	if (liveSession.UserID != userID || egressStatus != 0 || profileMismatch) &&
		h.rejectLiveStreamMismatch(w, r, liveSession, sessionID, userID) {
		return nil, nil, nil, false
	}
	var (
		denied  bool
		file    *models.MediaFile
		fileErr error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		denied = h.StreamDeny.Denied(r.Context(), sessionID)
	}()
	go func() {
		defer wg.Done()
		if h.fileResolver != nil {
			file, fileErr = h.fileResolver.GetByID(r.Context(), liveSession.MediaFileID)
		}
	}()
	wg.Wait()
	if denied {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return nil, nil, nil, false
	}
	return liveSession, file, fileErr, true
}

func (h *StreamHandler) loadReconstructCardForStream(w http.ResponseWriter, r *http.Request, sessionID string, userID int) (*playback.RecipeCard, *streamtoken.Claims, bool) {
	loadCard, verifiedClaims := verifiedStreamCardFromToken(r.URL.Query().Get(streamTokenParam), sessionID, h.JWTSecret)
	if loadCard == nil {
		var recipeErr error
		loadCard, recipeErr = h.storedSessionRecipeV3(r.Context(), sessionID, userID)
		if recipeErr != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load playback session")
			return nil, verifiedClaims, false
		}
	}
	if !requireNativeRecipeAPIEgressV3(w, loadCard) {
		return nil, verifiedClaims, false
	}
	return loadCard, verifiedClaims, true
}

func (h *StreamHandler) resolveReconstructedStreamSession(w http.ResponseWriter, r *http.Request, sessionID string, userID int, getErr error, claims *streamtoken.Claims) (*playback.Session, *streamtoken.Claims, *models.MediaFile, error, bool) {
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return nil, claims, nil, nil, false
	}
	// Reconstruct from recipe card on a not-found miss (e.g. after restart).
	var loadCard *playback.RecipeCard
	if errors.Is(getErr, playback.ErrSessionNotFound) {
		var ok bool
		loadCard, claims, ok = h.loadReconstructCardForStream(w, r, sessionID, userID)
		if !ok {
			return nil, claims, nil, nil, false
		}
	}
	session, status, _ := h.TM.LoadOrReconstructSessionDetail(r.Context(), h.sessionMgr.GetSession, sessionID, userID, loadCard)
	switch status {
	case playback.SessionMissing:
		writePlaybackSessionNotFound(w)
		return nil, claims, nil, nil, false
	case playback.SessionLoadFailed:
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load playback session")
		return nil, claims, nil, nil, false
	case playback.SessionForbidden:
		writeError(w, http.StatusForbidden, "forbidden", "Session belongs to another user")
		return nil, claims, nil, nil, false
	case playback.SessionUnauthorized:
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return nil, claims, nil, nil, false
	}
	if !requireNativeSessionAPIEgressV3(w, session) {
		return nil, claims, nil, nil, false
	}
	if !requireOwningProfile(w, r, session) {
		return nil, claims, nil, nil, false
	}
	file, fileErr := h.fileResolver.GetByID(r.Context(), session.MediaFileID)
	return session, claims, file, fileErr, true
}

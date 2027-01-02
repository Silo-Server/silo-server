package handlers

import (
	"container/list"
	"errors"
	"net/http"
	"sync"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	maxLiveSessionFileCacheEntries = 4096
	liveSessionFileCacheTTL        = 10 * time.Minute
)

type sharedSessionFileKey struct {
	mgr         *playback.SessionManager
	sessionID   string
	mediaFileID int
}

type liveSessionFileEntry struct {
	key       sharedSessionFileKey
	file      *models.MediaFile
	expiresAt time.Time
}

type sharedSessionFileCache struct {
	mu      sync.Mutex
	order   *list.List
	entries map[sharedSessionFileKey]*list.Element
	bySess  map[sessionMgrSessionKey][]sharedSessionFileKey
}

type sessionMgrSessionKey struct {
	mgr       *playback.SessionManager
	sessionID string
}

var liveSessionFiles = &sharedSessionFileCache{
	order:   list.New(),
	entries: make(map[sharedSessionFileKey]*list.Element),
	bySess:  make(map[sessionMgrSessionKey][]sharedSessionFileKey),
}

func (c *sharedSessionFileCache) get(mgr *playback.SessionManager, sessionID string, mediaFileID int) (*models.MediaFile, bool) {
	if mgr == nil || sessionID == "" || mediaFileID <= 0 {
		return nil, false
	}
	key := sharedSessionFileKey{mgr: mgr, sessionID: sessionID, mediaFileID: mediaFileID}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*liveSessionFileEntry) //nolint:errcheck,forcetypeassert // entries only hold *liveSessionFileEntry
	if time.Now().After(entry.expiresAt) {
		c.removeElemLocked(elem)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return entry.file, true
}

func (c *sharedSessionFileCache) put(mgr *playback.SessionManager, sessionID string, file *models.MediaFile) {
	if mgr == nil || sessionID == "" || file == nil || file.ID <= 0 || file.MissingSince != nil {
		return
	}
	key := sharedSessionFileKey{mgr: mgr, sessionID: sessionID, mediaFileID: file.ID}
	exp := time.Now().Add(liveSessionFileCacheTTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*liveSessionFileEntry) //nolint:errcheck,forcetypeassert // entries only hold *liveSessionFileEntry
		entry.file = file
		entry.expiresAt = exp
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&liveSessionFileEntry{key: key, file: file, expiresAt: exp})
	c.entries[key] = elem
	sessKey := sessionMgrSessionKey{mgr: mgr, sessionID: sessionID}
	c.bySess[sessKey] = append(c.bySess[sessKey], key)
	for c.order.Len() > maxLiveSessionFileCacheEntries {
		c.removeElemLocked(c.order.Back())
	}
}

func (c *sharedSessionFileCache) evictSession(mgr *playback.SessionManager, sessionID string) {
	if mgr == nil || sessionID == "" {
		return
	}
	sessKey := sessionMgrSessionKey{mgr: mgr, sessionID: sessionID}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.bySess[sessKey] {
		if elem, ok := c.entries[key]; ok {
			c.order.Remove(elem)
			delete(c.entries, key)
		}
	}
	delete(c.bySess, sessKey)
}

func (c *sharedSessionFileCache) removeElemLocked(elem *list.Element) {
	if elem == nil {
		return
	}
	entry := elem.Value.(*liveSessionFileEntry) //nolint:errcheck,forcetypeassert // entries only hold *liveSessionFileEntry
	c.order.Remove(elem)
	delete(c.entries, entry.key)
	sessKey := sessionMgrSessionKey{mgr: entry.key.mgr, sessionID: entry.key.sessionID}
	keys := c.bySess[sessKey]
	for i, k := range keys {
		if k == entry.key {
			keys[i] = keys[len(keys)-1]
			keys = keys[:len(keys)-1]
			break
		}
	}
	if len(keys) == 0 {
		delete(c.bySess, sessKey)
	} else {
		c.bySess[sessKey] = keys
	}
}

func primeLiveSessionFile(mgr SessionManagerInterface, sessionID string, file *models.MediaFile) {
	if concrete, ok := mgr.(*playback.SessionManager); ok {
		liveSessionFiles.put(concrete, sessionID, file)
	}
}

func evictLiveSessionFile(mgr SessionManagerInterface, sessionID string) {
	if concrete, ok := mgr.(*playback.SessionManager); ok {
		liveSessionFiles.evictSession(concrete, sessionID)
	}
}

type handlerSessionFileKey struct {
	sessionID   string
	mediaFileID int
}

type handlerSessionFileEntry struct {
	file      *models.MediaFile
	expiresAt time.Time
}

func (h *StreamHandler) cachedLiveSessionFile(sessionID string, mediaFileID int) (*models.MediaFile, bool) {
	if concrete, ok := h.sessionMgr.(*playback.SessionManager); ok {
		if file, hit := liveSessionFiles.get(concrete, sessionID, mediaFileID); hit {
			return file, true
		}
	}
	h.liveFilesMu.RLock()
	entry, hit := h.liveFiles[handlerSessionFileKey{sessionID: sessionID, mediaFileID: mediaFileID}]
	h.liveFilesMu.RUnlock()
	if !hit || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return entry.file, true
}

func (h *StreamHandler) cacheLiveSessionFile(sessionID string, file *models.MediaFile) {
	if file == nil || file.ID <= 0 || file.MissingSince != nil {
		return
	}
	primeLiveSessionFile(h.sessionMgr, sessionID, file)
	h.liveFilesMu.Lock()
	if h.liveFiles == nil {
		h.liveFiles = make(map[handlerSessionFileKey]handlerSessionFileEntry)
	} else if len(h.liveFiles) >= maxLiveSessionFileCacheEntries {
		clear(h.liveFiles)
	}
	h.liveFiles[handlerSessionFileKey{sessionID: sessionID, mediaFileID: file.ID}] = handlerSessionFileEntry{
		file:      file,
		expiresAt: time.Now().Add(liveSessionFileCacheTTL),
	}
	h.liveFilesMu.Unlock()
}

func (h *StreamHandler) evictCachedLiveSessionFile(sessionID string) {
	evictLiveSessionFile(h.sessionMgr, sessionID)
	h.liveFilesMu.Lock()
	for k := range h.liveFiles {
		if k.sessionID == sessionID {
			delete(h.liveFiles, k)
		}
	}
	h.liveFilesMu.Unlock()
}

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
	if cachedFile, ok := h.cachedLiveSessionFile(sessionID, liveSession.MediaFileID); ok {
		if h.StreamDeny.Denied(r.Context(), sessionID) {
			writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
			return nil, nil, nil, false
		}
		return liveSession, cachedFile, nil, true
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
	if fileErr == nil && file != nil && file.MissingSince == nil {
		h.cacheLiveSessionFile(sessionID, file)
	}
	return liveSession, file, fileErr, true
}

func (h *StreamHandler) loadReconstructCardForStream(w http.ResponseWriter, r *http.Request, sessionID string, userID int) (*playback.RecipeCard, *streamtoken.Claims, bool) {
	loadCard, verifiedClaims := h.verifiedStreamCard(r.URL.Query().Get(streamTokenParam), sessionID)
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

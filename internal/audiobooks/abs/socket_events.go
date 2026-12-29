package abs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Socket.IO events, as Audiobookshelf's SocketAuthority sends them.
//
// A handler hands each event to the SocketPublisher, which carries it to
// every API server; each server delivers it to the authenticated sockets it
// holds that the event's audience names (internal/audiobooks/abssocket).
// ABS identifies a user by account, and Silo signs each profile in as its
// own ABS user, so a user's events go to one profile's sockets only.

// Audience kinds of a SocketMessage.
const (
	// SocketToPrincipal is one ABS user: an account's profile
	// (SocketAuthority.clientEmitter).
	SocketToPrincipal = "principal"
	// SocketToAdmins is every acting administrator (adminEmitter).
	SocketToAdmins = "admins"
	// SocketToAll is every authenticated socket (emitter).
	SocketToAll = "all"
	// SocketToLibrary is every user who may open the library (emitter with
	// a checkCanAccessLibrary filter).
	SocketToLibrary = "library"
)

// Socket event names this package publishes.
const (
	socketUserUpdated         = "user_updated"
	socketItemProgressUpdated = "user_item_progress_updated"
	socketSessionClosed       = "user_session_closed"
	socketStreamUpdate        = "user_stream_update"
	socketPlaylistUpdated     = "playlist_updated"
	socketPlaylistRemoved     = "playlist_removed"
	socketRSSFeedOpen         = "rss_feed_open"
	socketRSSFeedClosed       = "rss_feed_closed"
	SocketItemUpdated         = "item_updated"
	SocketItemsAdded          = "items_added"
)

// socketItemsAddedMaxPerScan caps the books one items_added lists.
const socketItemsAddedMaxPerScan = 100

// SocketAudience names the sockets an event goes to.
type SocketAudience struct {
	Kind      string `json:"kind"`
	UserID    string `json:"userId,omitempty"`
	ProfileID string `json:"profileId,omitempty"`
	LibraryID string `json:"libraryId,omitempty"`
}

// SocketMessage is one event for the sockets To names. Data, when set
// without ContentIDs, is the payload every recipient gets. Otherwise the
// delivering server builds the payload for each recipient with
// SocketPayload, so it reflects what that user may see: user_updated (the
// user object), item_updated (ContentIDs[0]), items_added (the books the
// library gained since Since), and rss_feed_open and rss_feed_closed (Data,
// for a user who may read all of ContentIDs).
type SocketMessage struct {
	Event      string          `json:"event"`
	To         SocketAudience  `json:"to"`
	Data       json.RawMessage `json:"data,omitempty"`
	ContentIDs []string        `json:"contentIds,omitempty"`
	Since      *time.Time      `json:"since,omitempty"`
	// Limit caps how many books an items_added message lists.
	Limit int `json:"limit,omitempty"`
}

// SocketPublisher delivers socket events on every API server.
type SocketPublisher interface {
	PublishSocket(ctx context.Context, m SocketMessage)
}

// SocketPrincipal is the ABS user an authenticated socket acts as, resolved
// when it authenticates, as SocketAuthority keeps client.user, and refreshed
// by RecheckSocket.
type SocketPrincipal struct {
	UserID    string
	ProfileID string
	Username  string
	// Admin reports an acting administrator (ABS type root or admin).
	Admin bool
	// AllLibraries is true when the user has unrestricted library access
	// (AccessFilter.AllowedLibraryIDs == nil), so newly created libraries are
	// immediately visible for socket events without waiting for RecheckSocket.
	AllLibraries bool
	// DisabledLibraries holds library IDs explicitly excluded for this user.
	DisabledLibraries []string
	// Libraries are the audiobook libraries the user may open.
	Libraries []string
	// Public is the user's User.toJSONForPublic without a session.
	Public SocketPublicUser
	access catalog.AccessFilter
	// credential is what the socket signed in with, for RecheckSocket.
	credential socketCredential
}

// socketCredential is a socket's sign-in: a Silo API key, or the claims of an
// ABS access token.
type socketCredential struct {
	apiKey string
	auth   ctxAuth
}

// MayOpenLibrary reports whether the user may open the library.
func (p SocketPrincipal) MayOpenLibrary(libraryID string) bool {
	if slices.Contains(p.DisabledLibraries, libraryID) {
		return false
	}
	return p.AllLibraries || slices.Contains(p.Libraries, libraryID)
}

// SocketPublicUser is User.toJSONForPublic: the user as other users' admin
// views list it (user_online, user_offline, user_stream_update, usersOnline).
type SocketPublicUser struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Type      string `json:"type"`
	Session   any    `json:"session"`
	LastSeen  *int64 `json:"lastSeen"`
	CreatedAt int64  `json:"createdAt"`
}

// socketInvalidToken is SocketAuthority's auth_failed message for a token it
// refuses for any reason but expiry.
const socketInvalidToken = "Invalid token"

// SocketAuthError is a refused socket "auth" event. Message is the
// auth_failed message SocketAuthority.authenticateSocket sends.
type SocketAuthError struct{ Message string }

func (e *SocketAuthError) Error() string { return "abs socket auth: " + e.Message }

// AuthenticateSocket checks the token a socket's "auth" event carries, as a
// bearer of the HTTP routes is checked: an ABS access JWT or a Silo API key.
// A refusal is a *SocketAuthError with ABS's message; any other error means
// the check could not run.
func (h *Handler) AuthenticateSocket(ctx context.Context, token string) (SocketPrincipal, error) {
	var cred socketCredential
	var err error
	if isAPIKey(token) {
		cred.apiKey = token
		cred.auth, err = h.socketAPIKeyAuth(ctx, token)
	} else {
		cred.auth, err = h.socketJWTAuth(ctx, token)
	}
	if err != nil {
		return SocketPrincipal{}, err
	}
	return h.socketPrincipal(ctx, cred)
}

// RecheckSocket repeats AuthenticateSocket's checks for a signed-in socket and
// returns its principal as it stands now. A key or token revoked or deleted
// since (a sign-out everywhere, a disabled account) and a profile that no
// longer verifies (its PIN changed) are refused with a *SocketAuthError; a
// role or library change takes effect. An access token's expiry is not
// checked again: Audiobookshelf checks it only when a socket authenticates,
// and its clients keep the socket across token refreshes.
func (h *Handler) RecheckSocket(ctx context.Context, p SocketPrincipal) (SocketPrincipal, error) {
	cred := p.credential
	if cred.apiKey != "" {
		a, err := h.socketAPIKeyAuth(ctx, cred.apiKey)
		if err != nil {
			return SocketPrincipal{}, err
		}
		cred.auth = a
		return h.socketPrincipal(ctx, cred)
	}
	if cred.auth.JTI == "" || h.deps.TokenStore == nil {
		return SocketPrincipal{}, &SocketAuthError{Message: socketInvalidToken}
	}
	row, err := h.deps.TokenStore.GetTokenByJTI(ctx, cred.auth.JTI)
	if errors.Is(err, ErrNotFound) || (err == nil && row.RevokedAt != nil) {
		return SocketPrincipal{}, &SocketAuthError{Message: socketInvalidToken}
	}
	if err != nil {
		return SocketPrincipal{}, err
	}
	if err := h.verifySocketProfile(ctx, cred.auth); err != nil {
		return SocketPrincipal{}, err
	}
	return h.socketPrincipal(ctx, cred)
}

// socketPrincipal resolves the user a socket signed in with cred acts as.
func (h *Handler) socketPrincipal(ctx context.Context, cred socketCredential) (SocketPrincipal, error) {
	a := cred.auth
	access, err := h.accessFilterForAuth(ctx, a)
	if err != nil {
		return SocketPrincipal{}, err
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil {
		return SocketPrincipal{}, err
	}
	acct := h.account(ctx, a, "")
	admin := acct.ActingAdmin
	if admin {
		if admin, err = h.allowedByAdminPolicy(ctx, a); err != nil {
			return SocketPrincipal{}, err
		}
	}
	acct.ActingAdmin = admin
	var disabledLibs []string
	for _, id := range access.DisabledLibraryIDs {
		disabledLibs = append(disabledLibs, strconv.Itoa(id))
	}
	p := SocketPrincipal{
		UserID:            a.UserID,
		ProfileID:         a.ProfileID,
		Username:          acct.Username,
		Admin:             admin,
		AllLibraries:      access.AllowedLibraryIDs == nil,
		DisabledLibraries: disabledLibs,
		Libraries:         make([]string, 0, len(libs)),
		Public:            publicUser(a, acct),
		access:            access,
		credential:        cred,
	}
	for _, lib := range libs {
		p.Libraries = append(p.Libraries, audiobookLibraryID(lib))
	}
	return p, nil
}

// socketAPIKeyAuth authenticates a Silo API key as apiKeyAuth does.
func (h *Handler) socketAPIKeyAuth(ctx context.Context, token string) (ctxAuth, error) {
	if h.deps.APIKeys == nil {
		return ctxAuth{}, &SocketAuthError{Message: "Invalid API key"}
	}
	principal, err := h.deps.APIKeys.AuthenticateAPIKey(ctx, token)
	if errors.Is(err, ErrAPIKeyRefused) {
		return ctxAuth{}, &SocketAuthError{Message: "Invalid API key"}
	}
	if err != nil {
		return ctxAuth{}, err
	}
	return ctxAuth{UserID: principal.UserID, ProfileID: principal.ProfileID}, nil
}

// socketJWTAuth authenticates an ABS access token as bearerAuth does.
func (h *Handler) socketJWTAuth(ctx context.Context, token string) (ctxAuth, error) {
	claims, familyID, err := h.checkAccessJWT(ctx, token)
	if errors.Is(err, errTokenRefused) || errors.Is(err, errAuthNotConfigured) {
		return ctxAuth{}, &SocketAuthError{Message: socketTokenRefusal(err)}
	}
	if err != nil {
		return ctxAuth{}, err
	}
	a := ctxAuth{UserID: claims.UserID, ProfileID: claims.ProfileID, PINRevision: claims.PINRevision, JTI: claims.JTI, FamilyID: familyID}
	if err := h.verifySocketProfile(ctx, a); err != nil {
		return ctxAuth{}, err
	}
	// ABS records the sign-in as the user's lastSeen.
	_ = h.deps.TokenStore.TouchToken(ctx, claims.JTI)
	return a, nil
}

// verifySocketProfile applies the profile check bearerAuth applies on HTTP.
func (h *Handler) verifySocketProfile(ctx context.Context, a ctxAuth) error {
	if h.deps.ProfileVerifier == nil {
		return nil
	}
	err := h.deps.ProfileVerifier.VerifyTokenProfile(ctx, a.UserID, a.ProfileID, a.PINRevision)
	if errors.Is(err, ErrTokenProfileUnverified) {
		return &SocketAuthError{Message: socketInvalidToken}
	}
	return err
}

// socketTokenRefusal is the auth_failed message for a refused JWT: ABS tells
// an expired token apart from any other.
func socketTokenRefusal(err error) string {
	if errors.Is(err, errTokenExpired) {
		return "Token expired"
	}
	return socketInvalidToken
}

// publicUser is User.toJSONForPublic without a session.
func publicUser(a ctxAuth, acct Account) SocketPublicUser {
	u := SocketPublicUser{ID: a.UserID, Username: acct.Username, Type: absUserType(acct)}
	if acct.LastSeen != nil {
		lastSeen := acct.LastSeen.UnixMilli()
		u.LastSeen = &lastSeen
	}
	if !acct.CreatedAt.IsZero() {
		u.CreatedAt = acct.CreatedAt.UnixMilli()
	}
	return u
}

// SocketPayload builds the payload of a message without Data for one
// recipient. ok is false when the recipient gets nothing: the book is not
// one it may see, or the library gained none it may see.
func (h *Handler) SocketPayload(ctx context.Context, p SocketPrincipal, m SocketMessage) (any, bool) {
	a := ctxAuth{UserID: p.UserID, ProfileID: p.ProfileID}
	switch m.Event {
	case socketUserUpdated:
		// A change made outside the ABS API names the book it touched; it
		// concerns ABS clients only when that is a book this user sees.
		if len(m.ContentIDs) > 0 && !h.anyVisibleAudiobook(ctx, p.access, m.ContentIDs) {
			return nil, false
		}
		return h.userObject(ctx, a, p.Username, h.resolveUserScope(ctx, a)), true
	case SocketItemUpdated:
		if len(m.ContentIDs) == 0 {
			return nil, false
		}
		item, ok := h.socketLibraryItem(ctx, p.access, m.ContentIDs[0])
		return item, ok
	case SocketItemsAdded:
		items := h.socketItemsAdded(ctx, p, m)
		return items, len(items) > 0
	case socketRSSFeedOpen, socketRSSFeedClosed:
		// The feed, for a user who may read every book it serves.
		if len(m.Data) == 0 || (!p.Admin && !h.allVisibleAudiobooks(ctx, p.access, m.ContentIDs)) {
			return nil, false
		}
		return m.Data, true
	case eventCollectionAdded, eventCollectionUpdated, eventCollectionRemoved:
		if len(m.Data) == 0 {
			return nil, false
		}
		if p.Admin || len(m.ContentIDs) == 0 || h.allVisibleAudiobooks(ctx, p.access, m.ContentIDs) {
			return m.Data, true
		}
		return h.filterCollectionSocketPayload(ctx, p.access, m.ContentIDs, m.Data)
	}
	return nil, false
}

// filterCollectionSocketPayload narrows a broadcast collection event's books
// list to books visible to access. If the collection has books and none are
// visible to this recipient, ok is false and the event is withheld.
func (h *Handler) filterCollectionSocketPayload(ctx context.Context, access catalog.AccessFilter, contentIDs []string, raw json.RawMessage) (any, bool) {
	visible, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, contentIDs, access)
	if err != nil || len(visible) == 0 {
		return nil, false
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false
	}
	books, ok := payload["books"].([]any)
	if !ok {
		return nil, false
	}
	filtered := make([]any, 0, len(visible))
	for _, entry := range books {
		if m, ok := entry.(map[string]any); ok {
			if id, _ := m["id"].(string); visible[id] != nil {
				filtered = append(filtered, entry)
			}
		}
	}
	if len(filtered) == 0 {
		return nil, false
	}
	payload["books"] = filtered
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(out), true
}

func (h *Handler) anyVisibleAudiobook(ctx context.Context, access catalog.AccessFilter, contentIDs []string) bool {
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, contentIDs, access)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: item lookup failed", "component", "audiobooks", "err", err)
		return false
	}
	return len(items) > 0
}

// socketLibraryItem is LibraryItem.toOldJSONExpanded, the item SocketAuthority
// libraryItemEmitter sends, when the user may see the book.
func (h *Handler) socketLibraryItem(ctx context.Context, access catalog.AccessFilter, contentID string) (LibraryItem, bool) {
	item, err := h.deps.MediaStore.GetAudiobookByID(ctx, contentID, access)
	if err != nil || item == nil {
		return LibraryItem{}, false
	}
	return h.expandedSocketItem(ctx, access, item)
}

func (h *Handler) expandedSocketItem(ctx context.Context, access catalog.AccessFilter, item *models.MediaItem) (LibraryItem, bool) {
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, item.ContentID, access)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: item files unavailable", "component", "audiobooks", "content_id", item.ContentID, "err", err)
		return LibraryItem{}, false
	}
	// Item JSON carries no absolute URL, so it needs no request's base.
	return siloItemToLibraryItemDetail(item, files, h.libraryForFiles(ctx, access, files), "", h.bookFolders(ctx, access)), true
}

// socketItemsAdded lists the books, newest first, the library gained since
// the scan that announced them started, as LibraryScanner's items_added
// lists the items it added.
func (h *Handler) socketItemsAdded(ctx context.Context, p SocketPrincipal, m SocketMessage) []LibraryItem {
	libraryID, err := strconv.ParseInt(m.To.LibraryID, 10, 64)
	if err != nil || m.Since == nil || !p.MayOpenLibrary(m.To.LibraryID) {
		return nil
	}
	limit := min(max(m.Limit, 1), socketItemsAddedMaxPerScan)
	items, _, err := h.deps.MediaStore.ListAudiobooks(ctx, libraryID, limit, 0, p.access, ItemsQuery{Sort: SortAddedAt, Desc: true})
	if err != nil {
		slog.WarnContext(ctx, "abs socket: added items unavailable", "component", "audiobooks", "library_id", libraryID, "err", err)
		return nil
	}
	added := make([]*models.MediaItem, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.AddedAt == nil || item.AddedAt.Before(*m.Since) {
			break
		}
		added = append(added, item)
		ids = append(ids, item.ContentID)
	}
	if len(added) == 0 {
		return []LibraryItem{}
	}
	filesByID, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(ctx, ids, p.access)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: added item files unavailable", "component", "audiobooks", "library_id", libraryID, "err", err)
		return nil
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, p.access)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: libraries unavailable", "component", "audiobooks", "library_id", libraryID, "err", err)
	}
	out := make([]LibraryItem, 0, len(added))
	for _, item := range added {
		files := filesByID[item.ContentID]
		out = append(out, siloItemToLibraryItemDetail(item, files, pickLibrary(libs, files), "", h.bookFolders(ctx, p.access)))
	}
	return out
}

// ---------------------------------------------------------------------------
// Publishing
// ---------------------------------------------------------------------------

// emit publishes payload as event to the audience. It never fails the
// request: the change it reports has already been made.
func (h *Handler) emit(ctx context.Context, to SocketAudience, event string, payload any) {
	if h.deps.Publisher == nil {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: encode event failed", "component", "audiobooks", "event", event, "err", err)
		return
	}
	h.deps.Publisher.PublishSocket(context.WithoutCancel(ctx), SocketMessage{Event: event, To: to, Data: data})
}

func principalAudience(userID, profileID string) SocketAudience {
	return SocketAudience{Kind: SocketToPrincipal, UserID: userID, ProfileID: profileID}
}

// emitUserUpdated sends the user's user object to its sockets, as
// MeController does after any change to the user's progress, bookmarks or
// hidden series. Each server builds the object it sends.
func (h *Handler) emitUserUpdated(ctx context.Context, a ctxAuth) {
	if h.deps.Publisher == nil {
		return
	}
	h.deps.Publisher.PublishSocket(context.WithoutCancel(ctx), SocketMessage{
		Event: socketUserUpdated,
		To:    principalAudience(a.UserID, a.ProfileID),
	})
}

// itemProgressEvent is the user_item_progress_updated payload
// PlaybackSessionManager sends when a play moves the progress.
type itemProgressEvent struct {
	ID                string         `json:"id"`
	SessionID         string         `json:"sessionId"`
	DeviceDescription string         `json:"deviceDescription"`
	Data              map[string]any `json:"data"`
}

// emitItemProgress sends user_item_progress_updated for a progress row a
// play session moved. A nil row sends nothing.
func (h *Handler) emitItemProgress(ctx context.Context, a ctxAuth, row *ProgressRow, sessionID, deviceDescription string) {
	if row == nil {
		return
	}
	h.emit(ctx, principalAudience(a.UserID, a.ProfileID), socketItemProgressUpdated, itemProgressEvent{
		ID:                ProgressID(row.UserID, row.ProfileID, row.ContentID),
		SessionID:         sessionID,
		DeviceDescription: deviceDescription,
		Data:              progressRowToABS(*row),
	})
}

// emitStreamUpdate sends administrators user_stream_update: the user's
// toJSONForPublic with the session it is playing, as PlaybackSessionManager
// does when a session starts and when it closes. session is the session's
// toJSONForClient; ABS sends it without its library item.
func (h *Handler) emitStreamUpdate(ctx context.Context, a ctxAuth, session playbackSessionForClientJSON) {
	if h.deps.Publisher == nil {
		return
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return
	}
	var sessionMap map[string]any
	if err := json.Unmarshal(raw, &sessionMap); err != nil {
		return
	}
	sessionMap["libraryItem"] = nil
	user := publicUser(a, h.account(ctx, a, ""))
	user.Session = sessionMap
	h.emit(ctx, SocketAudience{Kind: SocketToAdmins}, socketStreamUpdate, user)
}

// emitSessionClosed reports a closed play session: user_session_closed goes
// out to the user immediately, followed in order by user_stream_update to
// administrators. Optional track enrichment runs under a short bounded context
// and falls back to the base session payload if unavailable, so admin events
// never reorder or stall session closure.
func (h *Handler) emitSessionClosed(r *http.Request, a ctxAuth, sess ABSPlaybackSession, item *models.MediaItem) {
	if h.deps.Publisher == nil {
		return
	}
	ctx := r.Context()
	h.emit(ctx, principalAudience(a.UserID, a.ProfileID), socketSessionClosed, sess.ID)
	baseURL := h.absBaseURL(r)
	enrichCtx, cancel := h.batchContext(2 * time.Second)
	defer cancel()
	book := item
	if book == nil {
		book, _ = h.visibleAudiobook(enrichCtx, a, sess.ContentID)
	}
	var payload playbackSessionForClientJSON
	if book != nil {
		if access, err := h.accessFilterForAuth(enrichCtx, a); err == nil {
			if files, err := h.deps.MediaStore.GetMediaFiles(enrichCtx, sess.ContentID, access); err == nil {
				payload = h.playbackSessionForClientWithBase(enrichCtx, baseURL, access, sess, book, files)
				h.emitStreamUpdate(enrichCtx, a, payload)
				return
			}
		}
	}
	payload = playbackSessionForClientJSON{playbackSessionJSON: sessionJSON(sess, book, baseURL), AudioTracks: []AudioTrack{}}
	h.emitStreamUpdate(enrichCtx, a, payload)
}

// emitPlaylist sends a playlist event to the playlist's owner, as
// PlaylistController does.
func (h *Handler) emitPlaylist(ctx context.Context, p Playlist, event string, obj any) {
	h.emit(ctx, principalAudience(p.UserID, p.ProfileID), event, obj)
}

// emitRSSFeed sends rss_feed_open or rss_feed_closed, with the minified feed,
// to the users who may open the library of the feed's books, as
// RssFeedManager does, but only to those who may read every one of those
// books (see feedVisibleTo): the message names them and each recipient's
// server checks (SocketPayload). A feed whose entity has no visible book
// sends nothing.
func (h *Handler) emitRSSFeed(ctx context.Context, f RSSFeed, src feedSource, event string) {
	if h.deps.Publisher == nil || len(src.books) == 0 {
		return
	}
	data, _ := json.Marshal(rssFeedMinified(f))
	h.deps.Publisher.PublishSocket(context.WithoutCancel(ctx), SocketMessage{
		Event:      event,
		To:         SocketAudience{Kind: SocketToLibrary, LibraryID: src.books[0].li.LibraryID},
		Data:       data,
		ContentIDs: src.bookIDs(),
	})
}

// emitRSSFeedClosed sends rss_feed_closed for a closed feed. ABS sends
// nothing when the feed's entity is gone.
func (h *Handler) emitRSSFeedClosed(ctx context.Context, a ctxAuth, f RSSFeed) {
	if h.deps.Publisher == nil {
		return
	}
	access, err := h.accessFilterForAuth(ctx, a)
	if err != nil {
		return
	}
	src, found, err := h.loadFeedSource(ctx, f.UserID, f.ProfileID, f.EntityType, f.EntityID, access)
	if err != nil || !found {
		return
	}
	h.emitRSSFeed(ctx, f, src, socketRSSFeedClosed)
}

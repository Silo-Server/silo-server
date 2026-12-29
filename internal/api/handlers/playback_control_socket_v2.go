package handlers

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/wsconn"
)

// Playback control socket, v2 handshake.
//
// The bridge socket (HandleSessionWebSocket) upgrades any authenticated
// account that owns the session and lets a later registration replace the
// lane unconditionally. The v2 handshake is a documented plain-WebSocket path
// admitted by a single-use ticket that binds the original login session,
// profile proof, playback session and installation at mint time and again at
// upgrade:
//
//   - a caller that is not the session's account and profile is refused (403);
//   - the session must exist in this replica's manager. A mint or upgrade that
//     misses there reads the durable playback attempt and rebuilds a live one
//     from its stored recipe. A mint answers an ended attempt as gone for good
//     (410), a live one it could not rebuild as retryable (503), and no attempt
//     at all as 404. The upgrade answers 404 for an ended or absent one and 503
//     for the rest;
//   - a reconnect resumes the lane only for the same owner and installation;
//     a different installation is refused while the lane is held (409);
//   - ack and result frames are routed only while the registration that
//     received them still owns the lane.
//
// The realtime hub (registration foundation) stays the single delivery lane;
// this handler adds admission and ownership around it and changes no frame.

// PlaybackControlSocketProtocol is the selected subprotocol; the credential
// travels as the second offered subprotocol, silo.ticket.<ticket>.
const PlaybackControlSocketProtocol = "silo.playback-control.v2"

const (
	playbackControlTicketTTL      = 30 * time.Second
	playbackControlMaxLifetime    = 4 * time.Hour
	playbackControlTicketRedisKey = "silo:playback:v2:control-ticket:"
	playbackControlCheckInterval  = 15 * time.Second
	playbackControlTicketBytes    = 32
	playbackControlTicketLength   = 43
	playbackControlMemoryTickets  = 10000
)

// Errors the control-socket seam reports; each transport renders its own shape.
var (
	ErrPlaybackControlSocketUnavailable  = errors.New("playback control socket unavailable")
	ErrPlaybackControlSocketNotOwner     = errors.New("playback session belongs to another account or profile")
	ErrPlaybackControlSocketInstallation = errors.New("playback installation does not match the session")
	ErrPlaybackControlSocketStale        = errors.New("playback control authority is stale")
	ErrPlaybackControlSocketLaneHeld     = errors.New("playback control lane is held by another installation")
	// ErrPlaybackControlSocketSessionEnded: the session's durable attempt was
	// stopped, so no later request rebuilds it and the client should stop.
	ErrPlaybackControlSocketSessionEnded = errors.New("playback session has ended")
	// ErrPlaybackControlSocketPausedTimeout: the server ended the session
	// because it stayed paused too long, and its client advertised
	// paused_timeout_v1, so it is told why. A client that did not gets
	// ErrPlaybackControlSocketSessionEnded.
	ErrPlaybackControlSocketPausedTimeout = errors.New("playback session was paused for too long")
	// ErrPlaybackControlSocketSessionResuming: the attempt is still live but
	// this replica could not restore its session: no recipe is stored for its
	// current plan. The player's next media request may still rebuild it, so the
	// client should retry.
	ErrPlaybackControlSocketSessionResuming = errors.New("playback session is not active on this replica yet")
)

// PlaybackControlBinding is the identity a ticket captures: the playback
// session and, for a session started through v2, the installation the client
// presented. A bridge-started session carries no installation.
type PlaybackControlBinding struct {
	PlaybackSessionID string `json:"playback_session_id"`
	InstallationID    string `json:"installation_id"`
}

// PlaybackControlTicket is the single-use handshake credential payload.
type PlaybackControlTicket struct {
	Identity evt.SocketIdentity     `json:"identity"`
	Binding  PlaybackControlBinding `json:"binding"`
}

// PlaybackControlTicketStore mints and atomically consumes control tickets.
// With Redis the credential is shared across API nodes; without it the ticket
// is process-local and the client must reconnect to the minting node.
type PlaybackControlTicketStore struct {
	redis   *redis.Client
	mu      sync.Mutex
	tickets map[string]PlaybackControlTicket
}

func NewPlaybackControlTicketStore(client *redis.Client) *PlaybackControlTicketStore {
	return &PlaybackControlTicketStore{redis: client, tickets: map[string]PlaybackControlTicket{}}
}

func (s *PlaybackControlTicketStore) Mint(ctx context.Context, ticket PlaybackControlTicket) (string, error) {
	now := time.Now()
	identity := ticket.Identity
	if identity.AccessFingerprint == "" || identity.UserID <= 0 || identity.SessionID == "" || identity.ProfileID == "" || !identity.AccessExpiresAt.After(now) || ticket.Binding.PlaybackSessionID == "" {
		return "", evt.ErrSocketTicket
	}
	ticket.Identity.TicketExpiresAt = now.Add(playbackControlTicketTTL)
	if identity.AccessExpiresAt.Before(ticket.Identity.TicketExpiresAt) {
		ticket.Identity.TicketExpiresAt = identity.AccessExpiresAt
	}
	raw := make([]byte, playbackControlTicketBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(raw)
	if s.redis != nil {
		payload, err := json.Marshal(ticket)
		if err != nil {
			return "", err
		}
		ok, err := s.redis.SetArgs(ctx, playbackControlTicketRedisKey+value, payload, redis.SetArgs{Mode: "NX", TTL: time.Until(ticket.Identity.TicketExpiresAt)}).Result()
		if err != nil {
			return "", err
		}
		if ok != "OK" {
			return "", evt.ErrSocketTicket
		}
		return value, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, v := range s.tickets {
		if !v.Identity.TicketExpiresAt.After(now) {
			delete(s.tickets, key)
		}
	}
	if len(s.tickets) >= playbackControlMemoryTickets {
		return "", evt.ErrSocketTicket
	}
	s.tickets[value] = ticket
	return value, nil
}

// Consume burns the credential atomically. Redis failures never fall back.
func (s *PlaybackControlTicketStore) Consume(ctx context.Context, value string) (PlaybackControlTicket, error) {
	var ticket PlaybackControlTicket
	if len(value) != playbackControlTicketLength {
		return ticket, evt.ErrSocketTicket
	}
	if _, err := base64.RawURLEncoding.DecodeString(value); err != nil {
		return ticket, evt.ErrSocketTicket
	}
	if s.redis != nil {
		data, err := s.redis.GetDel(ctx, playbackControlTicketRedisKey+value).Bytes()
		if err != nil {
			return ticket, evt.ErrSocketTicket
		}
		if err := json.Unmarshal(data, &ticket); err != nil {
			return PlaybackControlTicket{}, evt.ErrSocketTicket
		}
	} else {
		s.mu.Lock()
		ticket = s.tickets[value]
		delete(s.tickets, value)
		s.mu.Unlock()
	}
	now := time.Now()
	id := ticket.Identity
	if id.AccessFingerprint == "" || id.UserID <= 0 || id.SessionID == "" || !id.TicketExpiresAt.After(now) || !id.AccessExpiresAt.After(now) || ticket.Binding.PlaybackSessionID == "" {
		return PlaybackControlTicket{}, evt.ErrSocketTicket
	}
	return ticket, nil
}

type playbackControlLane struct {
	registration   *playback.RealtimeRegistration
	userID         int
	profileID      string
	installationID string
	// close ends the connection that held the lane once a same-owner
	// reconnect takes it over, so its frames stop at the takeover instead
	// of at its next read.
	close func()
}

// PlaybackControlSocketV2 serves the v2 control handshake for one PlaybackHandler.
type PlaybackControlSocketV2 struct {
	Playback      *PlaybackHandler
	Tickets       *PlaybackControlTicketStore
	Validate      EventsSocketValidator
	checkInterval time.Duration

	laneMu sync.Mutex
	lanes  map[string]*playbackControlLane
}

func NewPlaybackControlSocketV2(playbackHandler *PlaybackHandler, client *redis.Client, sessions eventsSessionValidator, users access.UserRepository, resolver apimw.ViewerResolver, actingAdmin apimw.ActingAdminDecider) *PlaybackControlSocketV2 {
	h := &PlaybackControlSocketV2{Playback: playbackHandler, Tickets: NewPlaybackControlTicketStore(client), lanes: map[string]*playbackControlLane{}}
	h.Validate = newSocketAuthorityValidator(sessions, users, resolver, actingAdmin)
	return h
}

// Available reports whether the handshake can be served from this process.
func (h *PlaybackControlSocketV2) Available() bool {
	return h != nil && h.Playback != nil && h.Playback.RealtimeHub != nil && h.Playback.sessionMgr != nil && h.Tickets != nil && h.Validate != nil
}

// Mint validates the caller's login authority and ownership of the playback
// session and issues one single-use credential bound to both.
//
// mayReachOtherDevices, when set, is asked for a playback session the
// caller's login session did not start (PlaybackCaller.MayReachOtherDevices):
// a session another app opened must not take over the control lane of the
// person's other devices. Its error is returned as is.
func (h *PlaybackControlSocketV2) Mint(ctx context.Context, identity evt.SocketIdentity, playbackSessionID, installationID string, mayReachOtherDevices func(context.Context) error) (string, time.Time, error) {
	if !h.Available() {
		return "", time.Time{}, ErrPlaybackControlSocketUnavailable
	}
	validated, claims, err := h.Validate(ctx, identity)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := h.refuseOtherStream(ctx, identity, playbackSessionID, mayReachOtherDevices); err != nil {
		return "", time.Time{}, err
	}
	scope, ok := access.GetScope(validated)
	if !ok {
		return "", time.Time{}, evt.ErrSocketTicket
	}
	identity.AccessFingerprint = eventsScopeFingerprint(scope)
	identity.EffectiveRole = claims.Role
	binding, err := h.admitOrRestore(ctx, identity, playbackSessionID, installationID, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	ticket, err := h.Tickets.Mint(ctx, PlaybackControlTicket{Identity: identity, Binding: binding})
	if err != nil {
		return "", time.Time{}, err
	}
	expiry := time.Now().Add(playbackControlTicketTTL)
	if identity.AccessExpiresAt.Before(expiry) {
		expiry = identity.AccessExpiresAt
	}
	return ticket, expiry, nil
}

// refuseOtherStream asks mayReachOtherDevices, when set, before the caller
// takes the control lane of a stream its own login session did not start. A
// caller the rule limits gets ErrPlaybackControlSocketUnavailable while the
// attempt can't be read: whose stream it is is unknown, an outage rather
// than a refusal. A caller the rule doesn't concern is unaffected either way.
func (h *PlaybackControlSocketV2) refuseOtherStream(ctx context.Context, identity evt.SocketIdentity, playbackSessionID string, mayReachOtherDevices func(context.Context) error) error {
	if mayReachOtherDevices == nil {
		return nil
	}
	starter, readErr := h.startedBy(ctx, playbackSessionID)
	if errors.Is(readErr, playback.ErrSessionNotFound) {
		starter, readErr = "", nil
	}
	if readErr == nil && starter == identity.SessionID {
		return nil
	}
	err := mayReachOtherDevices(ctx)
	if err != nil && readErr != nil {
		return ErrPlaybackControlSocketUnavailable
	}
	return err
}

// canonicalUUID reports whether s is a UUID in the form uuid prints, the only
// form the attempt store keys by.
func canonicalUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

// startedBy is the login session that started the playback session's
// durable attempt: "" when none is recorded (a bridge-started session, an id
// the store can't name), playback.ErrSessionNotFound when there is no
// attempt, and the store's error when the read fails.
func (h *PlaybackControlSocketV2) startedBy(ctx context.Context, playbackSessionID string) (string, error) {
	store := h.Playback.PlanStoreV3
	if store == nil || !canonicalUUID(playbackSessionID) {
		return "", nil
	}
	attempt, err := store.GetAttemptIdentity(ctx, playbackSessionID)
	if err != nil {
		return "", err
	}
	if attempt == nil {
		return "", nil
	}
	return attempt.LoginSessionID, nil
}

// admitOrRestore is admit for a session this replica may have lost its copy
// of. It restores a control-only copy of a live one, because no other request
// may ever rebuild it: a proxy can serve the media, or the player can already
// hold the whole file.
//
// Such a copy does not follow a stop on another server, so the durable attempt
// has the last word on every ticket and handshake that did not find a session
// this server plays, even if a media request rebuilds one meanwhile.
func (h *PlaybackControlSocketV2) admitOrRestore(ctx context.Context, identity evt.SocketIdentity, playbackSessionID, installationID string, expected *PlaybackControlBinding) (PlaybackControlBinding, error) {
	binding, plays, err := h.admitCopy(ctx, identity, playbackSessionID, installationID, expected)
	if errors.Is(err, playback.ErrSessionNotFound) {
		state := h.missingSessionError(ctx, identity, playbackSessionID)
		if !errors.Is(state, ErrPlaybackControlSocketSessionResuming) {
			return PlaybackControlBinding{}, state
		}
		// A request the installation check would refuse must not restore anything.
		if installationID != "" && installationID != h.Playback.InstallationID {
			return PlaybackControlBinding{}, ErrPlaybackControlSocketInstallation
		}
		restored, restoreErr := h.Playback.restoreForControlV3(ctx, playbackSessionID, identity.UserID)
		if restoreErr != nil {
			return PlaybackControlBinding{}, ErrPlaybackControlSocketUnavailable
		}
		if !restored {
			return PlaybackControlBinding{}, state
		}
		binding, err = h.admit(ctx, identity, playbackSessionID, installationID, expected)
		if errors.Is(err, playback.ErrSessionNotFound) {
			err = state
		}
	}
	if err != nil || plays {
		return binding, err
	}
	if state := h.missingSessionError(ctx, identity, playbackSessionID); !errors.Is(state, ErrPlaybackControlSocketSessionResuming) {
		return PlaybackControlBinding{}, state
	}
	return binding, nil
}

// missingSessionError tells a session that ended from a live one this replica
// does not play, using the durable attempt the progress route also reads. A
// restart empties the in-memory map; a live session is restored under the same
// id (admitOrRestore), and an ended one never returns. Only
// the owner learns which case applies: any other caller, an absent attempt,
// and a store with no attempt service all get the not-found they got before.
func (h *PlaybackControlSocketV2) missingSessionError(ctx context.Context, identity evt.SocketIdentity, playbackSessionID string) error {
	store := h.Playback.PlanStoreV3
	// The store keys attempts by UUID; anything else cannot name one, and a
	// durable store would answer it with a query error, not a miss.
	// uuid.Parse also accepts braces or any other one-character wrapper, a urn
	// prefix, no hyphens and upper case, so only the canonical form it prints back
	// counts as an id the store can be asked about.
	if id, err := uuid.Parse(playbackSessionID); store == nil || err != nil || id == uuid.Nil || id.String() != playbackSessionID {
		return playback.ErrSessionNotFound
	}
	attempt, err := store.GetAttemptIdentity(ctx, playbackSessionID)
	if errors.Is(err, playback.ErrSessionNotFound) {
		return playback.ErrSessionNotFound
	}
	if err != nil {
		slog.WarnContext(ctx, "could not read the playback attempt for a control ticket",
			"component", "api", "playback_session_id", playbackSessionID, "error", err)
		return ErrPlaybackControlSocketUnavailable
	}
	if attempt == nil || attempt.UserID != identity.UserID || attempt.ProfileID == "" || attempt.ProfileID != identity.ProfileID {
		return playback.ErrSessionNotFound
	}
	if attempt.Stopped {
		if ended, advertised := pausedTimeoutEnd(playbackSessionID, attempt.StopID, attempt.ClientFeatures); ended && advertised {
			return ErrPlaybackControlSocketPausedTimeout
		}
		return ErrPlaybackControlSocketSessionEnded
	}
	return ErrPlaybackControlSocketSessionResuming
}

// admit checks that the session exists here and belongs to the caller's
// account and profile, and that the presented installation matches the
// server's. When expected is non-nil (upgrade), the current binding must
// equal the one the ticket captured.
func (h *PlaybackControlSocketV2) admit(ctx context.Context, identity evt.SocketIdentity, playbackSessionID, installationID string, expected *PlaybackControlBinding) (PlaybackControlBinding, error) {
	binding, _, err := h.admitCopy(ctx, identity, playbackSessionID, installationID, expected)
	return binding, err
}

// admitCopy is admit, and reports whether the copy it admitted is of a session
// this server plays rather than a control-only one.
func (h *PlaybackControlSocketV2) admitCopy(ctx context.Context, identity evt.SocketIdentity, playbackSessionID, installationID string, expected *PlaybackControlBinding) (binding PlaybackControlBinding, plays bool, err error) {
	session, err := playback.ControllableSession(h.Playback.sessionMgr, playbackSessionID)
	if err != nil {
		return PlaybackControlBinding{}, false, err
	}
	// Another server can have ended the session while this one still holds a
	// copy, which its own idle sweep drops later.
	if h.Playback.StreamDeny.Denied(ctx, playbackSessionID) {
		return PlaybackControlBinding{}, false, playback.ErrSessionNotFound
	}
	if session == nil || session.UserID != identity.UserID || session.ProfileID == "" || session.ProfileID != identity.ProfileID {
		return PlaybackControlBinding{}, false, ErrPlaybackControlSocketNotOwner
	}
	// A claimed installation must be this server's; a bridge-started client
	// presents none.
	if installationID != "" && installationID != h.Playback.InstallationID {
		return PlaybackControlBinding{}, false, ErrPlaybackControlSocketInstallation
	}
	binding = PlaybackControlBinding{PlaybackSessionID: session.ID, InstallationID: installationID}
	if expected != nil && *expected != binding {
		return PlaybackControlBinding{}, false, ErrPlaybackControlSocketStale
	}
	h.laneMu.Lock()
	lane := h.lanes[session.ID]
	h.laneMu.Unlock()
	if lane != nil && (lane.userID != identity.UserID || lane.profileID != identity.ProfileID || lane.installationID != binding.InstallationID) {
		return PlaybackControlBinding{}, false, ErrPlaybackControlSocketLaneHeld
	}
	return binding, !session.ControlOnly, nil
}

// ServeHTTP performs the documented handshake for GET .../control/ws.
func (h *PlaybackControlSocketV2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !h.Available() {
		http.Error(w, "playback control unavailable", http.StatusServiceUnavailable)
		return
	}
	// Proof travels only in the handshake protocols, never a URL or cookie.
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.URL.Query().Has("token") || r.URL.Query().Has("ticket") {
		http.Error(w, "invalid handshake", http.StatusBadRequest)
		return
	}
	protocols := websocket.Subprotocols(r)
	if len(protocols) != 2 || protocols[0] != PlaybackControlSocketProtocol || !strings.HasPrefix(protocols[1], eventsTicketProtocolPrefix) {
		http.Error(w, "required subprotocol missing", http.StatusBadRequest)
		return
	}
	// Reject malformed upgrade requests before burning the credential.
	if !websocket.IsWebSocketUpgrade(r) || r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "invalid upgrade", http.StatusBadRequest)
		return
	}
	key, keyErr := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if keyErr != nil || len(key) != 16 {
		http.Error(w, "invalid upgrade", http.StatusBadRequest)
		return
	}
	ticket, err := h.Tickets.Consume(r.Context(), strings.TrimPrefix(protocols[1], eventsTicketProtocolPrefix))
	if err != nil {
		http.Error(w, "invalid realtime credential", http.StatusUnauthorized)
		return
	}
	sessionID := ticket.Binding.PlaybackSessionID
	if routed := playbackSessionRouteParam(r); routed != "" && routed != sessionID {
		http.Error(w, "credential is bound to another playback session", http.StatusForbidden)
		return
	}
	validated, claims, err := h.Validate(r.Context(), ticket.Identity)
	if err != nil {
		refuseSocketHandshake(w, err, "realtime authority expired")
		return
	}
	expected := ticket.Binding
	if _, err := h.admitOrRestore(validated, ticket.Identity, sessionID, ticket.Binding.InstallationID, &expected); err != nil {
		switch {
		case errors.Is(err, playback.ErrSessionNotFound), errors.Is(err, ErrPlaybackControlSocketSessionEnded), errors.Is(err, ErrPlaybackControlSocketPausedTimeout):
			http.Error(w, "playback session not found", http.StatusNotFound)
		case errors.Is(err, ErrPlaybackControlSocketNotOwner):
			http.Error(w, "forbidden", http.StatusForbidden)
		case errors.Is(err, ErrPlaybackControlSocketStale), errors.Is(err, ErrPlaybackControlSocketInstallation), errors.Is(err, ErrPlaybackControlSocketLaneHeld):
			http.Error(w, "playback control authority is stale", http.StatusConflict)
		default:
			http.Error(w, "playback control unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	setPlaybackSessionLogContext(r, sessionID)

	deadline := time.Now().Add(playbackControlMaxLifetime)
	if ticket.Identity.AccessExpiresAt.Before(deadline) {
		deadline = ticket.Identity.AccessExpiresAt
	}
	ctx, cancel := socketLifetime(validated, deadline)
	defer cancel(nil)

	upgrader := websocket.Upgrader{Subprotocols: []string{PlaybackControlSocketProtocol}, EnableCompression: true, CheckOrigin: acceptAnyOrigin}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.ErrorContext(r.Context(), "playback control websocket upgrade failed", "component", "api", "error", err, "session", sessionID, "playback_session_id", sessionID)
		return
	}
	closer := newSocketCloser(conn)
	realtimeConn := &sessionRealtimeConn{conn: conn}
	registration := h.Playback.RealtimeHub.Register(sessionID, realtimeConn)
	if registration == nil {
		_ = conn.Close()
		return
	}
	// A connection this one replaced was ready; this one is after its hello.
	if h.Playback.followControlConnection(sessionID) {
		h.Playback.syncSessionsNow(context.Background(), "realtime_takeover")
	}
	lane := &playbackControlLane{registration: registration, userID: claims.UserID, profileID: ticket.Identity.ProfileID, installationID: expected.InstallationID, close: func() { _ = conn.Close() }}
	h.laneMu.Lock()
	if !h.Playback.RealtimeHub.Holds(registration) {
		// A newer connection took the hub's lane since; this one must not
		// replace it here.
		h.laneMu.Unlock()
		_ = conn.Close()
		return
	}
	previous := h.lanes[sessionID]
	h.lanes[sessionID] = lane
	h.laneMu.Unlock()
	if previous != nil && previous.close != nil {
		previous.close()
	}
	defer func() {
		h.laneMu.Lock()
		if h.lanes[sessionID] == lane {
			delete(h.lanes, sessionID)
		}
		h.laneMu.Unlock()
		if h.Playback.RealtimeHub.Unregister(registration) && h.Playback.followControlConnection(sessionID) {
			h.Playback.syncSessionsNow(context.Background(), "realtime_disconnect")
		}
		closer.close(context.Cause(ctx))
	}()

	configureWebSocket(conn)
	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	// The read loop takes no context: close the socket when the deadline
	// passes or a re-check ends the connection, with the close frame its
	// cause names.
	stopClose := closer.closeWhenDone(ctx)
	defer stopClose()
	startWebSocketPingLoop(readCtx, realtimeConn.WritePing)
	// Re-check login authority and session ownership without extending the
	// deadline; loss of either closes an otherwise healthy socket. A lost
	// session or lane names no close code, so it ends without a close frame.
	// A live play whose copy this server dropped is restored instead: the open
	// connection keeps it controllable.
	interval := h.checkInterval
	if interval <= 0 {
		interval = playbackControlCheckInterval
	}
	go recheckSocketAuthority(readCtx, cancel, interval, func(checkCtx context.Context) error {
		if _, _, err := h.Validate(checkCtx, ticket.Identity); err != nil {
			return err
		}
		_, err := h.admitOrRestore(checkCtx, ticket.Identity, sessionID, expected.InstallationID, &expected)
		if errors.Is(err, ErrPlaybackControlSocketUnavailable) && !h.Playback.StreamDeny.Denied(checkCtx, sessionID) {
			return nil // The attempt could not be read; the next check decides.
		}
		return err
	})
	for {
		_, data, err := wsconn.ReadMessage(conn, wsMaxClientMessageBytes)
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			// The connection is ending: keep reading for the peer's close
			// reply, but act on nothing more it sends.
			continue
		}
		if !h.owns(sessionID, lane) {
			// A newer registration for the same owner took the lane; frames
			// from this connection no longer belong to the session.
			return
		}
		if err := h.Playback.handleRealtimeClientMessage(registration, sessionID, data); err != nil {
			slog.WarnContext(r.Context(), "invalid realtime client message", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}
}

func (h *PlaybackControlSocketV2) owns(sessionID string, lane *playbackControlLane) bool {
	h.laneMu.Lock()
	defer h.laneMu.Unlock()
	return h.lanes[sessionID] == lane
}

// playbackSessionRouteParam reads the routed session id when the raw route
// carries one; the credential's binding remains the authority.
func playbackSessionRouteParam(r *http.Request) string {
	return chi.URLParam(r, "session_id")
}

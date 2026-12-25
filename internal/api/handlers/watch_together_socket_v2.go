package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type roomSocketTickets interface {
	Mint(context.Context, watchtogether.RoomSocketCredential) (string, error)
	Consume(context.Context, string, string) (watchtogether.RoomSocketCredential, error)
}
type WatchTogetherSocketV2 struct {
	Room          *WatchTogetherHandler
	Tickets       roomSocketTickets
	Validate      EventsSocketValidator
	checkInterval time.Duration
}

func NewWatchTogetherSocketV2(room *WatchTogetherHandler, tickets *watchtogether.RoomSocketCredentialStore, sessions eventsSessionValidator, users access.UserRepository, resolver apimw.ViewerResolver, actingAdmin apimw.ActingAdminDecider) *WatchTogetherSocketV2 {
	return &WatchTogetherSocketV2{Room: room, Tickets: tickets, Validate: refuseRemotePlaybackSocket(newSocketAuthorityValidator(sessions, users, resolver, actingAdmin))}
}
func (h *WatchTogetherSocketV2) available() bool {
	return h != nil && h.Room != nil && h.Room.Service != nil && h.Room.TokenService != nil && h.Tickets != nil && h.Validate != nil
}

// MintRoomSocket validates the room proof and the caller's login authority
// and issues one single-use room credential. otherApp marks a session another
// app opened with a grant: it may not connect as the room's host (the host is
// the account and profile, so it would act for the person's own device), and
// once connected as a member its transport requests are refused.
func (h *WatchTogetherSocketV2) MintRoomSocket(ctx context.Context, roomID, proof string, identity evt.SocketIdentity, otherApp bool) (string, time.Time, error) {
	if !h.available() {
		return "", time.Time{}, apiError(503, "unavailable", "Room socket is unavailable")
	}
	claims, expiry, err := h.Room.TokenService.ValidateSocketProof(proof)
	if err != nil || claims.RoomID != roomID || claims.UserID != identity.UserID || claims.ProfileID != identity.ProfileID || identity.ProfileID == "" {
		return "", time.Time{}, apiError(403, "forbidden", "Room proof is required")
	}
	validated, effective, err := h.Validate(ctx, identity)
	if errors.Is(err, evt.ErrSocketAuthorityUnavailable) {
		return "", time.Time{}, err
	}
	if err != nil {
		return "", time.Time{}, apiError(403, "forbidden", "Current room authority is required")
	}
	scope, ok := access.GetScope(validated)
	if !ok {
		return "", time.Time{}, apiError(403, "forbidden", "Current room authority is required")
	}
	room, err := h.Room.Service.GetRoom(ctx, roomID)
	if err != nil {
		return "", time.Time{}, err
	}
	if otherApp && room.HostUserID == identity.UserID && room.HostProfileID == identity.ProfileID {
		return "", time.Time{}, apiError(403, "forbidden", SessionNotAllowedDetail)
	}
	identity.AccessFingerprint = eventsScopeFingerprint(scope)
	identity.EffectiveRole = effective.Role
	credential := watchtogether.RoomSocketCredential{RoomID: roomID, Session: identity, RoomProofExpiresAt: expiry, OtherApp: otherApp}
	until := time.Now().Add(watchtogether.RoomSocketTicketTTL)
	for _, limit := range []time.Time{expiry, identity.AccessExpiresAt} {
		if limit.Before(until) {
			until = limit
		}
	}
	ticket, err := h.Tickets.Mint(ctx, credential)
	if err != nil {
		return "", time.Time{}, apiError(503, "unavailable", "Room credential storage is unavailable")
	}

	return ticket, until, nil
}
func (h *WatchTogetherSocketV2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !h.available() {
		http.Error(w, "room socket unavailable", http.StatusServiceUnavailable)
		return
	}
	roomID := chi.URLParam(r, "room_id")
	if roomID == "" {
		http.Error(w, "invalid handshake", http.StatusBadRequest)
		return
	}
	ticket, ok := socketTicket(w, r, watchtogether.RoomSocketProtocol)
	if !ok {
		return
	}
	credential, err := h.Tickets.Consume(r.Context(), ticket, roomID)
	if err != nil {
		http.Error(w, "invalid room credential", http.StatusUnauthorized)
		return
	}
	if credential.RoomID != roomID || credential.Session.ProfileID == "" || !credential.RoomProofExpiresAt.After(time.Now()) {
		http.Error(w, "invalid room credential", http.StatusUnauthorized)
		return
	}
	validated, claims, err := h.Validate(r.Context(), credential.Session)
	if err != nil {
		refuseSocketHandshake(w, err, "room authority expired")
		return
	}
	if _, err = h.Room.Service.GetRoom(validated, roomID); err != nil {
		http.Error(w, "room unavailable", http.StatusForbidden)
		return
	}
	deadline := time.Now().Add(watchtogether.RoomSocketMaxLifetime)
	for _, limit := range []time.Time{credential.Session.AccessExpiresAt, credential.RoomProofExpiresAt} {
		if limit.Before(deadline) {
			deadline = limit
		}
	}
	ctx, cancel := socketLifetime(validated, deadline)
	defer cancel(nil)
	upgrader := websocket.Upgrader{Subprotocols: []string{watchtogether.RoomSocketProtocol}, EnableCompression: true, CheckOrigin: acceptAnyOrigin}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	closer := newSocketCloser(conn)
	defer func() { closer.close(context.Cause(ctx)) }()
	stopClose := closer.closeWhenDone(ctx)
	defer stopClose()
	// A failed room read names no close code, so it ends the connection
	// without a close frame.
	go recheckSocketAuthority(ctx, cancel, h.checkInterval, func(checkCtx context.Context) error {
		if _, _, err := h.Validate(checkCtx, credential.Session); err != nil {
			return err
		}
		_, err := h.Room.Service.GetRoom(checkCtx, roomID)
		return err
	})
	h.Room.serveRoomConnection(ctx, conn, roomID, claims.UserID, credential.Session.ProfileID, credential.OtherApp, claims.SessionID, func() { closer.close(context.Cause(ctx)) })
}

// socketTicket returns the ticket of a well-formed handshake that offers
// protocol and one ticket, or refuses the request.
func socketTicket(w http.ResponseWriter, r *http.Request, protocol string) (string, bool) {
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.URL.RawQuery != "" {
		http.Error(w, "invalid handshake", http.StatusBadRequest)
		return "", false
	}
	protocols := websocket.Subprotocols(r)
	if len(protocols) != 2 || protocols[0] != protocol || !strings.HasPrefix(protocols[1], eventsTicketProtocolPrefix) {
		http.Error(w, "required subprotocol missing", http.StatusBadRequest)
		return "", false
	}
	if !websocket.IsWebSocketUpgrade(r) || r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "invalid upgrade", http.StatusBadRequest)
		return "", false
	}
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if err != nil || len(key) != 16 {
		http.Error(w, "invalid upgrade", http.StatusBadRequest)
		return "", false
	}
	return strings.TrimPrefix(protocols[1], eventsTicketProtocolPrefix), true
}

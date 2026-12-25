package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
	"github.com/Silo-Server/silo-server/internal/wsconn"
)

// partyGuestSeatCheck names the reason a guest's seat has ended, or "" while it
// holds.
type partyGuestSeatCheck func(ctx context.Context) (reason string, err error)

// partyGuestConn is a guest's room connection. When the room drops the guest,
// it tells them why their seat ended.
type partyGuestConn struct {
	*watchTogetherRoomConn
	seat partyGuestSeatCheck
}

// CloseGuestEnded closes the connection of a guest who is no longer in the
// room. The seat is read off the room's own goroutine, which may hold it.
func (c *partyGuestConn) CloseGuestEnded() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), socketAuthorityCheckTimeout)
		defer cancel()
		if reason, err := c.seat(ctx); err == nil && reason != "" {
			c.closeEnded(reason)
			return
		}
		_ = c.Close()
	}()
}

func (c *partyGuestConn) closeEnded(reason string) {
	_ = c.closeWith(partyGuestEndedFrame(reason))
}

func partyGuestEndedFrame(reason string) []byte {
	frame, _ := json.Marshal(map[string]string{watchTogetherTypeKey: "guest_ended", watchTogetherReasonKey: reason})
	return frame
}

// MintWatchPartyGuestSocket issues a single-use ticket for the guest's socket.
func (h *WatchPartyGuestHandler) MintWatchPartyGuestSocket(ctx context.Context, p watchtogether.GuestPrincipal) (string, time.Time, error) {
	ticket, expires, err := h.Tickets.Mint(ctx, p)
	if err != nil {
		return "", time.Time{}, apiError(http.StatusServiceUnavailable, "unavailable", "Room credential storage is unavailable").WithCause(err)
	}
	return ticket, expires, nil
}

// ServeHTTP serves the guest's room socket.
func (h *WatchPartyGuestHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ticket, ok := socketTicket(w, r, watchtogether.GuestSocketProtocol)
	if !ok {
		return
	}
	credential, err := h.Tickets.Consume(r.Context(), ticket)
	if err != nil {
		http.Error(w, "invalid room credential", http.StatusUnauthorized)
		return
	}
	guest, err := h.Room.Service.SeatByID(r.Context(), credential.GuestID)
	var ended *watchtogether.GuestEndedError
	switch {
	case err == nil && guest.RoomID == credential.RoomID:
	case err == nil, errors.Is(err, watchtogether.ErrGuestUnknown), errors.As(err, &ended):
		http.Error(w, "guest seat ended", http.StatusUnauthorized)
		return
	default:
		http.Error(w, "guest seat could not be checked", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := socketLifetime(r.Context(), time.Now().Add(watchtogether.RoomSocketMaxLifetime))
	defer cancel(nil)
	upgrader := websocket.Upgrader{Subprotocols: []string{watchtogether.GuestSocketProtocol}, EnableCompression: true, CheckOrigin: acceptAnyOrigin}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	closer := newSocketCloser(conn)
	defer func() { closer.close(context.Cause(ctx)) }()
	stopClose := closer.closeWhenDone(ctx)
	defer stopClose()
	h.serveGuestConnection(ctx, cancel, conn, guest, closer)
}

func (h *WatchPartyGuestHandler) serveGuestConnection(ctx context.Context, cancel context.CancelCauseFunc, conn *websocket.Conn, guest watchtogether.GuestPrincipal, closer *socketCloser) {
	seat := func(ctx context.Context) (string, error) {
		_, err := h.Room.Service.SeatByID(ctx, guest.GuestID)
		var ended *watchtogether.GuestEndedError
		if errors.As(err, &ended) {
			return ended.Reason, nil
		}
		return "", err
	}
	realtimeConn := &partyGuestConn{watchTogetherRoomConn: newWatchTogetherRoomConn(conn), seat: seat}
	defer func() {
		closer.close(context.Cause(ctx))
		_ = realtimeConn.Close()
	}()

	reg, _, err := h.Room.Service.ConnectGuest(ctx, guest, realtimeConn)
	if err != nil {
		var ended *watchtogether.GuestEndedError
		switch {
		case errors.As(err, &ended):
			realtimeConn.closeEnded(ended.Reason)
		case errors.Is(err, watchtogether.ErrRoomNotFound), errors.Is(err, watchtogether.ErrRoomClosed):
			realtimeConn.closeEnded(watchtogether.GuestEndRoomEnded)
		default:
			writeWebSocketError(conn, "internal_error", "Failed to connect room socket")
		}
		return
	}
	defer h.Room.Service.Disconnect(reg, false)

	go recheckSocketAuthority(ctx, cancel, h.checkInterval, func(checkCtx context.Context) error {
		reason, err := seat(checkCtx)
		if err != nil {
			return socketAuthorityUnavailable(err)
		}
		if reason == "" {
			return nil
		}
		realtimeConn.closeEnded(reason)
		// Whatever ended the seat may not have told the room.
		if err := h.Room.Service.EndGuest(checkCtx, guest.GuestID, reason); err != nil {
			return err
		}
		return errors.New("watch party guest seat ended")
	})

	h.Room.keepRoomConnection(ctx, conn, realtimeConn.watchTogetherRoomConn, reg, 0, guest.ProfileID())
	for {
		_, data, err := wsconn.ReadMessage(conn, wsMaxClientMessageBytes)
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			continue
		}
		h.handleGuestMessage(ctx, realtimeConn.watchTogetherRoomConn, reg, guest, data)
	}
}

// handleGuestMessage applies one message of a guest, or answers an error frame
// that says no more than whether the guest may ever send it.
func (h *WatchPartyGuestHandler) handleGuestMessage(ctx context.Context, conn *watchTogetherRoomConn, reg *watchtogether.Registration, guest watchtogether.GuestPrincipal, data []byte) {
	var msg struct {
		watchTogetherStateReportMessage
		ClientSentAt string `json:"client_sent_at"`
	}
	err := json.Unmarshal(data, &msg)
	switch {
	case err != nil:
	case msg.Type == "ping":
		_ = conn.writePong(msg.ClientSentAt)
		return
	case msg.Type == "transport_request":
		err = watchtogether.ErrTransportNotAllowed
	case msg.SessionID == "":
		err = watchtogether.ErrGuestMessage
	default:
		err = h.Room.Service.HandleGuestMessage(ctx, reg, guest, watchtogether.GuestMessage{Type: msg.Type, Report: watchtogether.StateReport{
			CommandID: msg.CommandID, SessionID: msg.SessionID, PositionSeconds: msg.PositionSeconds, IsPaused: msg.IsPaused, IsReady: msg.IsReady,
		}})
	}
	switch {
	case err == nil:
	case errors.Is(err, watchtogether.ErrTransportNotAllowed):
		conn.WriteError("forbidden", "Only the host controls playback")
	default:
		conn.WriteError("bad_request", "The message was not accepted")
	}
}

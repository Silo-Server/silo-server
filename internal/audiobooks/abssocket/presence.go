package abssocket

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/zishang520/socket.io/servers/socket/v3"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/events"
)

// ---------------------------------------------------------------------------
// Users online
// ---------------------------------------------------------------------------

// localUsersLocked lists the users with an authenticated socket on this
// server. The caller holds s.mu.
func (s *Server) localUsersLocked() []onlineUser {
	index := map[string]int{}
	var out []onlineUser
	for _, c := range s.clients {
		if c.principal == nil || c.closing {
			continue
		}
		key := principalKey(c.principal.UserID, c.principal.ProfileID)
		if i, ok := index[key]; ok {
			out[i].Connections++
			continue
		}
		index[key] = len(out)
		out = append(out, onlineUser{Key: key, User: c.principal.Public, Connections: 1})
	}
	return out
}

// usersOnline is SocketAuthority.getUsersOnline across every server: each
// user once, with its socket count.
func (s *Server) usersOnline() []map[string]any {
	s.mu.Lock()
	all := s.localUsersLocked()
	cutoff := time.Now().Add(-3 * s.presenceIv)
	for source, r := range s.remote {
		if r.at.Before(cutoff) {
			delete(s.remote, source)
			continue
		}
		all = append(all, r.users...)
	}
	s.mu.Unlock()

	index := map[string]int{}
	var merged []onlineUser
	for _, u := range all {
		if i, ok := index[u.Key]; ok {
			merged[i].Connections += u.Connections
			continue
		}
		index[u.Key] = len(merged)
		merged = append(merged, u)
	}
	out := make([]map[string]any, 0, len(merged))
	for _, u := range merged {
		out = append(out, map[string]any{
			"id": u.User.ID, "username": u.User.Username, "type": u.User.Type, "session": u.User.Session,
			"lastSeen": u.User.LastSeen, "createdAt": u.User.CreatedAt, "connections": u.Connections,
		})
	}
	return out
}

// notifyPresenceChanged publishes presence immediately when outside the
// coalesce window (preserving ordering before user_online/user_offline on
// normal connects), and otherwise schedules a single coalesced flush in
// heartbeat so reconnect storms stay O(N) instead of O(N^2).
func (s *Server) notifyPresenceChanged() {
	s.mu.Lock()
	if time.Since(s.presenceLast) >= presenceCoalesceWindow {
		s.presenceLast = time.Now()
		s.presenceDirty = false
		s.mu.Unlock()
		s.publishPresence()
		return
	}
	s.presenceDirty = true
	s.mu.Unlock()
	select {
	case s.presenceCh <- struct{}{}:
	default:
	}
}

// publishPresence shares the users online on this server with the others.
// A server with none publishes only to retract an earlier list.
func (s *Server) publishPresence() {
	s.mu.Lock()
	users := s.localUsersLocked()
	if len(users) == 0 && !s.presenceShared {
		s.mu.Unlock()
		return
	}
	s.presenceShared = len(users) > 0
	s.presenceLast = time.Now()
	s.presenceDirty = false
	s.mu.Unlock()
	ctx, cancel := s.opContext(context.Background(), publishTimeout)
	defer cancel()
	if users == nil {
		users = []onlineUser{}
	}
	_ = s.hub.PublishJSON(ctx, events.ChannelAudiobookshelf, hubPresence, users, events.PublishOptions{V2Only: true})
}

// storePresence records another server's users online.
func (s *Server) storePresence(env events.Envelope) {
	if env.SourceID == "" || env.SourceID == s.hub.SourceID() {
		return
	}
	var users []onlineUser
	if json.Unmarshal(env.Data, &users) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(users) == 0 {
		delete(s.remote, env.SourceID)
		return
	}
	s.remote[env.SourceID] = remotePresence{users: users, at: time.Now()}
}

// heartbeat republishes this server's users online, so the others keep
// them, and forgets them when this server stops.
func (s *Server) heartbeat() {
	ticker := time.NewTicker(s.presenceIv)
	defer ticker.Stop()
	var coalesce *time.Timer
	var coalesceC <-chan time.Time
	defer func() {
		if coalesce != nil {
			coalesce.Stop()
		}
	}()
	for {
		select {
		case <-s.quit:
			return
		case <-s.presenceCh:
			if coalesce == nil {
				coalesce = time.NewTimer(presenceCoalesceWindow)
				coalesceC = coalesce.C
			}
		case <-coalesceC:
			coalesce = nil
			coalesceC = nil
			s.mu.Lock()
			dirty := s.presenceDirty
			s.mu.Unlock()
			if dirty {
				s.publishPresence()
			}
		case <-ticker.C:
			s.publishPresence()
		}
	}
}

// recheckAuthority rechecks every signed-in socket each authorityIv.
func (s *Server) recheckAuthority() {
	ticker := time.NewTicker(s.authorityIv)
	defer ticker.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-ticker.C:
			s.recheckSockets()
		}
	}
}

// claimDisconnect claims the disconnect for sid when its active principal is
// still expected. Setting c.closing under s.mu closes the race window where a
// concurrent authenticate could install a valid principal before Disconnect or
// Close runs. It sets closing while holding the client's sendMu, so a send
// that passed its check has been emitted by then and every later send sees
// closing.
func (s *Server) claimDisconnect(sid socket.SocketId, expected *abs.SocketPrincipal) bool {
	s.mu.Lock()
	c := s.clients[sid]
	s.mu.Unlock()
	if c == nil {
		return false
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[sid] != c || c.closing || c.principal != expected {
		return false
	}
	c.closing = true
	return true
}

// recheckSockets refreshes each signed-in socket's principal. A refused
// credential answers auth_failed and ends the socket's namespace; a check
// that could not run drops the transport, as a failed sign-in check does, so
// the client reconnects and signs in again.
func (s *Server) recheckSockets() {
	type signedIn struct {
		sock      *socket.Socket
		principal *abs.SocketPrincipal
		clientIP  string
		peerAddr  string
	}
	s.mu.Lock()
	sockets := make([]signedIn, 0, len(s.clients))
	for _, c := range s.clients {
		if c.principal != nil && !c.closing {
			sockets = append(sockets, signedIn{c.sock, c.principal, c.clientIP, c.peerAddr})
		}
	}
	s.mu.Unlock()
	for _, si := range sockets {
		if s.closed() {
			return
		}
		ctx, cancel := s.opContext(s.clientContext(context.Background(), si.clientIP, si.peerAddr), authTimeout)
		p, err := s.backend.RecheckSocket(ctx, *si.principal)
		cancel()
		if s.closed() {
			return
		}
		var refused *abs.SocketAuthError
		switch {
		case errors.As(err, &refused):
			if !s.claimDisconnect(si.sock.Id(), si.principal) {
				continue
			}
			slog.Debug("abs socket: sign-in no longer valid", "component", "audiobooks", "sid", si.sock.Id(), "reason", refused.Message)
			_ = si.sock.Emit("auth_failed", map[string]any{"message": refused.Message})
			// Disconnect(true) closes the transport at once and can lose the
			// queued DISCONNECT, which the client then reports as "transport
			// close" and reconnects on. Disconnect(false) delivers it and leaves
			// the connection for the client to close; the socket is out of
			// s.clients and its sends are refused by emitSignedIn. Disconnect
			// removes the namespace socket at once, so a client event that
			// arrives after that, before the client has read the DISCONNECT,
			// still makes the library close the transport (servers/socket
			// client.go ondecoded, "invalid state"); that is upstream behavior.
			si.sock.Disconnect(false)
		case err != nil:
			if !s.claimDisconnect(si.sock.Id(), si.principal) {
				continue
			}
			slog.Warn("abs socket: authority recheck failed", "component", "audiobooks", "sid", si.sock.Id(), "err", err)
			si.sock.Conn().Close(false)
		default:
			s.mu.Lock()
			// Keep a principal the socket replaced by signing in again meanwhile.
			if c := s.clients[si.sock.Id()]; c != nil && !c.closing && c.principal == si.principal {
				c.principal = &p
			}
			s.mu.Unlock()
		}
	}
}

package playback

import (
	"context"
	"iter"
	"log/slog"
	"time"
)

// A control-only copy is a session restored for a control request on a server
// that does not play it (Session.ControlOnly): the server restarted, or another
// one serves the media, or a proxy does. It lets the player's control connection
// come back, and it proves nothing about the play.
//
// The copies are kept apart from the sessions this server plays, so GetSession,
// AllSessions and every other lookup answer as they would without one. Only what
// a control connection needs sees them: ControllableSession, the player's
// reports and connection state, and the notices sent over the connection. A copy
// holds no stream slot and no transcode, and is not synced as a live session: the
// lifecycle sweep ends its play as it ends any play no server holds.

// RegisterControlOnly keeps s as a control-only copy and reports whether this
// server now holds the session, as a copy or as one it plays already.
func (m *SessionManager) RegisterControlOnly(s *Session) bool {
	if s == nil || s.ID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.controls[s.ID] != nil {
		return true
	}
	now := time.Now()
	s.ControlOnly = true
	s.UpdatedAt, s.LastActivityAt, s.PositionAt = now, now, now
	if s.StartedAt.IsZero() {
		s.StartedAt = now
	}
	m.applyConnectionLocked(s)
	if live := m.sessions[s.ID]; live != nil {
		// A media request rebuilt the session first. The copy takes over if
		// that rebuild fails, as one it replaced would.
		if live.adoptedControl == nil {
			live.adoptedControl = s
		}
		return true
	}
	m.keepControlOnlyLocked(s)
	return true
}

func (m *SessionManager) keepControlOnlyLocked(control *Session) {
	if m.controls == nil {
		m.controls = make(map[string]*Session)
	}
	m.controls[control.ID] = control
}

// ControllableSession is GetSession for a control request: it also finds a
// control-only copy.
func (m *SessionManager) ControllableSession(sessionID string) (*Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.copyLocked(sessionID)
	if s == nil {
		return nil, ErrSessionNotFound
	}
	cp := *s
	return &cp, nil
}

// DropControlOnly forgets the session's control-only copy, if there is one.
func (m *SessionManager) DropControlOnly(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.controls, sessionID)
}

// ControllableSession looks sessionID up for a control request in sessions,
// which need not keep control-only copies.
func ControllableSession(sessions interface {
	GetSession(sessionID string) (*Session, error)
}, sessionID string) (*Session, error) {
	if m, ok := sessions.(interface {
		ControllableSession(sessionID string) (*Session, error)
	}); ok {
		return m.ControllableSession(sessionID)
	}
	return sessions.GetSession(sessionID)
}

// ControllableSessions is AllSessions with the control-only copies, all read at
// once, so a session is listed exactly once while a media request rebuilds it.
func (m *SessionManager) ControllableSessions() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	copies := make([]*Session, 0, len(m.sessions)+len(m.controls))
	for _, s := range m.copiesLocked() {
		cp := *s
		copies = append(copies, &cp)
	}
	return copies
}

// copyLocked is the session this server plays under id, or else its
// control-only copy, or nil.
func (m *SessionManager) copyLocked(id string) *Session {
	if s := m.sessions[id]; s != nil {
		return s
	}
	return m.controls[id]
}

// copiesLocked is every session this server plays and every control-only copy.
func (m *SessionManager) copiesLocked() iter.Seq2[string, *Session] {
	return func(yield func(string, *Session) bool) {
		for _, held := range []map[string]*Session{m.sessions, m.controls} {
			for id, s := range held {
				if !yield(id, s) {
					return
				}
			}
		}
	}
}

// applyConnectionLocked sets on s whether its player has an open control
// connection here. The connection outlives every copy of the session: an idle
// one is dropped and a media request replaces it, so each copy takes the state
// from here when it is registered.
func (m *SessionManager) applyConnectionLocked(s *Session) {
	s.HasRealtimeConnection = m.controlConnected[s.ID]
	// The admin/session sync layer still exposes a generic websocket flag.
	s.HasWebSocket = s.HasRealtimeConnection
}

// adoptControlOnlyLocked replaces the control-only copy of the session with s,
// which a media request just rebuilt, and carries over its progress.
func (m *SessionManager) adoptControlOnlyLocked(s *Session) {
	m.applyConnectionLocked(s)
	control := m.controls[s.ID]
	if control == nil {
		return
	}
	delete(m.controls, s.ID)
	s.adoptedControl = control
	if !s.PreparingParty {
		s.takeProgress(control)
	}
}

// returnControlOnlyLocked keeps the control-only copy that s replaced or stood in
// for when the rebuild of s failed, with the progress s has learned since. A
// player that connected during the rebuild was admitted through s itself, so it
// keeps a copy of s.
func (m *SessionManager) returnControlOnlyLocked(s *Session) {
	control := s.adoptedControl
	if control == nil {
		if !m.controlConnected[s.ID] || s.PreparingParty {
			return
		}
		cp := *s
		cp.ControlOnly, cp.remoteTransport, cp.reconstructionClaim = true, true, nil
		control = &cp
	}
	m.applyConnectionLocked(control)
	// A copy s stood in for can hold later progress than s, which never took it.
	if !s.PreparingParty && s.positionSequence >= control.positionSequence {
		control.takeProgress(s)
	}
	control.LastActivityAt, control.UpdatedAt = s.LastActivityAt, s.UpdatedAt
	m.keepControlOnlyLocked(control)
}

// takeProgress makes from's position and pause state s's own, and its watch time
// when it counted more. Both measurements continue the same saved one, and either
// can have missed reports another server handled, so a later sample alone does
// not make one the better.
func (s *Session) takeProgress(from *Session) {
	s.Position, s.PositionAt, s.IsPaused = from.Position, from.PositionAt, from.IsPaused
	s.positionSequence, s.confirmedPauseSequence = from.positionSequence, from.confirmedPauseSequence
	if from.Watch.Measured && (!s.Watch.Measured || from.Watch.PlayedSeconds > s.Watch.PlayedSeconds ||
		from.Watch.PlayedSeconds == s.Watch.PlayedSeconds && from.Watch.Until.After(s.Watch.Until)) {
		s.Watch = from.Watch
	}
}

// cleanControlOnlyLocked forgets the control-only copies whose player went
// quiet. It ends no play. One whose player is connected stays, since the player
// takes commands however long another server handles its progress; the socket's
// own check closes the connection once the play ended.
func (m *SessionManager) cleanControlOnlyLocked(now time.Time, activeIdle, pausedIdle, startupIdle time.Duration) {
	for id, s := range m.controls {
		if !s.HasRealtimeConnection && m.idleLocked(s, now, activeIdle, pausedIdle, startupIdle) {
			delete(m.controls, id)
		}
	}
}

// RestoreForControl registers a control-only copy of the session card describes
// for a control request of its owner, and reports whether this server now holds
// the session. latest is the attempt's last accepted progress, or nil: a card has
// neither position nor pause state.
func (m *TranscodeManager) RestoreForControl(ctx context.Context, card RecipeCard, requestUserID int, latest *ProgressSampleV3) bool {
	if m == nil || requestUserID == 0 {
		return false
	}
	sessions, ok := m.Sessions.(interface{ RegisterControlOnly(s *Session) bool })
	if !ok {
		return false
	}
	s := m.rebuiltSession(ctx, card.SessionID, requestUserID, card, false)
	if s == nil {
		return false
	}
	if latest != nil {
		s.Position, s.IsPaused, s.positionSequence = latest.Position, latest.IsPaused, latest.Sequence
	}
	// Whoever serves the media, it is not this server; see SetRemoteTransport.
	s.remoteTransport = true
	if !sessions.RegisterControlOnly(s) {
		return false
	}
	slog.InfoContext(ctx, "playback session restored for control", "component", "playback",
		"session", s.ID, "playback_session_id", s.ID, "user", s.UserID, "method", s.PlayMethod)
	return true
}

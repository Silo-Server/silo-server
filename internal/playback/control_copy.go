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
// The copies are kept apart from the sessions this server plays, so GetSession
// and every other lookup answer as they would without one. Only what a control
// connection needs sees them: ControllableSession, the player's reports and
// connection state, the notices sent over the connection, the admin list, and
// the clocks the idle sweep keeps. A copy holds no stream slot and no transcode.

// RegisterControlOnly keeps s as a control-only copy and reports whether this
// server now holds the session, as a copy or as one it plays already.
func (m *SessionManager) RegisterControlOnly(s *Session) bool {
	if s == nil || s.ID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.copyLocked(s.ID) != nil {
		return true
	}
	now := time.Now()
	s.ControlOnly = true
	s.UpdatedAt, s.LastActivityAt, s.PositionAt = now, now, now
	if s.StartedAt.IsZero() {
		s.StartedAt = now
	}
	if s.LastPlaybackAt.IsZero() || s.LastPlaybackAt.After(now) {
		s.LastPlaybackAt = now
	}
	if m.controls == nil {
		m.controls = make(map[string]*Session)
	}
	m.controls[s.ID] = s
	return true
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

// adoptControlOnlyLocked replaces the control-only copy of the session with s,
// which a media request just rebuilt, and carries over what the copy learned
// from the player: its control connection and its progress.
func (m *SessionManager) adoptControlOnlyLocked(s *Session) {
	control := m.controls[s.ID]
	if control == nil {
		return
	}
	delete(m.controls, s.ID)
	s.HasWebSocket, s.HasRealtimeConnection = control.HasWebSocket, control.HasRealtimeConnection
	if s.PreparingParty {
		return
	}
	s.Position, s.PositionAt, s.IsPaused = control.Position, control.PositionAt, control.IsPaused
	s.positionSequence, s.confirmedPauseSequence = control.positionSequence, control.confirmedPauseSequence
	s.position, s.progress, s.recentSegments = control.position, control.progress, control.recentSegments
	// s starts from the saved measurement, which another server can have
	// carried further than the copy did.
	if control.Watch.Measured && (!s.Watch.Measured || !s.Watch.Until.After(control.Watch.Until)) {
		s.Watch = control.Watch
	}
	if control.LastPlaybackAt.After(s.LastPlaybackAt) {
		s.LastPlaybackAt = control.LastPlaybackAt
	}
}

// cleanControlOnlyLocked forgets the control-only copies whose player went
// quiet, which ends nothing: the lifecycle sweep ends an abandoned play. It
// returns the copies in over, whose play the shared store ended for lack of
// progress, for the expiry hooks to record.
func (m *SessionManager) cleanControlOnlyLocked(now time.Time, activeIdle, pausedIdle, startupIdle time.Duration, over map[*Session]bool) []*Session {
	var ended []*Session
	for id, s := range m.controls {
		switch {
		case over[s]:
			cp := *s
			cp.ExpiredStalled = true
			ended = append(ended, &cp)
		case !m.idleLocked(s, now, activeIdle, pausedIdle, startupIdle):
			continue
		}
		delete(m.controls, id)
	}
	return ended
}

// RestoreForControl registers a control-only copy of the session card describes
// for a control request of its owner, and reports whether this server now holds
// the session. A card has neither position nor pause state nor a mark for media a
// proxy serves: latest is the attempt's last accepted progress, or nil, and
// proxied gives the copy the idle grace SetRemoteTransport does.
func (m *TranscodeManager) RestoreForControl(ctx context.Context, card RecipeCard, requestUserID int, latest *ProgressSampleV3, proxied bool) bool {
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
	s.remoteTransport = proxied
	if !sessions.RegisterControlOnly(s) {
		return false
	}
	slog.InfoContext(ctx, "playback session restored for control", "component", "playback",
		"session", s.ID, "playback_session_id", s.ID, "user", s.UserID, "method", s.PlayMethod)
	return true
}

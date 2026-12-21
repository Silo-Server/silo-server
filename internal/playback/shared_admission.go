package playback

import "context"

// SharedAdmission holds capacity on the other API nodes between accepting
// a local session and publishing its durable playback lifecycle.
type SharedAdmission func(context.Context, Session, SessionLimits) error

func (m *SessionManager) SetSharedAdmission(admit SharedAdmission, release func(context.Context, *Session)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sharedAdmission = admit
	m.sharedRelease = release
}

func (m *SessionManager) admitShared(ctx context.Context, id string, method PlayMethod, limits SessionLimits) error {
	m.mu.RLock()
	admit := m.sharedAdmission
	if admit == nil {
		m.mu.RUnlock()
		return nil
	}
	session := m.sessions[id]
	if session == nil {
		m.mu.RUnlock()
		return ErrSessionNotFound
	}
	snapshot := *session
	m.mu.RUnlock()
	snapshot.PlayMethod = method
	return admit(ctx, snapshot, limits)
}

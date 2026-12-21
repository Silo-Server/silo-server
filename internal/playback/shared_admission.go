package playback

import "context"

// SharedAdmission holds capacity on the other API nodes between accepting
// a local session and publishing its durable playback lifecycle. Its optional
// rollback restores the previous method if a replacement cannot commit.
type SharedAdmission func(context.Context, Session, SessionLimits) (rollback func(PlayMethod), err error)

type replacementReservation struct {
	method PlayMethod
	undo   func()
}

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
	original := snapshot.PlayMethod
	snapshot.PlayMethod = method
	rollback, err := admit(ctx, snapshot, limits)
	encoderChanged := (original == PlayTranscode) != (method == PlayTranscode)
	if err != nil || rollback == nil || snapshot.replacement == nil || !encoderChanged {
		return err
	}
	m.mu.Lock()
	if m.sessions[id] == session && session.replacement == snapshot.replacement {
		session.replacement.undo = func() { rollback(original) }
	}
	m.mu.Unlock()
	return nil
}

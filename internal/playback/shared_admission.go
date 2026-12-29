package playback

import (
	"context"
	"time"
)

// SharedAdmission holds capacity on the other API nodes until the session
// publishes its durable playback lifecycle. A reconstruction may borrow a
// live claim without changing the owner's reservation.
type SharedAdmission func(ctx context.Context, session Session, limits SessionLimits, reconstruct bool) (SharedClaim, error)

// SharedClaim only affects the row version acquired by this admission. Both
// callbacks are nil when no capacity was reserved.
type SharedClaim struct {
	Release func()
	Restore func(PlayMethod)
}

type replacedSessionKey struct{}

// WithReplacedSession names the session a new start takes over from. Its
// lifecycle ends only once the new one is attached, so until then it must
// not count against the viewer's limits on any node.
func WithReplacedSession(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, replacedSessionKey{}, sessionID)
}

func ReplacedSession(ctx context.Context) string {
	id, _ := ctx.Value(replacedSessionKey{}).(string)
	return id
}

type replacementReservation struct {
	method PlayMethod
	undo   func()
	until  time.Time // set only while a shared claim holds an additional encoder
}

func (m *SessionManager) SetSharedAdmission(admit SharedAdmission, release func(context.Context, *Session)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sharedAdmission = admit
	m.sharedRelease = release
}

// StartupDeadline bounds transport preparation and durable publication only
// when a new start actually reserved capacity on other replicas.
func (s *Session) StartupDeadline() time.Time {
	return s.sharedStartupUntil
}

// ReplacementDeadline bounds a replan that took an additional encoder on the
// other replicas. Its claim expires then, and only the durable plan can keep
// the encoder counted afterwards. Zero when the replan holds no such claim.
func (m *SessionManager) ReplacementDeadline(sessionID string) time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if session := m.sessions[sessionID]; session != nil && session.replacement != nil {
		return session.replacement.until
	}
	return time.Time{}
}

func (m *SessionManager) admitShared(ctx context.Context, session *Session, replacement *replacementReservation, limits SessionLimits) error {
	m.mu.RLock()
	admit := m.sharedAdmission
	if admit == nil {
		m.mu.RUnlock()
		return nil
	}
	if m.sessions[session.ID] != session || session.replacement != replacement {
		m.mu.RUnlock()
		return ErrSessionNotFound
	}
	snapshot := *session
	m.mu.RUnlock()
	original := snapshot.PlayMethod
	if replacement != nil {
		snapshot.PlayMethod = replacement.method
	}
	// Start this clock before the transaction, so waiting for the database
	// cannot push the local deadline beyond the shared lease.
	deadline := time.Now().Add(StartupSessionGrace)
	claim, err := admit(ctx, snapshot, limits, false)
	m.mu.Lock()
	live := m.sessions[snapshot.ID] == session
	if !live || session.replacement != replacement {
		m.mu.Unlock()
		if !live && claim.Release != nil {
			claim.Release()
		} else if claim.Restore != nil {
			claim.Restore(original)
		}
		return ErrSessionNotFound
	}
	switch {
	case err != nil && replacement == nil:
		delete(m.sessions, snapshot.ID)
		m.stopTransportsLocked(snapshot.ID)
	case err != nil:
		session.replacement = nil
	case replacement == nil && claim.Release != nil:
		session.sharedStartupUntil = deadline
	case replacement != nil && claim.Restore != nil && (original == PlayTranscode) != (replacement.method == PlayTranscode):
		replacement.undo = func() { claim.Restore(original) }
		if replacement.method == PlayTranscode {
			replacement.until = deadline
		}
	}
	m.mu.Unlock()
	return err
}

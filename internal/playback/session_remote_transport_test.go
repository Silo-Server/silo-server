package playback

import (
	"context"
	"testing"
	"time"
)

// The remote-transport mark widens the idle window a session gets before it is
// reaped.
func TestRemoteTransportIdleGrace(t *testing.T) {
	for _, tc := range []struct {
		name        string
		clear       bool
		idle        time.Duration
		activeGrace time.Duration
		pausedGrace time.Duration
		wantExpired int
	}{
		// The widened window must not become immunity: this manager has no
		// absolute session lifetime, so a client that disappears without stopping
		// would leak the session forever.
		{name: "grace still expires", idle: 2 * remoteTransportIdleGrace, activeGrace: 45 * time.Second, pausedGrace: 2 * time.Minute, wantExpired: 1},
		// A session inside the widened window survives a heartbeat gap (twice the
		// default active grace) that would have reaped it before, which is the
		// reported failure this guards against.
		{name: "survives heartbeat gap", idle: 90 * time.Second, activeGrace: DefaultActiveSessionGrace, pausedGrace: DefaultPausedSessionGrace},
		// Clearing the mark restores normal reaping, so a re-plan that moves a
		// session back onto this server does not leave it with a stale widened
		// grace.
		{name: "can be cleared", clear: true, idle: 90 * time.Second, activeGrace: DefaultActiveSessionGrace, pausedGrace: DefaultPausedSessionGrace, wantExpired: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			session := startPlaybackTestSession(t, manager, 7, "profile-1", 42, PlayDirect)
			if err := manager.SetRemoteTransport(session.ID, true); err != nil {
				t.Fatalf("mark remote transport: %v", err)
			}
			if tc.clear {
				if err := manager.SetRemoteTransport(session.ID, false); err != nil {
					t.Fatalf("clear remote transport: %v", err)
				}
			}
			backdatePlaybackTestSession(manager, session.ID, tc.idle)

			if expired := manager.CleanInactive(tc.activeGrace, tc.pausedGrace); len(expired) != tc.wantExpired {
				t.Fatalf("expired %d sessions, want %d", len(expired), tc.wantExpired)
			}
		})
	}
}

// backdatePlaybackTestSession makes a session look as if its client last
// reported age ago.
func backdatePlaybackTestSession(manager *SessionManager, sessionID string, age time.Duration) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	session := manager.sessions[sessionID]
	session.LastActivityAt = time.Now().Add(-age)
	session.UpdatedAt = session.LastActivityAt
	session.PlanCommittedAt = session.LastActivityAt
}

// startAbandonedRemoteSession returns a remote-transport session whose client
// stopped reporting progress long enough ago to be reaped.
func startAbandonedRemoteSession(t *testing.T, manager *SessionManager) *Session {
	t.Helper()
	session := startPlaybackTestSession(t, manager, 7, "profile-1", 42, PlayTranscode)
	if err := manager.SetRemoteTransport(session.ID, true); err != nil {
		t.Fatalf("mark remote transport: %v", err)
	}
	backdatePlaybackTestSession(manager, session.ID, 2*remoteTransportIdleGrace)
	return session
}

// A Cast receiver keeps pulling media from the proxy after its sender phone
// sleeps and stops reporting progress. The node's delivery record must keep the
// session alive.
func TestRemoteTransportSurvivesWhileNodeDeliversMedia(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startAbandonedRemoteSession(t, manager)
	delivered := time.Now().Add(-10 * time.Second)
	manager.SetDeliveryActivityReader(func(_ context.Context, sessions []Session) (map[string]NodeDelivery, error) {
		return map[string]NodeDelivery{sessions[0].ID: {Contact: delivered}}, nil
	})

	if expired := manager.CleanInactive(DefaultActiveSessionGrace, DefaultPausedSessionGrace); len(expired) != 0 {
		t.Fatalf("reaped %d sessions whose node is still delivering media", len(expired))
	}
	got, err := manager.GetSession(session.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if !got.LastActivityAt.Equal(delivered) {
		t.Fatalf("last activity = %v, want the delivery time %v", got.LastActivityAt, delivered)
	}
}

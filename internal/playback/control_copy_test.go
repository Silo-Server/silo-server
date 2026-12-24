package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// changingSessions lets a media rebuild register, or fail and roll back, while the
// dispatcher lists the sessions.
type changingSessions struct {
	*SessionManager
	change func()
}

func (s changingSessions) AllSessions() []*Session {
	sessions := s.SessionManager.AllSessions()
	s.change()
	return sessions
}

func (s changingSessions) ControllableSessions() []*Session {
	sessions := s.SessionManager.ControllableSessions()
	s.change()
	return sessions
}

type countingConn struct{ writes int }

func (c *countingConn) WriteJSON(any) error {
	c.writes++
	return nil
}

// A notice to every player reaches a player once while its session changes between
// a control-only copy and a session this server plays.
func TestDispatchToAllReachesAChangingSessionOnce(t *testing.T) {
	for _, rolledBack := range []bool{false, true} {
		sessions, hub, conn := NewSessionManager(0, 0), NewRealtimeHub(), &countingConn{}
		id := uuid.NewString()
		hub.Register(id, conn)
		sessions.RegisterControlOnly(&Session{ID: id, UserID: 1})
		rebuilt := &Session{ID: id, UserID: 1}
		change := func() { sessions.RegisterReconstructed(rebuilt) }
		if rolledBack {
			change()
			change = func() { sessions.RollbackReconstructedToneMap(rebuilt) }
		}
		NewCommandDispatcher(changingSessions{sessions, change}, hub, nil).DispatchToAll(func(s *Session) (CommandEnvelope, time.Duration, func(), error) {
			command, err := NewCommandEnvelope(s.ID, uuid.NewString(), CommandServerRestarting, []byte(`{"message":"restart"}`))
			return command, 0, nil, err
		})
		if conn.writes != 1 {
			t.Errorf("rebuild rolled back %v: the player got %d notices, want 1", rolledBack, conn.writes)
		}
	}
}

// The player's control connection outlives the copies of its session, and a
// session a media request rebuilt first still leaves a copy if the rebuild fails.
func TestControlConnectionOutlivesTheSessionCopies(t *testing.T) {
	connected := func(m *SessionManager) bool {
		s, err := m.ControllableSession("s")
		return err == nil && s.HasRealtimeConnection && s.HasWebSocket
	}
	for name, change := range map[string]func(*testing.T, *SessionManager){
		"copy dropped, then rebuilt": func(_ *testing.T, m *SessionManager) {
			m.RegisterControlOnly(&Session{ID: "s", UserID: 1})
			_ = m.SetRealtimeConnection("s", true)
			m.DropControlOnly("s")
			m.RegisterReconstructed(&Session{ID: "s", UserID: 1})
		},
		"connected through a rebuild that fails": func(t *testing.T, m *SessionManager) {
			rebuilt := &Session{ID: "s", UserID: 1}
			m.RegisterReconstructed(rebuilt)
			_ = m.SetRealtimeConnection("s", true)
			m.RollbackReconstructedToneMap(rebuilt)
			if _, err := m.GetSession("s"); err == nil {
				t.Error("the failed rebuild is still served as a live session")
			}
		},
		"restored while a rebuild fails": func(t *testing.T, m *SessionManager) {
			rebuilt := &Session{ID: "s", UserID: 1}
			m.RegisterReconstructed(rebuilt)
			m.RegisterControlOnly(&Session{ID: "s", UserID: 1, Position: 321, IsPaused: true, positionSequence: 8})
			_ = m.SetRealtimeConnection("s", true)
			m.RollbackReconstructedToneMap(rebuilt)
			if s, err := m.ControllableSession("s"); err == nil && (s.Position != 321 || !s.IsPaused) {
				t.Errorf("the failed rebuild reset the copy to %v s, paused %v", s.Position, s.IsPaused)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewSessionManager(0, 0)
			change(t, m)
			if !connected(m) {
				t.Fatal("the session lost its open control connection")
			}
			_ = m.StopSession("s")
			m.DropControlOnly("s")
			_ = m.SetRealtimeConnection("s", false)
			m.RegisterReconstructed(&Session{ID: "s", UserID: 1})
			if connected(m) {
				t.Fatal("a closed connection came back with the session")
			}
		})
	}
}

type blockingConn struct{ entered, release chan struct{} }

func (c blockingConn) WriteJSON(any) error {
	close(c.entered)
	<-c.release
	return nil
}

// A pause that is refused after waiting for a busy connection leaves no deadline
// behind, which would end the play.
func TestRefusedPauseHasNoFallback(t *testing.T) {
	sessions, hub, tracker := NewSessionManager(0, 0), NewRealtimeHub(), NewCommandTracker()
	t.Cleanup(tracker.Close)
	id := uuid.NewString()
	sessions.RegisterControlOnly(&Session{ID: id, UserID: 1})
	conn := blockingConn{make(chan struct{}), make(chan struct{})}
	hub.Register(id, conn)
	go func() { _ = hub.Send(id, "notice") }()
	<-conn.entered

	command, err := NewCommandEnvelope(id, uuid.NewString(), CommandPause, nil)
	if err != nil {
		t.Fatal(err)
	}
	const deadline = 10 * time.Millisecond
	command.DeadlineMS = int(deadline / time.Millisecond)
	ended, refused := make(chan struct{}), make(chan error, 1)
	go func() {
		refused <- NewCommandDispatcher(sessions, hub, tracker).DispatchToSession(command, deadline, func() { close(ended) }).DispatchErr
	}()
	select {
	case <-ended:
		t.Error("the fallback ran while the pause waited for the connection")
	case <-time.After(10 * deadline):
	}
	close(conn.release)
	if err := <-refused; !errors.Is(err, ErrRealtimeConnectionNotReady) {
		t.Errorf("pause = %v, want refused", err)
	}
}

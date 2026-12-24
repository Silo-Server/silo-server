package playback

import (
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

package playback

import (
	"errors"
	"sync"
	"time"
)

// ErrRealtimeConnectionNotFound is returned when a session has no active realtime connection.
var ErrRealtimeConnectionNotFound = errors.New("realtime connection not found")

// ErrRealtimeConnectionNotReady is returned when the session's current connection
// has not said hello yet.
var ErrRealtimeConnectionNotReady = errors.New("realtime connection not ready")

// RealtimeConnection is the minimal send interface required by the hub.
// Implementations must ensure WriteJSON is bounded by an external deadline or
// cancellation policy; the hub serializes writes per session and assumes each
// write returns in finite time.
type RealtimeConnection interface {
	WriteJSON(v any) error
}

type sessionLane struct {
	conn   RealtimeConnection
	mu     sync.Mutex
	closed bool

	// The fields below describe the current connection and are guarded by the
	// hub's mu, which no socket write holds, so reading them never waits for a
	// player. A connection is replaced or closed with this lane's mu held too.

	generation uint64
	// connectedAt is when the connection took the lane. Replicas compare it to
	// decide which holds the newest connection.
	connectedAt time.Time
	// ready is set once the connection said hello, so its player takes commands.
	ready bool
}

// RealtimeRegistration is an opaque ownership token for a realtime connection.
type RealtimeRegistration struct {
	sessionID  string
	lane       *sessionLane
	generation uint64
}

// RealtimeHub stores one active realtime connection per playback session.
type RealtimeHub struct {
	mu                sync.RWMutex
	connections       map[string]*sessionLane
	onInitialRegister func()

	// laneObserver, when set, learns that a session's lane was opened (or
	// taken over by a new connection), became ready, and closed. It runs after the
	// hub's locks are released and must not block.
	laneObserver func(sessionID string, open bool)
}

// NewRealtimeHub creates an empty realtime hub.
func NewRealtimeHub() *RealtimeHub {
	return &RealtimeHub{
		connections: make(map[string]*sessionLane),
	}
}

// Register associates a realtime connection with a playback session.
// A later registration for the same session replaces the prior connection.
func (h *RealtimeHub) Register(sessionID string, conn RealtimeConnection) *RealtimeRegistration {
	if h == nil || sessionID == "" || conn == nil {
		return nil
	}

	h.mu.Lock()
	lane := h.connections[sessionID]
	if lane == nil {
		lane = &sessionLane{conn: conn, generation: 1, connectedAt: time.Now()}
		h.connections[sessionID] = lane
		observer := h.laneObserver
		h.mu.Unlock()
		if h.onInitialRegister != nil {
			h.onInitialRegister()
		}
		if observer != nil {
			observer(sessionID, true)
		}
		return &RealtimeRegistration{sessionID: sessionID, lane: lane, generation: 1}
	}
	observer := h.laneObserver
	h.mu.Unlock()

	lane.mu.Lock()
	if lane.closed {
		lane.mu.Unlock()
		return nil
	}
	h.mu.Lock()
	lane.conn = conn
	lane.generation++
	lane.connectedAt = time.Now()
	lane.ready = false
	h.mu.Unlock()
	reg := &RealtimeRegistration{
		sessionID:  sessionID,
		lane:       lane,
		generation: lane.generation,
	}
	lane.mu.Unlock()
	if observer != nil {
		observer(sessionID, true)
	}

	return reg
}

// Unregister removes the active realtime connection for the given registration
// token only if it still matches the currently registered connection.
func (h *RealtimeHub) Unregister(reg *RealtimeRegistration) bool {
	if h == nil || reg == nil || reg.sessionID == "" || reg.lane == nil {
		return false
	}

	h.mu.RLock()
	lane, ok := h.connections[reg.sessionID]
	h.mu.RUnlock()
	if !ok || lane == nil || lane != reg.lane {
		return false
	}

	lane.mu.Lock()
	if lane.generation != reg.generation || lane.closed {
		lane.mu.Unlock()
		return false
	}
	h.mu.Lock()
	lane.closed = true
	lane.conn = nil
	lane.generation++
	lane.ready = false
	if h.connections[reg.sessionID] == lane {
		delete(h.connections, reg.sessionID)
	}
	observer := h.laneObserver
	h.mu.Unlock()
	lane.mu.Unlock()
	if observer != nil {
		observer(reg.sessionID, false)
	}

	return true
}

// MarkReady records that the connection of reg said hello, and tells the lane
// observer. A connection that was replaced since changes nothing.
func (h *RealtimeHub) MarkReady(reg *RealtimeRegistration) {
	if h == nil || reg == nil {
		return
	}
	h.mu.Lock()
	changed := h.holdsLocked(reg) && !reg.lane.ready
	if changed {
		reg.lane.ready = true
	}
	observer := h.laneObserver
	h.mu.Unlock()
	if changed && observer != nil {
		observer(reg.sessionID, true)
	}
}

// Holds reports whether reg is still its session's current connection.
func (h *RealtimeHub) Holds(reg *RealtimeRegistration) bool {
	if h == nil || reg == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.holdsLocked(reg)
}

func (h *RealtimeHub) holdsLocked(reg *RealtimeRegistration) bool {
	lane := h.connections[reg.sessionID]
	return lane != nil && lane == reg.lane && lane.generation == reg.generation
}

// Ready reports whether the session's current connection said hello.
func (h *RealtimeHub) Ready(sessionID string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	lane := h.connections[sessionID]
	return lane != nil && lane.ready
}

// HasLane reports whether this process holds an open realtime lane for the
// session.
func (h *RealtimeHub) HasLane(sessionID string) bool {
	_, open := h.LaneConnectedAt(sessionID)
	return open
}

// LaneConnectedAt reports when the session's open lane took its current
// connection; open is false when this process holds no open lane for it.
func (h *RealtimeHub) LaneConnectedAt(sessionID string) (connectedAt time.Time, open bool) {
	if h == nil || sessionID == "" {
		return time.Time{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	lane := h.connections[sessionID]
	if lane == nil {
		return time.Time{}, false
	}
	return lane.connectedAt, true
}

// LaneSessionIDs lists the sessions with an open lane in this process.
func (h *RealtimeHub) LaneSessionIDs() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	ids := make([]string, 0, len(h.connections))
	for sessionID := range h.connections {
		ids = append(ids, sessionID)
	}
	h.mu.RUnlock()
	return ids
}

// SetLaneObserver installs the lane open/close observer (see laneObserver).
func (h *RealtimeHub) SetLaneObserver(observer func(sessionID string, open bool)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.laneObserver = observer
	h.mu.Unlock()
}

// Send writes a message to the active connection for the given session.
func (h *RealtimeHub) Send(sessionID string, message any) error {
	return h.send(sessionID, message, nil)
}

// SendReady is Send for a message that only a player that said hello acts on.
// The check covers the connection the message is written to, whichever took the
// lane meanwhile. beforeWrite runs once the check passed, with the lane held: a
// refused message never runs it, however long the lane was busy. It must not
// block or call the hub.
func (h *RealtimeHub) SendReady(sessionID string, message any, beforeWrite func()) error {
	return h.send(sessionID, message, func() error {
		if !h.Ready(sessionID) {
			return ErrRealtimeConnectionNotReady
		}
		beforeWrite()
		return nil
	})
}

func (h *RealtimeHub) send(sessionID string, message any, admit func() error) error {
	if h == nil || sessionID == "" {
		return ErrRealtimeConnectionNotFound
	}

	h.mu.RLock()
	lane, ok := h.connections[sessionID]
	if !ok || lane == nil {
		h.mu.RUnlock()
		return ErrRealtimeConnectionNotFound
	}
	h.mu.RUnlock()

	lane.mu.Lock()
	defer lane.mu.Unlock()
	if lane.closed || lane.conn == nil {
		return ErrRealtimeConnectionNotFound
	}
	if admit != nil {
		if err := admit(); err != nil {
			return err
		}
	}
	return lane.conn.WriteJSON(message)
}

package database

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5"
)

type backgroundShareKey struct{}

// WithBackgroundShare marks ctx as belonging to work nobody waits for, such as
// the scan of a whole library. A pool from NewPool lends such work at most three
// quarters of its connections and keeps the rest for everything else, which
// would otherwise queue behind every scan and match worker. Contexts derived
// from ctx keep the mark.
func WithBackgroundShare(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundShareKey{}, true)
}

// backgroundShare limits the connections marked work holds. The pool has no
// hook that runs before it hands out a connection, except its tracer's.
type backgroundShare struct {
	slots chan struct{}

	mu   sync.Mutex
	held map[*pgx.Conn]struct{}
}

// newBackgroundShare returns the share of a pool of maxConns connections, or
// nil for a pool too narrow to divide. The share must stay above half of the
// pool: the locks that hold one connection while their work uses others can
// take that much (docs/architecture/database-pool.md).
func newBackgroundShare(maxConns int32) *backgroundShare {
	if maxConns < 4 {
		return nil
	}
	return &backgroundShare{slots: make(chan struct{}, maxConns*3/4), held: make(map[*pgx.Conn]struct{})}
}

// wait blocks until marked work may take another connection, and reports
// whether it took a place. When ctx ends first it takes none, and the pool
// then refuses the request itself.
func (s *backgroundShare) wait(ctx context.Context) bool {
	if s == nil || ctx.Value(backgroundShareKey{}) == nil {
		return false
	}
	select {
	case s.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// acquired ties a place to its connection, or gives it back when the pool had
// none to lend.
func (s *backgroundShare) acquired(conn *pgx.Conn) {
	if conn == nil {
		<-s.slots
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[conn] = struct{}{}
}

// released gives back the place conn holds, if it holds one.
func (s *backgroundShare) released(conn *pgx.Conn) {
	if s == nil {
		return
	}
	s.mu.Lock()
	_, ok := s.held[conn]
	delete(s.held, conn)
	s.mu.Unlock()
	if ok {
		<-s.slots
	}
}

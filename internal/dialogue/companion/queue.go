package companion

import (
	"context"
	"errors"
	"sync"
)

// Priority orders the calls that wait for an AI slot on this node.
type Priority int

const (
	// PriorityLow is a digest or combining call: nobody watches it write.
	PriorityLow Priority = iota
	// PriorityHigh is a "So far" or translation call, which a viewer is
	// waiting on at the pause card.
	PriorityHigh
)

// ErrQueueFull means this node already has as many recaps waiting as it takes.
var ErrQueueFull = errors.New("this node has the most recaps it takes waiting")

// Slots hands the shared AI semaphore's slots to this node's recap calls,
// "So far" and translation calls before digest and combining calls. The
// semaphore is the one every AI job shares (jobrunner.NewSemaphore); a recap
// call holds one slot for that call only. A call waits behind the node's own
// calls of the same priority in order, and behind the other jobs as the
// semaphore orders them.
type Slots struct {
	sem  chan struct{}
	wake chan struct{}

	mu      sync.Mutex
	waiting [2][]*slotWaiter // by Priority
}

type slotWaiter struct{ granted chan struct{} }

// NewSlots returns the slots of sem, which must not be nil. Its dispatcher
// stops when root ends.
func NewSlots(root context.Context, sem chan struct{}) *Slots {
	s := &Slots{sem: sem, wake: make(chan struct{}, 1)}
	go s.dispatch(root)
	return s
}

// Acquire waits for a slot at priority p and returns the function that gives
// it back. It returns ctx's error when ctx ends first, holding nothing.
func (s *Slots) Acquire(ctx context.Context, p Priority) (release func(), err error) {
	w := &slotWaiter{granted: make(chan struct{})}
	s.mu.Lock()
	s.waiting[p] = append(s.waiting[p], w)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	select {
	case <-w.granted:
		return func() { <-s.sem }, nil
	case <-ctx.Done():
		if s.leave(w) {
			return nil, ctx.Err()
		}
		// The dispatcher already chose this waiter: it holds the slot and
		// closes granted next. Give the slot straight back.
		<-w.granted
		<-s.sem
		return nil, ctx.Err()
	}
}

// leave takes w out of the line and reports whether it was still in it.
func (s *Slots) leave(w *slotWaiter) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := range s.waiting {
		for i, q := range s.waiting[p] {
			if q == w {
				s.waiting[p] = append(s.waiting[p][:i], s.waiting[p][i+1:]...)
				return true
			}
		}
	}
	return false
}

// next takes the first waiter of the highest priority, or nil.
func (s *Slots) next() *slotWaiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := len(s.waiting) - 1; p >= 0; p-- {
		if len(s.waiting[p]) > 0 {
			w := s.waiting[p][0]
			s.waiting[p] = s.waiting[p][1:]
			return w
		}
	}
	return nil
}

// Waiting is how many calls wait for a slot.
func (s *Slots) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiting[PriorityLow]) + len(s.waiting[PriorityHigh])
}

// dispatch takes a slot of the semaphore whenever a call waits, and gives it
// to the waiter of the highest priority at the moment it has the slot, so a
// "So far" call that arrives while a slot is being waited for still goes first.
func (s *Slots) dispatch(root context.Context) {
	for {
		for s.Waiting() == 0 {
			select {
			case <-root.Done():
				return
			case <-s.wake:
			}
		}
		select {
		case s.sem <- struct{}{}:
		case <-root.Done():
			return
		}
		w := s.next()
		if w == nil {
			// Every waiter left while this one waited for the slot.
			<-s.sem
			continue
		}
		close(w.granted)
	}
}

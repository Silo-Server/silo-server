// Package pace spreads out periodic loops. A server starts dozens of them
// within a second, so loops with equal intervals would wake together for as
// long as it runs, and each would take a database connection of its own for a
// query that one shared connection could serve in turn.
package pace

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

var loops atomic.Uint64

// Offset returns a delay in [0, interval) for the first run of one more loop of
// this process. Multiples of the golden ratio keep any number of them evenly
// apart. It never exceeds interval, because some loops are the fallback for a
// missed event and promise to catch up within one.
func Offset(interval time.Duration) time.Duration {
	_, fraction := math.Modf(float64(loops.Add(1)) * math.Phi)
	return time.Duration(fraction * float64(interval))
}

// Ticker ticks for a background loop. Its first tick comes after an Offset,
// the others an interval apart. Like a time.Ticker it drops ticks for a slow
// receiver.
type Ticker struct {
	C <-chan time.Time

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

// NewTicker starts a Ticker.
func NewTicker(interval time.Duration) *Ticker {
	ticks := make(chan time.Time, 1)
	t := &Ticker{C: ticks}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.timer = time.AfterFunc(Offset(interval), func() {
		select {
		case ticks <- time.Now():
		default:
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		if !t.stopped {
			t.timer.Reset(interval)
		}
	})
	return t
}

// Stop ends the ticks. It does not close C. A Ticker that is not stopped runs
// for the life of the process.
func (t *Ticker) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	t.timer.Stop()
}

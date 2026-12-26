package hub

import (
	"sync"
	"time"
)

// folder calls fn after a Poke, at most once every interval: pokes that
// come sooner are folded into one call at the end of the interval.
type folder struct {
	every time.Duration
	fn    func()

	mu      sync.Mutex
	last    time.Time
	timer   *time.Timer
	stopped bool
}

func newFolder(every time.Duration, fn func()) *folder { return &folder{every: every, fn: fn} }

func (f *folder) Poke() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped || f.timer != nil {
		return
	}
	f.timer = time.AfterFunc(max(0, f.every-time.Since(f.last)), f.fire)
}

func (f *folder) fire() {
	f.mu.Lock()
	f.timer = nil
	f.last = time.Now()
	stopped := f.stopped
	f.mu.Unlock()
	if !stopped {
		f.fn()
	}
}

func (f *folder) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
}

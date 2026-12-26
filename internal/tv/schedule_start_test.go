package tv

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// waitIdle waits for the starter to have no build running or owed.
func (s *ScheduleStarter) waitIdle(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	idle, active := s.idle, s.active
	s.mu.Unlock()
	if !active {
		return
	}
	select {
	case <-idle:
	case <-time.After(30 * time.Second):
		t.Fatal("the starter never went idle")
	}
}

func tvOn(context.Context) (bool, error) { return true, nil }

// TestScheduleStarterFoldsRequests pins the starter's bound without a task
// manager: however many requests arrive while a build runs, one build runs
// at a time and exactly one more follows it.
func TestScheduleStarterFoldsRequests(t *testing.T) {
	var builds, running, most atomic.Int32
	started, release := make(chan struct{}, 8), make(chan struct{})
	starter := NewScheduleStarter(t.Context(), tvOn, nil, func(context.Context) error {
		builds.Add(1)
		if now := running.Add(1); now > most.Load() {
			most.Store(now)
		}
		started <- struct{}{}
		<-release
		running.Add(-1)
		return nil
	})
	starter.Start()
	<-started
	for range 5 {
		starter.Start()
	}
	close(release)
	starter.waitIdle(t)
	if builds.Load() != 2 || most.Load() != 1 {
		t.Fatalf("%d builds, %d at once; want 2 builds, one at a time", builds.Load(), most.Load())
	}
	// Idle again, the next request gets a build of its own.
	starter.Start()
	starter.waitIdle(t)
	if builds.Load() != 3 {
		t.Fatalf("%d builds after a request made while idle, want 3", builds.Load())
	}
}

// TestScheduleStarterStopsWithTheServer pins that a build belongs to the
// server's lifetime: shutting down ends the one running and starts no other.
func TestScheduleStarterStopsWithTheServer(t *testing.T) {
	ctx, shutdown := context.WithCancel(t.Context())
	var builds atomic.Int32
	started := make(chan struct{})
	starter := NewScheduleStarter(ctx, tvOn, nil, func(buildCtx context.Context) error {
		builds.Add(1)
		close(started)
		<-buildCtx.Done()
		return buildCtx.Err()
	})
	starter.Start()
	<-started
	starter.Start() // one more is owed
	shutdown()
	starter.waitIdle(t)
	starter.Start()
	starter.waitIdle(t)
	if builds.Load() != 1 {
		t.Fatalf("%d builds, want the one that shutdown ended", builds.Load())
	}
}

// TestScheduleStarterDoesNothingWhileTVIsOff pins the switch: no task and no
// build is started while TV channels are turned off.
func TestScheduleStarterDoesNothingWhileTVIsOff(t *testing.T) {
	var started atomic.Int32
	off := func(context.Context) (bool, error) { return false, nil }
	starter := NewScheduleStarter(t.Context(), off,
		func() error { started.Add(1); return nil },
		func(context.Context) error { started.Add(1); return nil })
	starter.Start()
	starter.waitIdle(t)
	if started.Load() != 0 {
		t.Fatalf("%d runs started while TV channels are off", started.Load())
	}
}

// TestScheduleStarterGoesIdleWhenTVIsTurnedOffWithABuildOwed pins that a
// request left owed does not keep the starter busy: a build is asked for
// while one runs, TV channels are turned off, and the starter reads the
// switch once more and goes idle, instead of reading it again and again
// until they are turned back on.
func TestScheduleStarterGoesIdleWhenTVIsTurnedOffWithABuildOwed(t *testing.T) {
	var on atomic.Bool
	var reads, builds atomic.Int32
	on.Store(true)
	started, release := make(chan struct{}), make(chan struct{})
	starter := NewScheduleStarter(t.Context(), func(context.Context) (bool, error) {
		reads.Add(1)
		return on.Load(), nil
	}, nil, func(context.Context) error {
		builds.Add(1)
		close(started)
		<-release
		return nil
	})
	starter.Start()
	<-started
	starter.Start() // owed
	on.Store(false)
	close(release)
	starter.waitIdle(t)
	if builds.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("%d builds and %d reads of the switch; want the one build, and one read for it and one for the request owed", builds.Load(), reads.Load())
	}
}

// TestScheduleStarterWaitsForARunInProgress pins the task path: a request
// that finds the task running gets a run after it, since the one in progress
// may be past the channel that changed; requests meanwhile fold into that
// one run; and the starter builds nothing itself while the task manager
// takes the work.
func TestScheduleStarterWaitsForARunInProgress(t *testing.T) {
	var (
		busy     atomic.Bool
		asked    = make(chan struct{}, 64)
		accepted atomic.Int32
		built    atomic.Int32
	)
	busy.Store(true)
	starter := NewScheduleStarter(t.Context(), tvOn, func() error {
		asked <- struct{}{}
		if busy.Load() {
			return taskmanager.ErrTaskAlreadyRunning
		}
		accepted.Add(1)
		return nil
	}, func(context.Context) error { built.Add(1); return nil })
	starter.retry = time.Millisecond
	starter.Start()
	<-asked // refused: the task is running
	starter.Start()
	starter.Start()
	<-asked // still waiting for it
	busy.Store(false)
	starter.waitIdle(t)
	if accepted.Load() != 1 || built.Load() != 0 {
		t.Fatalf("%d task runs started and %d direct builds; want one task run and no direct build", accepted.Load(), built.Load())
	}
}

// TestScheduleStarterBuildsWithoutTheTask pins the fallback: a process whose
// task manager cannot run the task builds the timelines itself.
func TestScheduleStarterBuildsWithoutTheTask(t *testing.T) {
	var built atomic.Int32
	starter := NewScheduleStarter(t.Context(), tvOn,
		func() error { return taskmanager.ErrTaskNotFound },
		func(context.Context) error { built.Add(1); return nil })
	starter.Start()
	starter.waitIdle(t)
	if built.Load() != 1 {
		t.Fatalf("%d direct builds, want 1", built.Load())
	}
}

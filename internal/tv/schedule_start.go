package tv

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// scheduleStartTimeout bounds one build the starter runs itself.
const scheduleStartTimeout = 30 * time.Minute

// scheduleStartRetry is how long the starter waits for a run in progress to
// end before it asks for the next one.
const scheduleStartRetry = 5 * time.Second

// ScheduleStarter starts a build of every scheduled channel's timeline off
// the request path: when TV channels are turned on, and when an admin write
// left a channel's timeline for a background run. It runs the schedule task,
// which records the run; a process without the task builds the timelines
// itself.
//
// However often Start is called, at most one build is running or waiting to
// run, and at most one more is owed: a request that arrives while a build
// runs is answered by one build after it, since the running one may already
// have passed the channel that changed. Every build stops when the server
// shuts down, and none starts, or goes on, while TV channels are off.
type ScheduleStarter struct {
	// ctx ends when the server shuts down.
	ctx     context.Context //nolint:containedctx // The starter owns background builds that must stop with the server, not with the request that asked.
	enabled func(context.Context) (bool, error)
	// startTask asks the task manager for a run and returns at once. It
	// answers taskmanager.ErrTaskAlreadyRunning while one is in progress,
	// and any other error when this process cannot run the task. Nil means
	// there is no task manager.
	startTask func() error
	// build builds every timeline in this goroutine.
	build func(context.Context) error
	retry time.Duration

	mu      sync.Mutex
	active  bool
	pending bool
	idle    chan struct{}
}

// NewScheduleStarter starts builds until ctx ends. enabled says whether TV
// channels are on. startTask may be nil; build is what runs without it.
func NewScheduleStarter(ctx context.Context, enabled func(context.Context) (bool, error), startTask func() error, build func(context.Context) error) *ScheduleStarter {
	return &ScheduleStarter{ctx: ctx, enabled: enabled, startTask: startTask, build: build, retry: scheduleStartRetry}
}

// Start asks for a build and returns at once. A nil starter does nothing.
func (s *ScheduleStarter) Start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		s.pending = true
		return
	}
	s.active, s.idle = true, make(chan struct{})
	go s.loop()
}

func (s *ScheduleStarter) loop() {
	for {
		s.pass()
		s.mu.Lock()
		if !s.pending || s.ctx.Err() != nil {
			s.active, s.pending = false, false
			close(s.idle)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// pass gets one build started, or run, for every request made before it
// begins.
func (s *ScheduleStarter) pass() {
	for {
		// Requests up to here are served by this pass, whether it starts a
		// build or finds TV channels off: what such a request was made for
		// is already stored, so the read below sees it. Cleared after that
		// read instead, a request left owed while TV channels are off would
		// start pass after pass with nothing between them.
		s.mu.Lock()
		s.pending = false
		s.mu.Unlock()
		if !s.on() {
			return
		}
		if s.startTask == nil {
			break
		}
		err := s.startTask()
		if err == nil {
			return
		}
		if !errors.Is(err, taskmanager.ErrTaskAlreadyRunning) {
			slog.Debug("TV schedule task not started; building the timelines directly", "component", "tv", "error", err)
			break
		}
		// A run is in progress and may be past the channel that changed:
		// another is started once it has ended.
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(s.retry):
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, scheduleStartTimeout)
	defer cancel()
	if err := s.build(ctx); err != nil && !errors.Is(err, ErrTVDisabled) && s.ctx.Err() == nil {
		slog.Warn("building TV schedules in the background failed", "component", "tv", "error", err)
	}
}

// on reports whether a build may start: the server is up and TV channels
// are turned on.
func (s *ScheduleStarter) on() bool {
	if s.ctx.Err() != nil {
		return false
	}
	on, err := s.enabled(s.ctx)
	if err != nil {
		slog.Warn("TV schedules not built: the TV settings could not be read", "component", "tv", "error", err)
		return false
	}
	return on
}

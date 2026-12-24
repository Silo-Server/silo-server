// Package jobrunner owns the lifecycle mechanics shared by Silo's AI job
// services (subtitle translation/ASR, metadata translation): bounded dispatch
// off a semaphore shared across services, a heartbeat loop that keeps a row
// alive even while the job is queued, a stale-job reaper for rows orphaned by
// a crashed worker, and a per-job cancel registry. The services keep their own
// job tables, validation, and run logic; this package keeps them honest about
// concurrency and crash recovery without copy-pasting the trickiest code.
package jobrunner

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/workmetrics"
)

const (
	// A running job refreshes its heartbeat every HeartbeatInterval; one whose
	// heartbeat has not advanced for StaleJobThreshold is treated as orphaned
	// by a crashed worker and reaped. The margin over HeartbeatInterval avoids
	// reaping a job that is merely mid–LLM-call.
	HeartbeatInterval = 30 * time.Second
	StaleJobThreshold = 2 * time.Minute
	// How often the background reaper scans for orphaned jobs.
	ReaperInterval = time.Minute
)

// ErrJobTerminal is returned by a store only when it confirms that the job
// cannot run anymore. Transient database failures must not use this signal.
var ErrJobTerminal = errors.New("job is terminal")

// Store is the minimal persistence surface the runner needs. Both AI job
// repositories satisfy it.
type Store interface {
	// Heartbeat may return ErrJobTerminal to stop local work. Existing stores
	// that return nil or ordinary errors retain their previous behavior.
	Heartbeat(ctx context.Context, id int64) error
	// ResetStaleJobs marks pending/running jobs whose heartbeat predates
	// `before` as failed with the given message. Returns rows reset.
	ResetStaleJobs(ctx context.Context, before time.Time, message string) (int64, error)
}

// NewSemaphore builds the dispatch semaphore shared across runners, so the
// configured endpoint sees one global bound regardless of job mix. size <= 0
// falls back to 2.
func NewSemaphore(size int) chan struct{} {
	if size <= 0 {
		size = 2
	}
	return make(chan struct{}, size)
}

// Runner executes jobs with bounded concurrency, heartbeats, cancellation,
// and crash recovery. One Runner per job table; the semaphore may be shared
// across Runners.
type Runner struct {
	// baseCtx is the application context; dispatched jobs and the reaper
	// derive from it so they stop when the server shuts down.
	baseCtx context.Context
	sem     chan struct{}
	store   Store
	// label names the job family in log lines ("subtitle ai", "metadata translation").
	label  string
	logger *slog.Logger

	// background is held by the one background job that may wait for, or hold,
	// a slot of sem.
	background chan struct{}

	mu      sync.Mutex
	cancels map[int64]context.CancelFunc
	// promotes holds the background jobs still waiting for their turn. Closing
	// a channel lets its job go ahead.
	promotes map[int64]chan struct{}
	wg       sync.WaitGroup
}

// New wires a runner. A nil appCtx falls back to context.Background(); a nil
// sem gets a private default-size semaphore (used by tests; production passes
// the shared one).
func New(appCtx context.Context, sem chan struct{}, store Store, label string, logger *slog.Logger) *Runner {
	if appCtx == nil {
		appCtx = context.Background()
	}
	if sem == nil {
		sem = NewSemaphore(0)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		baseCtx: appCtx,
		sem:     sem,
		store:   store,
		label:   label,
		logger:  logger,
		cancels: make(map[int64]context.CancelFunc),

		background: make(chan struct{}, 1),
		promotes:   make(map[int64]chan struct{}),
	}
}

// Recover clears jobs orphaned by a crashed worker and starts a background
// reaper that keeps doing so. Reaping is heartbeat-based (not "every active
// job"), so it is safe when multiple instances share one database: a job
// still being heartbeat-updated by a live worker is never reset. Call once at
// startup; jobs and the reaper derive from the application context, so they
// stop on shutdown. table is the job table, whose pending and running rows are
// the ones a reaper can find stale.
func (r *Runner) Recover(queues *workpoll.Poller, table string) {
	r.reapStaleJobs()
	go r.reaperLoop(queues.Watch(workpoll.Queue{
		Name:    table,
		HasWork: `EXISTS (SELECT 1 FROM ` + table + ` WHERE status IN ('pending', 'running'))`,
		Every:   ReaperInterval,
	}))
}

func (r *Runner) reaperLoop(active workpoll.Signal) {
	for {
		select {
		case <-r.baseCtx.Done():
			return
		case <-active.C:
		case <-time.After(active.Interval):
		}
		r.reapStaleJobs()
	}
}

// InterruptedMessage is the error message a reaped job is failed with.
const InterruptedMessage = "interrupted by server restart"

func (r *Runner) reapStaleJobs() {
	before := time.Now().Add(-StaleJobThreshold)
	n, err := r.store.ResetStaleJobs(context.WithoutCancel(r.baseCtx), before, InterruptedMessage)
	if err != nil {
		r.logger.Warn("failed to reset stale jobs", "jobs", r.label, "error", err)
		return
	}
	if n > 0 {
		workmetrics.Recovered("ai", n)
		r.logger.Info("reset stale jobs", "jobs", r.label, "count", n)
	}
}

// Dispatch launches a bounded background goroutine for job id. run executes
// once a semaphore slot is acquired; onAbort runs instead if the job is
// cancelled (user cancel or shutdown) while still waiting for a slot. Both
// receive a context derived from the application context that is cancelled by
// Cancel(id) or server shutdown.
func (r *Runner) Dispatch(id int64, run func(ctx context.Context), onAbort func(ctx context.Context)) {
	r.dispatch(id, nil, run, onAbort)
}

// DispatchBackground is Dispatch for a job nobody is waiting for. The runner's
// background jobs queue for a slot one at a time, so however many there are, a
// job someone asked for waits behind one of them at most.
func (r *Runner) DispatchBackground(id int64, run func(ctx context.Context), onAbort func(ctx context.Context)) {
	r.dispatch(id, make(chan struct{}), run, onAbort)
}

// Promote stops a background job from waiting for the ones before it, because
// someone asked for it now. It does nothing for any other job.
func (r *Runner) Promote(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if promote, ok := r.promotes[id]; ok {
		close(promote)
		delete(r.promotes, id)
	}
}

// awaitBackgroundTurn returns once a background job may queue for a slot: at
// its turn, when promoted, or when ctx ends. done gives the turn back.
func (r *Runner) awaitBackgroundTurn(ctx context.Context, id int64, promote chan struct{}) (done func()) {
	defer func() {
		r.mu.Lock()
		delete(r.promotes, id)
		r.mu.Unlock()
	}()
	select {
	case r.background <- struct{}{}:
		return func() { <-r.background }
	case <-promote:
	case <-ctx.Done():
	}
	return func() {}
}

// dispatch runs a background job when promote is set.
func (r *Runner) dispatch(id int64, promote chan struct{}, run func(ctx context.Context), onAbort func(ctx context.Context)) {
	queuedAt := time.Now()
	runCtx, cancel := context.WithCancel(r.baseCtx)
	r.mu.Lock()
	r.cancels[id] = cancel
	if promote != nil {
		r.promotes[id] = promote
	}
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			delete(r.cancels, id)
			r.mu.Unlock()
			cancel()
		}()

		// Heartbeat for the whole lifetime — crucially including while queued
		// behind the semaphore — so the stale-job reaper never reaps a job that
		// is alive but merely waiting for a slot (which would otherwise mark it
		// failed and let it resurrect itself on acquire, or admit a duplicate).
		stopHeartbeat := make(chan struct{})
		defer close(stopHeartbeat)
		go r.heartbeatLoop(runCtx, id, stopHeartbeat, cancel)

		if promote != nil {
			defer r.awaitBackgroundTurn(runCtx, id, promote)()
		}
		select {
		case r.sem <- struct{}{}:
		case <-runCtx.Done():
			if onAbort != nil {
				onAbort(context.WithoutCancel(runCtx))
			}
			return
		}
		jobSlot := &slot{sem: r.sem, held: true}
		defer func() {
			if jobSlot.held {
				<-r.sem
			}
		}()
		jobCtx := context.WithValue(runCtx, slotKey{}, jobSlot)

		// A terminal signal or local cancellation can race semaphore admission.
		if jobCtx.Err() != nil {
			if onAbort != nil {
				onAbort(context.WithoutCancel(jobCtx))
			}
			return
		}
		workload := "ai"
		switch r.label {
		case "subtitle ai":
			workload = "subtitles"
		case "metadata translation":
			workload = "metadata"
		}
		jobCtx, observation := workmetrics.Start(jobCtx, workload, queuedAt)
		defer observation.Finish("unknown")
		workmetrics.Do(jobCtx, run)
	}()
}

type slotKey struct{}

// slot is the semaphore slot a dispatched job holds; only that job's
// goroutine touches it.
type slot struct {
	sem  chan struct{}
	held bool
}

// Yield gives up the semaphore slot of the job running in ctx and queues for
// it again, so jobs waiting on the shared bound can start between the units of
// a long job. Waiting senders are admitted in order, so a job that was queued
// runs before the yielding job gets its slot back. It returns ctx's error when
// ctx ends first; the job must then stop. Outside a dispatched job it only
// reports ctx's error.
func Yield(ctx context.Context) error {
	s, _ := ctx.Value(slotKey{}).(*slot)
	if s == nil || !s.held {
		return ctx.Err()
	}
	<-s.sem
	s.held = false
	select {
	case s.sem <- struct{}{}:
		s.held = true
		// Both cases may be ready; a canceled job must still stop.
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Cancel cancels the in-flight goroutine for id, returning false when none is
// registered (job on another node, or never dispatched) so the caller can
// fall back to a best-effort terminal transition in the database.
func (r *Runner) Cancel(id int64) bool {
	r.mu.Lock()
	cancel := r.cancels[id]
	r.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// heartbeatLoop keeps a job's heartbeat_at fresh until the job ends or the
// context is cancelled, so the stale-job reaper only ever reaps jobs orphaned
// by a crashed worker.
func (r *Runner) heartbeatLoop(ctx context.Context, jobID int64, stop <-chan struct{}, cancel context.CancelFunc) {
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !r.refreshHeartbeat(ctx, jobID, cancel) {
				return
			}
		}
	}
}

// refreshHeartbeat distinguishes a confirmed terminal state from an unavailable
// database. Publication still needs its own transaction fence; cancellation of
// a Go context cannot revoke side effects in another service.
func (r *Runner) refreshHeartbeat(ctx context.Context, jobID int64, cancel context.CancelFunc) bool {
	if errors.Is(r.store.Heartbeat(context.WithoutCancel(ctx), jobID), ErrJobTerminal) {
		cancel()
		return false
	}
	return true
}

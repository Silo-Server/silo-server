package livetv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// JobRetention is how long a finished job stays readable.
const JobRetention = time.Hour

// JobOutcome is what a job's work reports when it succeeds.
type JobOutcome struct {
	Refresh *RefreshResult
	Publish *PublishResult
	// Held is a refresh the shrink gate held: nothing it read was applied.
	Held *HeldError
}

// Jobs runs the refreshes an administrator or a schedule starts, and keeps
// each readable until JobRetention after it finished. Both the source part
// and the guide part start their jobs here, and the one job route reads
// here, so neither part has to know the other's jobs.
type Jobs interface {
	// Start runs work in the background and answers its job at once; a job
	// past how many of its kind run at once (jobSlots) stays queued. While
	// a job of the same kind and target is queued or running, it answers
	// that job and starts nothing. work returns its outcome, or an error:
	// a *RefreshError gives the failure code an administrator is shown, and
	// any other error is recorded as FailureUnreachable and never shown.
	Start(kind JobKind, targetID string, work func(context.Context) (JobOutcome, error)) Job
	// StartForced is Start for a forced refresh (Job.Forced): it answers
	// only a queued or running forced job of the same kind and target, never
	// an unforced one, whose read may be past the gate already.
	StartForced(kind JobKind, targetID string, work func(context.Context) (JobOutcome, error)) Job
	// StartSource coalesces lineup refreshes only within the configuration
	// generation they will read. The job still names the source by ID.
	StartSource(target SourceRef, forced bool, work func(context.Context) (JobOutcome, error)) Job
	// Get answers a job; ErrNotFound for one that never was or was dropped.
	Get(id string) (Job, error)
	// Close stops accepting jobs, cancels the running ones and waits.
	Close(ctx context.Context) error
}

// RefreshError is a refresh that could not read its source, with the code
// that says why (FailureDenied and the like). It carries no text from the
// source.
type RefreshError struct{ Code string }

func (e *RefreshError) Error() string { return "livetv: refresh failed: " + e.Code }

// jobSlots is how many jobs of a kind run at once; the others stay queued.
//
// A source refresh holds its document while it reads it, up to
// MaxPlaylistBytes. A guide refresh holds the programs of the guide channels
// the lineup maps until it publishes them, up to about half a gibibyte for a
// document at the bounds.
var jobSlots = map[JobKind]int{JobSourceRefresh: 20, JobGuideRefresh: 1}

// MemoryJobs is Jobs in process memory: the one implementation, used on a
// single server and on several alike, since a job is read from the server
// that runs it (the admin interface polls the job it was just answered).
type MemoryJobs struct {
	now func() time.Time

	// slots has a place for each job of a kind that runs.
	slots map[JobKind]chan struct{}

	mu     sync.Mutex
	jobs   map[string]*Job
	closed bool
	cancel context.CancelFunc
	// ctx is what every job's work runs under: it outlives the request
	// that started the job and ends when the server does.
	ctx context.Context //nolint:containedctx // the runner's own lifetime, not a request's
	wg  sync.WaitGroup
}

// NewMemoryJobs returns a Jobs whose work runs until ctx ends or Close.
func NewMemoryJobs(ctx context.Context) *MemoryJobs {
	ctx, cancel := context.WithCancel(ctx)
	slots := make(map[JobKind]chan struct{}, len(jobSlots))
	for kind, n := range jobSlots {
		slots[kind] = make(chan struct{}, n)
	}
	return &MemoryJobs{now: time.Now, slots: slots, jobs: map[string]*Job{}, ctx: ctx, cancel: cancel}
}

func (j *MemoryJobs) Start(kind JobKind, targetID string, work func(context.Context) (JobOutcome, error)) Job {
	return j.start(kind, SourceRef{ID: targetID}, false, work)
}

func (j *MemoryJobs) StartForced(kind JobKind, targetID string, work func(context.Context) (JobOutcome, error)) Job {
	return j.start(kind, SourceRef{ID: targetID}, true, work)
}

func (j *MemoryJobs) StartSource(target SourceRef, forced bool, work func(context.Context) (JobOutcome, error)) Job {
	return j.start(JobSourceRefresh, target, forced, work)
}

// start is Start, or StartForced when forced. An unforced request answers
// any job of the kind and target running, forced or not.
func (j *MemoryJobs) start(kind JobKind, target SourceRef, forced bool, work func(context.Context) (JobOutcome, error)) Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := j.now()
	for id, job := range j.jobs {
		switch {
		case job.FinishedAt != nil && now.Sub(*job.FinishedAt) > JobRetention:
			delete(j.jobs, id)
		case job.FinishedAt == nil && job.Kind == kind && job.TargetID == target.ID && job.generation == target.ConfigGeneration && (job.Forced || !forced):
			return *job
		}
	}
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	job := &Job{ID: hex.EncodeToString(raw[:]), Kind: kind, TargetID: target.ID, generation: target.ConfigGeneration, Forced: forced, State: JobQueued, CreatedAt: now}
	if j.closed {
		job.State, job.FailureCode, job.FinishedAt = JobFailed, FailureUnreachable, &now
		return *job
	}
	j.jobs[job.ID] = job
	j.wg.Go(func() {
		outcome, err := j.run(job.ID, kind, work)
		j.set(job.ID, func(job *Job) {
			finished := j.now()
			job.FinishedAt = &finished
			if err == nil {
				job.State, job.Refresh, job.Publish, job.Held = JobSucceeded, outcome.Refresh, outcome.Publish, outcome.Held
				return
			}
			job.State, job.FailureCode = JobFailed, FailureUnreachable
			if failure, ok := errors.AsType[*RefreshError](err); ok {
				job.FailureCode = failure.Code
			}
		})
	})
	return *job
}

// run runs work once a slot of its kind is free, or fails when it waits for
// one and the server stops. The job is running only from then on: a queued job has read
// nothing yet, which GuideRequests relies on.
func (j *MemoryJobs) run(id string, kind JobKind, work func(context.Context) (JobOutcome, error)) (JobOutcome, error) {
	select {
	case j.slots[kind] <- struct{}{}:
	default:
		select {
		case j.slots[kind] <- struct{}{}:
		case <-j.ctx.Done():
			return JobOutcome{}, j.ctx.Err()
		}
	}
	defer func() { <-j.slots[kind] }()
	j.set(id, func(job *Job) { job.State = JobRunning })
	return work(j.ctx)
}

func (j *MemoryJobs) set(id string, change func(*Job)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job, ok := j.jobs[id]; ok {
		change(job)
	}
}

func (j *MemoryJobs) Get(id string) (Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job, ok := j.jobs[id]
	if !ok {
		return Job{}, ErrNotFound
	}
	if job.FinishedAt != nil && j.now().Sub(*job.FinishedAt) > JobRetention {
		delete(j.jobs, id)
		return Job{}, ErrNotFound
	}
	return *job, nil
}

func (j *MemoryJobs) Close(ctx context.Context) error {
	j.mu.Lock()
	j.closed = true
	j.mu.Unlock()
	j.cancel()
	done := make(chan struct{})
	go func() { j.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

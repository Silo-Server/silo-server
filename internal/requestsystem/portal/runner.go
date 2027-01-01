package portal

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

const (
	// tick is how often each server looks for work. A look with nothing to do
	// is three indexed queries.
	tick = 5 * time.Second
	// describeEvery is how often the active plugin is asked what it offers.
	// A change of its settings makes it be asked on the next look.
	describeEvery = 5 * time.Minute
	// describeRetry spaces those looks for a plugin that does not answer.
	describeRetry = time.Minute
	// handleTimeout bounds one call that hands the plugin work.
	handleTimeout = 2 * time.Minute

	minBackoff = 5 * time.Second
	maxBackoff = 5 * time.Minute
)

// Due hands out requests whose time has come. *requestsystem.Store implements
// it.
type Due interface {
	DeliverDue(ctx context.Context, owner requestsystem.Owner, plugin requestsystem.Plugin, timeout time.Duration) (int, error)
}

// Events delivers what changed around the requests. *events.Outbox implements
// it, with Open as its own type.
type Events interface {
	KeepOnly(ctx context.Context, active *requestsystem.Owner) error
	Deliver(ctx context.Context, owner requestsystem.Owner, open func(context.Context) (requestsystem.Plugin, error), timeout time.Duration) (int, error)
}

// Library notices what changed in the library. *library.Watcher implements it.
type Library interface {
	Sweep(ctx context.Context, owner requestsystem.Owner) (int, error)
}

// Runner gives the active plugin its work. Every server runs one; the stores
// see to it that each piece of work goes to one of them.
type Runner struct {
	systems interface {
		Systems
		UseInstalled(ctx context.Context) error
		Refresh(ctx context.Context) error
		Changed(ctx context.Context) (bool, error)
	}
	due        Due
	events     Events
	library    Library
	sweepEvery time.Duration
	wake       chan struct{}

	owner requestsystem.Owner // active at the last look

	// A plugin that does not answer is left alone for longer each time.
	backoff time.Duration
	resume  time.Time
	failing bool // already logged

	askAgain time.Time // no look for changed settings before this
}

// NewRunner builds the runner.
func NewRunner(manager *Manager, due Due, events Events, library Library, sweepEvery time.Duration) *Runner {
	return &Runner{systems: manager, due: due, events: events, library: library, sweepEvery: sweepEvery, wake: make(chan struct{}, 1)}
}

// Wake looks for work now. A person who just asked for something should not
// wait for the next tick.
func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run works until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	look, sweep, describe := time.NewTicker(tick), time.NewTicker(r.sweepEvery), time.NewTicker(describeEvery)
	defer look.Stop()
	defer sweep.Stop()
	defer describe.Stop()
	r.describe(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
			r.notice(ctx)
			r.work(ctx)
		case <-r.wake:
			r.work(ctx)
		case <-sweep.C:
			r.sweep(ctx)
		case <-describe.C:
			r.describe(ctx)
		}
	}
}

func (r *Runner) active(ctx context.Context) *System {
	system, err := r.systems.Active(ctx)
	if err != nil {
		r.report(ctx, "reading the active request system", err)
		return nil
	}
	var owner *requestsystem.Owner
	var active requestsystem.Owner // names no plugin
	if system != nil {
		owner, active = &system.Owner, system.Owner
	}
	if active != r.owner {
		// The failures of the last system are not this one's.
		r.owner, r.failing = active, false
		r.backoff, r.resume, r.askAgain = 0, time.Time{}, time.Time{}
	}
	if err := r.events.KeepOnly(ctx, owner); err != nil {
		r.report(ctx, "forgetting inactive request systems", err)
	}
	return system
}

// work hands over what is due, one batch of requests at a time: with more
// waiting it looks again, so that a long queue holds up neither events nor a
// change of the active system. A plugin that is not set up is not called: it
// could do nothing with a request.
func (r *Runner) work(ctx context.Context) {
	system := r.active(ctx)
	if system == nil || !system.Ready || time.Now().Before(r.resume) {
		return
	}
	open := func(ctx context.Context) (requestsystem.Plugin, error) { return r.systems.Plugin(ctx, system.Owner) }
	// The outbox keeps its own count of the plugin's failures.
	if _, err := r.events.Deliver(ctx, system.Owner, open, handleTimeout); err != nil {
		r.report(ctx, "delivering request events", err)
	}
	// Started only when needed: an idle server has no plugin running.
	handed, err := r.due.DeliverDue(ctx, system.Owner, &lazyPlugin{open: open}, handleTimeout)
	if err != nil {
		r.backoff = min(max(r.backoff*2, minBackoff), maxBackoff)
		r.resume = time.Now().Add(r.backoff)
		r.report(ctx, "handing over due requests", err)
		return
	}
	r.backoff, r.failing = 0, false
	if handed > 0 {
		r.Wake()
	}
}

func (r *Runner) sweep(ctx context.Context) {
	system := r.active(ctx)
	if system == nil {
		return
	}
	changed, err := r.library.Sweep(ctx, system.Owner)
	if err != nil {
		r.report(ctx, "comparing requests with the library", err)
	}
	if changed > 0 {
		r.Wake()
	}
}

func (r *Runner) describe(ctx context.Context) {
	if err := r.systems.Refresh(ctx); err != nil {
		r.askAgain = time.Now().Add(describeRetry)
		r.report(ctx, "asking the request system what it offers", err)
	}
}

// notice starts a newly installed request system where none was used, and asks
// again soon after an administrator changed the plugin's settings, updated it
// or turned it back on. They are waiting for it to be ready.
func (r *Runner) notice(ctx context.Context) {
	if time.Now().Before(r.askAgain) {
		return
	}
	if err := r.systems.UseInstalled(ctx); err != nil {
		r.askAgain = time.Now().Add(describeRetry)
		r.report(ctx, "starting the installed request system", err)
		return
	}
	changed, err := r.systems.Changed(ctx)
	if err != nil {
		r.askAgain = time.Now().Add(describeRetry)
		r.report(ctx, "looking for changed settings", err)
	} else if changed {
		r.describe(ctx)
	}
}

// report logs the first of a row of failures as a warning. The rest repeat it.
func (r *Runner) report(ctx context.Context, doing string, err error) {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	level := slog.LevelWarn
	if r.failing {
		level = slog.LevelDebug
	}
	r.failing = true
	slog.Log(ctx, level, "request system: work failed", "component", "requests", "doing", doing, "retry_in", r.backoff, "error", logredact.ErrorText(err))
}

package portal

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// day records when the runner did what.
type day struct {
	mu sync.Mutex

	start    time.Time
	log      []string
	system   *System
	changed  bool
	due      int                       // requests that wait to be handed over
	handed   func(requestsystem.Owner) // runs with each of them
	dueErr   error
	describe error
}

func (d *day) note(what string) { d.log = append(d.log, time.Since(d.start).String()+" "+what) }

// set changes what the runner finds from now on.
func (d *day) set(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

func (d *day) times(what string) (at []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, line := range d.log {
		if when, did, _ := cut(line); did == what {
			at = append(at, when)
		}
	}
	return at
}

func cut(line string) (string, string, bool) {
	for i := range line {
		if line[i] == ' ' {
			return line[:i], line[i+1:], true
		}
	}
	return line, "", false
}

func (d *day) Active(context.Context) (*System, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.system == nil {
		return nil, nil
	}
	system := *d.system
	return &system, nil
}
func (d *day) Plugin(context.Context, requestsystem.Owner) (requestsystem.Plugin, error) {
	return nil, errors.New("not used")
}
func (d *day) Changed(context.Context) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changed, nil
}
func (d *day) UseInstalled(context.Context) error { return nil }
func (d *day) Refresh(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.note("describe")
	if d.describe == nil {
		d.changed = false
	}
	return d.describe
}
func (d *day) KeepOnly(context.Context, *requestsystem.Owner) error { return nil }
func (d *day) Deliver(context.Context, requestsystem.Owner, func(context.Context) (requestsystem.Plugin, error), time.Duration) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.note("events")
	return 0, nil
}
func (d *day) Sweep(context.Context, requestsystem.Owner) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.note("sweep")
	return 0, nil
}
func (d *day) DeliverDue(_ context.Context, owner requestsystem.Owner, _ requestsystem.Plugin, _ bool, _ time.Duration) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.note("due")
	if d.handed != nil {
		d.handed(owner)
	}
	if d.dueErr != nil {
		return 0, d.dueErr
	}
	n := min(d.due, 1)
	d.due -= n
	return n, nil
}

func ready() *System {
	return &System{Owner: requestsystem.Owner{PluginID: "p", CapabilityID: "requests"}, Ready: true}
}

func live(t *testing.T, d *day, then func(r *Runner)) {
	synctest.Test(t, func(t *testing.T) {
		d.start = time.Now()
		r := &Runner{systems: d, due: d, events: d, library: d, sweepEvery: time.Minute, wake: make(chan struct{}, 1)}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		synctest.Wait()
		then(r)
		stop()
		<-done
	})
}

func pass(d time.Duration) {
	time.Sleep(d) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
	synctest.Wait()
}

// A person who asks does not wait for the next look, and a long queue does not
// wait for one either.
func TestRunnerWorksAtOnce(t *testing.T) {
	const waiting = 12
	d := &day{system: ready(), due: waiting}
	live(t, d, func(r *Runner) {
		pass(time.Second)
		r.Wake()
		pass(0)
		if got := len(d.times("due")); got != waiting+1 { // the last finds nothing
			t.Fatalf("%d calls for %d requests after the wake", got, waiting)
		}
		if got := len(d.times("events")); got != waiting+1 {
			t.Fatalf("events looked at %d times, want between the batches of a long queue", got)
		}
	})
}

// Once an administrator chose another system, the last one gets no more of a
// long queue, and the new one does not wait for what the last one did wrong.
func TestRunnerFollowsASwitch(t *testing.T) {
	d := &day{system: ready(), due: 12}
	old, next := d.system.Owner, requestsystem.Owner{PluginID: "next", CapabilityID: "requests"}
	got := map[requestsystem.Owner]int{}
	d.handed = func(owner requestsystem.Owner) {
		if got[owner]++; got[old] == 3 {
			d.system.Owner = next
		}
	}
	live(t, d, func(r *Runner) {
		r.Wake()
		pass(0)
		if got[old] != 3 || got[next] == 0 {
			t.Fatalf("batches by plugin %v, want 3 for the one that was active", got)
		}
		d.set(func() { d.dueErr = errors.New("it crashed") })
		pass(10 * time.Minute)
		d.set(func() { d.dueErr, d.system.Owner, d.handed = nil, old, nil })
		before := len(d.times("due"))
		pass(tick)
		if len(d.times("due")) == before {
			t.Fatal("a plugin that never failed waited for one that did")
		}
	})
}

// Without a plugin that is ready nothing is handed over, and the library is
// still followed for one that will be.
func TestRunnerWithoutAReadyPlugin(t *testing.T) {
	d := &day{}
	live(t, d, func(*Runner) {
		pass(2*time.Minute + time.Second)
		if len(d.times("due"))+len(d.times("events"))+len(d.times("sweep")) != 0 {
			t.Fatalf("work without a request system: %q", d.log)
		}
		d.set(func() { d.system = ready(); d.system.Ready = false })
		pass(time.Minute)
		if len(d.times("due")) != 0 || len(d.times("sweep")) != 1 {
			t.Fatalf("a plugin that is not set up got %q", d.log)
		}
	})
}

// A failing plugin is left alone for longer each time, up to a bound.
func TestRunnerBacksOff(t *testing.T) {
	d := &day{system: ready(), dueErr: errors.New("it crashed")}
	live(t, d, func(*Runner) {
		pass(time.Hour)
		at := d.times("due")
		if len(at) < 10 || len(at) > 20 {
			t.Fatalf("a broken plugin was called %d times in an hour: %q", len(at), at)
		}
		d.set(func() { d.dueErr = nil })
		pass(maxBackoff + tick)
		before := len(d.times("due"))
		pass(time.Minute)
		if got := len(d.times("due")) - before; got != 12 {
			t.Fatalf("after it recovered it was called %d times in a minute, want 12", got)
		}
	})
}

// Changed settings are picked up on the next look, and a plugin that does not
// answer is not started again every few seconds.
func TestRunnerNoticesChangedSettings(t *testing.T) {
	d := &day{system: ready()}
	live(t, d, func(*Runner) {
		pass(time.Second)
		d.set(func() { d.changed = true })
		pass(tick)
		if at := d.times("describe"); !slices.Equal(at, []string{"0s", "5s"}) {
			t.Fatalf("asked at %q", at)
		}
		d.set(func() { d.changed, d.describe = true, errors.New("it crashed") })
		pass(2 * time.Minute)
		if got := len(d.times("describe")) - 2; got != 2 {
			t.Fatalf("a plugin that does not answer was asked %d times in two minutes", got)
		}
	})
}

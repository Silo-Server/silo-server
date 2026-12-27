package hub

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

func resting(err error) bool {
	cooling, ok := errors.AsType[*CooldownError](err)
	return ok && errors.Is(err, livetv.ErrUpstreamUnavailable) && cooling.RetryAfter() > 0
}

// fails starts the channel and ends its rendition with err once it runs.
func fails(t *testing.T, f *fixture, p *packager, session, channel, source string, err error) {
	t.Helper()
	f.mustJoin(t, session, channel, source, "")
	(<-p.made).end(err)
	<-f.ended
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
}

// clock is a cooldown clock a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestAChannelRestsAfterItsPackagerFailed: after its packager failed, a
// channel's next start is refused with when to try again, for a period that
// doubles with each failure; once it is over the channel starts.
func TestAChannelRestsAfterItsPackagerFailed(t *testing.T) {
	c := newClock()
	f := newFixture(t, Config{CooldownBase: 30 * time.Second, CooldownMax: 10 * time.Minute, Now: c.Now})
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	_, err := f.join(t, "s2", "c1", source, "")
	if cooling, ok := errors.AsType[*CooldownError](err); !resting(err) || !ok || cooling.RetryAfter() != 30*time.Second {
		t.Fatalf("a start just after the failure: %v", err)
	}
	if _, err := f.join(t, "s3", "c2", source, ""); err != nil {
		t.Fatalf("another channel of the source: %v", err)
	}
	<-p.made
	_ = f.hub.Leave(t.Context(), "s3")
	c.advance(31 * time.Second)
	fails(t, f, p, "s4", "c1", source, livetv.ErrPackagerFailed)
	c.advance(59 * time.Second)
	if _, err := f.join(t, "s5", "c1", source, ""); !resting(err) {
		t.Fatalf("within the doubled rest: %v", err)
	}
	c.advance(2 * time.Second)
	f.mustJoin(t, "s6", "c1", source, "")
}

// TestARefreshEndsARest: a successful refresh of the channel's source after
// the failure lets it start at once; a refresh that failed does not.
func TestARefreshEndsARest(t *testing.T) {
	c := newClock()
	f := newFixture(t, Config{Now: c.Now})
	f.sources.Now = c.Now
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	c.advance(time.Second)
	if err := f.sources.RecordFailure(context.Background(), source, livetv.FailureUnreachable); err != nil {
		t.Fatal(err)
	}
	if _, err := f.join(t, "s2", "c1", source, ""); !resting(err) {
		t.Fatalf("after a failed refresh: %v", err)
	}
	if _, err := f.sources.ApplyLineup(context.Background(), source, 0, livetv.Lineup{}); err != nil {
		t.Fatal(err)
	}
	f.mustJoin(t, "s3", "c1", source, "")
}

// An answer that may pass, a finished clip in the channel's place say, is not
// remembered for a day: the channel rests, longer each time, and an
// administrator who refreshes its source ends the rest.
func TestAChannelRestsAfterAnAnswerThatMayPass(t *testing.T) {
	c := newClock()
	f := newFixture(t, Config{Now: c.Now})
	f.sources.Now = c.Now
	_, marks := withPackager(f)
	source := f.source(t, 1)
	plays := f.parts.Feeder
	f.parts.Feeder = &livetvfake.Feeder{Err: livetv.ErrStreamUnreadable}
	for _, rest := range []time.Duration{CooldownBase, 2 * CooldownBase} {
		if _, err := f.join(t, "s1", "c1", source, ""); !errors.Is(err, livetv.ErrUpstreamUnavailable) || resting(err) {
			t.Fatalf("a start that is dialed: %v", err)
		}
		c.advance(rest - time.Second)
		if _, err := f.join(t, "s2", "c1", source, ""); !resting(err) {
			t.Fatalf("a start %v later: %v", rest-time.Second, err)
		}
		c.advance(2 * time.Second)
	}
	if _, err := f.join(t, "s3", "c1", source, ""); resting(err) || marks.marked("c1") {
		t.Fatalf("after the rests: %v, marked %v", err, marks.marked("c1"))
	}
	f.parts.Feeder = plays
	c.advance(time.Second)
	if _, err := f.sources.ApplyLineup(context.Background(), source, 0, livetv.Lineup{}); err != nil {
		t.Fatal(err)
	}
	f.mustJoin(t, "s4", "c1", source, "")
}

// TestAnUnsafeCopyNeverRestsTheChannel: a copy the packager finds unsafe
// tells the planner and ends with ErrStreamChanged, as hls does. Whether
// that comes before the rendition is ready or after, the ingest plans
// again, the planner now says transcode, and the channel does not rest.
func TestAnUnsafeCopyNeverRestsTheChannel(t *testing.T) {
	for _, beforeReady := range []bool{true, false} {
		t.Run(map[bool]string{true: "before ready", false: "after ready"}[beforeReady], func(t *testing.T) {
			f := newFixture(t, Config{})
			planner := hls.NewPlanner()
			f.parts.Planner = planner
			p, _ := withPackager(f)
			p.holdReady = true
			source := f.source(t, 1)
			unsafe := func(r *rendition) *rendition {
				if !r.plan.VideoCopy {
					t.Error("the first plan was not a copy")
				}
				planner.UnsafeBecause(r.info, "")
				r.end(livetv.ErrStreamChanged)
				next := <-p.made
				if next.plan.VideoCopy {
					t.Error("planned again as a copy")
				}
				next.makeReady()
				return next
			}
			first := make(chan *rendition, 1)
			go func() {
				r := <-p.made
				if beforeReady {
					unsafe(r)
				} else {
					r.makeReady()
				}
				first <- r
			}()
			f.mustJoin(t, "s1", "c1", source, "")
			if r := <-first; !beforeReady {
				unsafe(r)
			}
			waitFor(t, func() bool { return p.count() == 2 })
			if !f.hub.IsAttached("s1") {
				t.Fatal("the viewer lost the channel")
			}
			f.hub.mu.Lock()
			rests := len(f.hub.cooldowns)
			f.hub.mu.Unlock()
			if rests != 0 {
				t.Fatal("a copy found unsafe rested the channel")
			}
			if err := f.hub.EndChannel(context.Background(), "c1"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
			go func() { (<-p.made).makeReady() }()
			f.mustJoin(t, "s2", "c1", source, "")
		})
	}
}

// TestWhatMakesAChannelRest: a stream that changes past the replan limit,
// and a start whose packager fails before it is ready, rest the channel as
// a packager that failed while running does; a full scratch space does not,
// being the server's state and not the channel's.
func TestWhatMakesAChannelRest(t *testing.T) {
	t.Run("replan limit", func(t *testing.T) {
		f := newFixture(t, Config{})
		p, _ := withPackager(f)
		source := f.source(t, 1)
		f.mustJoin(t, "s1", "c1", source, "")
		for range maxReplans + 1 {
			(<-p.made).end(livetv.ErrStreamChanged)
		}
		<-f.ended
		waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
		if _, err := f.join(t, "s2", "c1", source, ""); !resting(err) {
			t.Fatalf("after the replan limit: %v", err)
		}
	})
	t.Run("failed before ready", func(t *testing.T) {
		f := newFixture(t, Config{})
		p, _ := withPackager(f)
		p.holdReady = true
		source := f.source(t, 1)
		go func() { (<-p.made).end(livetv.ErrPackagerFailed) }()
		if _, err := f.join(t, "s1", "c1", source, ""); !errors.Is(err, livetv.ErrUpstreamUnavailable) || resting(err) {
			t.Fatalf("the failed start: %v", err)
		}
		if _, err := f.join(t, "s2", "c1", source, ""); !resting(err) {
			t.Fatalf("the next start: %v", err)
		}
	})
	t.Run("scratch full", func(t *testing.T) {
		f := newFixture(t, Config{})
		p, _ := withPackager(f)
		source := f.source(t, 1)
		fails(t, f, p, "s1", "c1", source, livetv.ErrScratchFull)
		f.mustJoin(t, "s2", "c1", source, "")
	})
}

// TestARedialedSourceIsNotCycling: each redial of a source that drops
// gives the packager a clock jump and so a new epoch. Those epochs are the
// source's, not a failing packager's: they do not count against
// MaxEpochsPerHour, and the epochs no redial explains still do.
func TestARedialedSourceIsNotCycling(t *testing.T) {
	f := newFixture(t, Config{EpochCheck: time.Millisecond, MaxEpochsPerHour: 2})
	f.feeder.redial = make(chan chan struct{})
	p, _ := withPackager(f)
	source := f.source(t, 1)
	f.mustJoin(t, "s1", "c1", source, "")
	r := <-p.made
	checks := func(n int64) {
		t.Helper()
		from := f.hub.epochChecks.Load()
		waitFor(t, func() bool { return f.hub.epochChecks.Load() >= from+n })
	}
	for range 4 {
		ack := make(chan struct{})
		f.feeder.redial <- ack
		<-ack
		r.restarts.Add(1)
	}
	checks(2)
	if !f.hub.IsAttached("s1") {
		t.Fatal("a source redialed four times ended as a failing packager")
	}
	r.restarts.Add(3) // three epochs no redial explains: past the limit
	if call := <-f.ended; call.reason != livetv.EndIngestEnded {
		t.Fatalf("told %+v", call)
	}
}

// TestASlowlyCyclingPackagerEnds: a rendition that restarts more often than
// MaxEpochsPerHour ends its ingest, and the channel rests.
func TestASlowlyCyclingPackagerEnds(t *testing.T) {
	f := newFixture(t, Config{EpochCheck: time.Millisecond, MaxEpochsPerHour: 2})
	p, _ := withPackager(f)
	source := f.source(t, 1)
	f.mustJoin(t, "s1", "c1", source, "")
	r := <-p.made
	checks := func(n int64) {
		t.Helper()
		from := f.hub.epochChecks.Load()
		waitFor(t, func() bool { return f.hub.epochChecks.Load() >= from+n })
	}
	checks(1) // the count has its starting point
	r.restarts.Store(2)
	checks(2)
	if !f.hub.IsAttached("s1") {
		t.Fatal("an ingest at the limit ended")
	}
	r.restarts.Store(3)
	if call := <-f.ended; call.reason != livetv.EndIngestEnded {
		t.Fatalf("told %+v", call)
	}
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
	if _, err := f.join(t, "s2", "c1", source, ""); !resting(err) {
		t.Fatalf("after the cycling ended: %v", err)
	}
}

// TestAPlanMadeAgainIsNoRestart: a rendition planned again numbers its
// epochs on from the one before; its first epoch is not counted against
// MaxEpochsPerHour, only the restarts that follow. Nor are the numbers the
// copy's epochs begin at.
func TestAPlanMadeAgainIsNoRestart(t *testing.T) {
	for output, caps := range map[livetv.Output]livetv.ClientCapabilities{livetv.OutputCommon: {}, livetv.OutputHEVC: takesHEVC} {
		t.Run(string(output), func(t *testing.T) { aPlanMadeAgainIsNoRestart(t, caps) })
	}
}

func aPlanMadeAgainIsNoRestart(t *testing.T, caps livetv.ClientCapabilities) {
	f := newHEVCFixture(t, Config{EpochCheck: time.Millisecond, MaxEpochsPerHour: 2})
	p := f.p
	f.watch(t, "s1", caps)
	first := <-p.made
	checks := func(n int64) {
		t.Helper()
		from := f.hub.epochChecks.Load()
		waitFor(t, func() bool { return f.hub.epochChecks.Load() >= from+n })
	}
	checks(1)
	first.restarts.Store(2) // epoch 3, two restarts: at the limit
	checks(2)
	first.end(livetv.ErrStreamChanged)
	second := <-p.made // numbers on: epoch 4
	checks(3)
	if !f.hub.IsAttached("s1") {
		t.Fatal("a plan made again was counted as restarts")
	}
	// The count starts over with the new rendition: its restarts past the
	// limit end it.
	second.restarts.Store(3)
	if call := <-f.ended; call.reason != livetv.EndIngestEnded {
		t.Fatalf("told %+v", call)
	}
}

// TestARestIsLoggedWhenItBeginsAndEnds: one line when a channel starts to
// rest, one when its rest is over or a refresh ends it, each with the
// source's and the channel's ids; no line for a start the rest refuses.
func TestARestIsLoggedWhenItBeginsAndEnds(t *testing.T) {
	c := newClock()
	var out lockedLog
	f := newFixture(t, Config{CooldownBase: 30 * time.Second, Now: c.Now, Logger: slog.New(slog.NewTextHandler(&out, nil))})
	f.sources.Now = c.Now
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	for _, session := range []string{"s2", "s3"} {
		if _, err := f.join(t, session, "c1", source, ""); !resting(err) {
			t.Fatalf("a start during the rest: %v", err)
		}
	}
	c.advance(31 * time.Second)
	f.mustJoin(t, "s4", "c1", source, "")
	<-p.made
	_ = f.hub.Leave(t.Context(), "s4")
	fails(t, f, p, "s5", "c2", source, livetv.ErrPackagerFailed)
	c.advance(time.Second)
	if _, err := f.sources.ApplyLineup(context.Background(), source, 0, livetv.Lineup{}); err != nil {
		t.Fatal(err)
	}
	f.mustJoin(t, "s6", "c2", source, "")
	want := []string{
		"level=WARN|rests after it failed|channel_id=c1|rest_seconds=30",
		"level=INFO|rest is over|channel_id=c1",
		"level=WARN|rests after it failed|channel_id=c2",
		"level=INFO|rest ended|channel_id=c2|its source was refreshed",
	}
	lines := out.lines()
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d:\n%s", len(lines), len(want), strings.Join(lines, "\n"))
	}
	for i, w := range want {
		for _, part := range append(strings.Split(w, "|"), "source_id="+source) {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %d is %q, want it to hold %q", i, lines[i], part)
			}
		}
	}
}

// TestARestForgottenBeforeItWasSeenOverIsLoggedOver: a channel's record is
// forgotten CooldownForget after its last failure, when another channel
// fails; a rest that no start had yet seen over is logged over then, not
// lost.
func TestARestForgottenBeforeItWasSeenOverIsLoggedOver(t *testing.T) {
	c := newClock()
	var out lockedLog
	f := newFixture(t, Config{CooldownBase: 30 * time.Second, Now: c.Now, Logger: slog.New(slog.NewTextHandler(&out, nil))})
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	c.advance(CooldownForget + time.Minute)
	fails(t, f, p, "s2", "c2", source, livetv.ErrPackagerFailed)
	lines := out.lines()
	want := []string{"rests after it failed|channel_id=c1", "rest is over|channel_id=c1", "rests after it failed|channel_id=c2"}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d:\n%s", len(lines), len(want), strings.Join(lines, "\n"))
	}
	for i, w := range want {
		for _, part := range append(strings.Split(w, "|"), "source_id="+source) {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %d is %q, want it to hold %q", i, lines[i], part)
			}
		}
	}
}

// TestARestOverBeforeARefreshIsLoggedOver: a rest that had ended by time
// before the source was refreshed is logged over, not ended by the refresh.
func TestARestOverBeforeARefreshIsLoggedOver(t *testing.T) {
	c := newClock()
	var out lockedLog
	f := newFixture(t, Config{CooldownBase: 30 * time.Second, Now: c.Now, Logger: slog.New(slog.NewTextHandler(&out, nil))})
	f.sources.Now = c.Now
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	c.advance(5 * time.Minute)
	if _, err := f.sources.ApplyLineup(context.Background(), source, 0, livetv.Lineup{}); err != nil {
		t.Fatal(err)
	}
	f.mustJoin(t, "s2", "c1", source, "")
	if lines := out.lines(); len(lines) != 2 || !strings.Contains(lines[1], "rest is over") {
		t.Errorf("a rest over before the refresh:\n%s", strings.Join(lines, "\n"))
	}
}

// TestRestLinesAreWrittenOutsideTheHubsLock: a slow log must not hold every
// join and leave of the hub.
func TestRestLinesAreWrittenOutsideTheHubsLock(t *testing.T) {
	c := newClock()
	held := &heldCheck{}
	f := newFixture(t, Config{CooldownBase: 30 * time.Second, Now: c.Now, Logger: slog.New(held)})
	held.hub = f.hub
	f.sources.Now = c.Now
	p, _ := withPackager(f)
	source := f.source(t, 1)
	fails(t, f, p, "s1", "c1", source, livetv.ErrPackagerFailed)
	c.advance(31 * time.Second)
	f.mustJoin(t, "s2", "c1", source, "")
	if n, under := held.counts(); n != 2 || under != 0 {
		t.Errorf("%d rest lines, %d of them written while the hub's lock was held", n, under)
	}
}

// heldCheck is a log handler that records whether the hub's lock was held
// while a line was written. A lock another goroutine holds for a moment is
// let go; one held by the writer itself never is.
type heldCheck struct {
	hub   *Hub
	mu    sync.Mutex
	lines int
	under int
}

func (h *heldCheck) Enabled(context.Context, slog.Level) bool { return true }
func (h *heldCheck) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *heldCheck) WithGroup(string) slog.Handler            { return h }

func (h *heldCheck) Handle(context.Context, slog.Record) error {
	free := false
	for range 200 {
		if h.hub.mu.TryLock() {
			h.hub.mu.Unlock()
			free = true
			break
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // waits out a lock another goroutine holds for a moment
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines++
	if !free {
		h.under++
	}
	return nil
}

func (h *heldCheck) counts() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lines, h.under
}

// lockedLog is a log destination the hub's goroutines may write to while
// the test reads it.
type lockedLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(strings.TrimSpace(l.buf.String()), "\n")
}

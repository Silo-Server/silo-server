package ingest

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// lockedBuffer is a log destination the feed's timers may write to while
// the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.TrimSpace(b.buf.String()) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(b.buf.String()), "\n")
}

// logged runs one feed to its end with its log captured, and answers the
// lines it wrote.
func logged(t *testing.T, results ...func() (livetv.Stream, error)) ([]string, livetv.FeedTarget) {
	t.Helper()
	var out lockedBuffer
	f, _, target := feedFixture(t, results...)
	f.logger = slog.New(slog.NewTextHandler(&out, nil))
	_ = f.Feed(t.Context(), target, &blockSink{}, nil)
	lines := out.lines()
	for _, line := range lines {
		// The fixture's address is http://h.example/1.ts and its channel is
		// named One: no part of either is in any line.
		for _, private := range []string{"h.example", "example", "1.ts", "http:", "One"} {
			if strings.Contains(line, private) {
				t.Errorf("a log line holds %q: %s", private, line)
			}
		}
		if !strings.Contains(line, "source_id="+target.Source.ID) || !strings.Contains(line, "channel_id="+target.ChannelID) {
			t.Errorf("a log line without the source and channel ids: %s", line)
		}
	}
	return lines, target
}

func expectLines(t *testing.T, name string, lines []string, want ...string) {
	t.Helper()
	if len(lines) != len(want) {
		t.Errorf("%s: %d lines, want %d:\n%s", name, len(lines), len(want), strings.Join(lines, "\n"))
		return
	}
	for i, w := range want {
		for _, part := range strings.Split(w, "|") {
			if !strings.Contains(lines[i], part) {
				t.Errorf("%s: line %d is %q, want it to hold %q", name, i, lines[i], part)
			}
		}
	}
}

// A source outage writes one line for each change of state, never one a
// dial: stopped answering (and why), answering again once a stream holds,
// keeps dropping, gave up. No line holds the address, its host or path, or
// the channel's name.
func TestFeederLogsEachChangeOfItsSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		notFound := &httpStatusError{code: 404, err: livetv.ErrUpstreamUnavailable}
		lines, _ := logged(t, failing(notFound), failing(livetv.ErrUpstreamUnavailable), failing(livetv.ErrUpstreamUnavailable),
			lasting(StableAfter+30*time.Second), failing(livetv.ErrUpstreamUnavailable))
		expectLines(t, "an outage and its end", lines,
			"level=WARN|stopped answering|reason=http_404|next_dial_seconds=2",
			"level=INFO|answering again|dials=4",
			"level=WARN|stopped answering|reason=stream_ended",
			"level=WARN|gave up|reason=unreachable")
	})
	synctest.Test(t, func(t *testing.T) {
		// A stream that ends at the very moment it counts as holding: its
		// recovery is logged before the outage that follows, never after.
		lines, _ := logged(t, failing(livetv.ErrUpstreamUnavailable), lasting(StableAfter), failing(livetv.ErrUpstreamUnavailable))
		expectLines(t, "a stream that ends as it counts as holding", lines,
			"level=WARN|stopped answering|reason=unreachable",
			"level=INFO|answering again",
			"level=WARN|stopped answering|reason=stream_ended",
			"level=WARN|gave up|reason=unreachable")
	})
	synctest.Test(t, func(t *testing.T) {
		lines, _ := logged(t, good(1, true))
		expectLines(t, "streams that drop as they open", lines,
			"level=WARN|stopped answering|reason=stream_ended|next_dial_seconds=4",
			"level=WARN|keeps dropping|short_lived_streams=2|next_dial_seconds=16",
			"level=WARN|gave up|reason=stream_ended")
	})
	synctest.Test(t, func(t *testing.T) {
		lines, _ := logged(t, good(1, false), failing(livetv.ErrBlockedAddress))
		expectLines(t, "a stream that stalls", lines,
			"level=WARN|stopped answering|reason=stalled",
			"level=WARN|gave up|reason=blocked_address")
	})
	synctest.Test(t, func(t *testing.T) {
		lines, _ := logged(t, failing(livetv.ErrBlockedAddress))
		expectLines(t, "an address the policy refuses", lines, "level=WARN|gave up|reason=blocked_address")
	})
}

// A feed's last error is what its source last did: two streams that each
// drop before they hold, until the budget is spent, give up as streams that
// ended, not as a source that could not be reached.
func TestAFeedGivesUpWithWhatItsStreamsDid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines, _ := logged(t, lasting(29*time.Second))
		expectLines(t, "streams that end before they hold", lines,
			"level=WARN|stopped answering|reason=stream_ended",
			"level=WARN|keeps dropping|short_lived_streams=2",
			"level=WARN|gave up|reason=stream_ended")
	})
}

// A recovery after a dropped stream counts the dials since the drop: the
// one that held.
func TestARecoveryCountsTheDialsOfItsOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := lasting(StableAfter + 5*time.Second)
		lines, _ := logged(t, held, held, failing(livetv.ErrBlockedAddress))
		expectLines(t, "a drop, then a stream that holds", lines,
			"level=WARN|stopped answering|reason=stream_ended",
			"level=INFO|answering again|dials=1",
			"level=WARN|stopped answering|reason=stream_ended",
			"level=WARN|gave up|reason=blocked_address")
	})
}

// A tuner with every tuner busy answers 503, which is its source limit: the
// limit is the reason, not the status.
func TestOutageReasonPrefersTheLimit(t *testing.T) {
	busy := &httpStatusError{code: 503, err: &livetv.LimitError{Scope: livetv.LimitSource}}
	if got := outageReason(busy); got != reasonSourceLimit {
		t.Errorf("a tuner's 503: %q, want %q", got, reasonSourceLimit)
	}
	if got := outageReason(&httpStatusError{code: 503, err: livetv.ErrUpstreamUnavailable}); got != "http_503" {
		t.Errorf("another 503: %q", got)
	}
}

// The feeder and its outage log make one decision on whether a stream
// held: a stream the feeder counts as held is a recovery in the log, even
// when its timer has not fired yet.
func TestAStreamThatHeldIsARecoveryWhateverItsTimer(t *testing.T) {
	var out lockedBuffer
	o := &outageLog{log: slog.New(slog.NewTextHandler(&out, nil)), target: livetv.FeedTarget{Source: livetv.SourceRef{ID: "s"}, ChannelID: "c"},
		sources: newSourceStates()}
	o.stopped(t.Context(), livetv.ErrUpstreamUnavailable, time.Second)
	stop := o.opened(t.Context(), time.Hour, time.Now())
	stop(true)
	expectLines(t, "held, timer not fired", out.lines(),
		"level=WARN|stopped answering", "level=INFO|answering again")
}

// A first open that finds every stream of the source taken is not an
// outage: the source answered.
func TestAFirstOpenAtTheLimitIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines, _ := logged(t, failing(&livetv.LimitError{Scope: livetv.LimitSource}))
		if len(lines) != 0 {
			t.Errorf("a first open at the source's limit logged %q", lines)
		}
	})
}

// A source's state is logged once a change, whichever channel and however
// many tunes meet it: a refused source retried, and tuned on another of its
// channels, gives up once; once it has answered, a new refusal is logged
// again.
func TestASourceIsLoggedOnceAChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		f, adapter, first, second := twoChannelFeed(t)
		f.logger = slog.New(slog.NewTextHandler(&out, nil))
		adapter.results = []func() (livetv.Stream, error){failing(livetv.ErrBlockedAddress), failing(livetv.ErrBlockedAddress),
			failing(livetv.ErrBlockedAddress), lasting(StableAfter + 5*time.Second), failing(livetv.ErrBlockedAddress)}
		for _, target := range []livetv.FeedTarget{first, first, second, first} {
			_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		}
		expectLines(t, "a refused source", out.lines(),
			"level=WARN|gave up|reason=blocked_address|channel_id="+first.ChannelID,
			"level=INFO|answering again",
			"level=WARN|stopped answering|reason=stream_ended",
			"level=WARN|gave up|reason=blocked_address")
	})
}

// twoChannelFeed is feedFixture with two channels of one source.
func twoChannelFeed(t *testing.T) (*Feeder, *scriptAdapter, livetv.FeedTarget, livetv.FeedTarget) {
	t.Helper()
	f, adapter, first := feedFixture(t)
	store := f.Store().(*livetvfake.SourceStore)
	ctx := context.Background()
	if _, err := store.ApplyLineup(ctx, first.Source.ID, first.Source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "k", Name: "One", Locator: livetv.NewSecret("http://h.example/1.ts")},
		{Key: "k2", Name: "Two", Locator: livetv.NewSecret("http://h.example/2.ts")}}}); err != nil {
		t.Fatal(err)
	}
	channels, _ := store.ListSourceChannels(ctx, first.Source.ID)
	second := first
	for _, c := range channels {
		if c.ID != first.ChannelID {
			second.ChannelID = c.ID
		}
	}
	return f, adapter, first, second
}

// A source that stays unreachable across tunes is one outage: a new tune
// that meets it logs nothing, and one that gives up for another reason
// logs that.
func TestAnOutageOutlivesTheFeedsThatMeetIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		f, adapter, target := feedFixture(t)
		f.logger = slog.New(slog.NewTextHandler(&out, nil))
		adapter.results = []func() (livetv.Stream, error){failing(livetv.ErrUpstreamUnavailable)}
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		adapter.results = []func() (livetv.Stream, error){failing(&httpStatusError{code: 404, err: livetv.ErrUpstreamUnavailable})}
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		expectLines(t, "tunes of an unreachable source", out.lines(),
			"level=WARN|stopped answering|reason=unreachable",
			"level=WARN|gave up|reason=unreachable",
			"level=WARN|gave up|reason=http_404")
	})
}

// An outage is measured from its first failure to the moment the stream
// that ended it opened: the 30 s it must hold is the proof, not part of the
// outage.
func TestAnOutageIsMeasuredToTheStreamThatEndedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := lasting(StableAfter + 5*time.Second)
		lines, _ := logged(t, held, held, failing(livetv.ErrBlockedAddress))
		// A stream that held is redialed within a second.
		gap := int((redialAfterHeld * 3 / 2).Seconds())
		expectLines(t, "a drop and a reopen", lines,
			"level=WARN|stopped answering",
			"level=INFO|answering again|outage_seconds="+strconv.Itoa(gap)+" |dials=1",
			"level=WARN|stopped answering",
			"level=WARN|gave up")
	})
}

// An outage two feeds met is one: measured from the first feed's first
// failure, with every dial of both up to the one that ended it.
func TestAnOutageTwoFeedsMetIsMeasuredWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		f, adapter, target := feedFixture(t)
		f.logger = slog.New(slog.NewTextHandler(&out, nil))
		adapter.results = []func() (livetv.Stream, error){failing(livetv.ErrUpstreamUnavailable)}
		began := time.Now()
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		time.Sleep(10 * time.Second) //nolint:forbidigo // the bubble's clock: ten seconds between the two feeds
		reopened := time.Now()
		adapter.results = []func() (livetv.Stream, error){lasting(StableAfter + 5*time.Second), failing(livetv.ErrBlockedAddress)}
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		want := "outage_seconds=" + strconv.Itoa(int(reopened.Sub(began).Seconds())) + " "
		lines := out.lines()
		found := false
		for _, line := range lines {
			if strings.Contains(line, "answering again") {
				found = strings.Contains(line, want) && strings.HasSuffix(line, "dials="+strconv.Itoa(adapter.opens-1))
			}
		}
		if !found {
			t.Errorf("want a recovery with %s and %d dials:\n%s", want, adapter.opens-1, strings.Join(lines, "\n"))
		}
	})
}

// A source whose streams keep dropping is logged once an outage, however
// many tunes meet it: streams that drop as they open, and streams that last
// under 30 s until the budget is spent.
func TestAFlappingSourceIsLoggedOnceAnOutage(t *testing.T) {
	for name, stream := range map[string]func() (livetv.Stream, error){"at once": good(1, true), "under 30 s": lasting(29 * time.Second)} {
		synctest.Test(t, func(t *testing.T) {
			var out lockedBuffer
			f, adapter, target := feedFixture(t)
			f.logger = slog.New(slog.NewTextHandler(&out, nil))
			adapter.results = []func() (livetv.Stream, error){stream}
			for range 3 {
				_ = f.Feed(t.Context(), target, &blockSink{}, nil)
			}
			if lines := out.lines(); len(lines) != 3 {
				t.Errorf("%s: %d lines for three tunes, want 3:\n%s", name, len(lines), strings.Join(lines, "\n"))
			}
		})
	}
}

// An outage belongs to the source's config: one met after an edit is a new
// one, logged again.
func TestAnEditedSourceStartsAfresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		f, adapter, target := feedFixture(t)
		f.logger = slog.New(slog.NewTextHandler(&out, nil))
		adapter.results = []func() (livetv.Stream, error){failing(livetv.ErrBlockedAddress)}
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		edited := target
		edited.Source.ConfigGeneration++
		o := &outageLog{log: f.logger, target: edited, sources: f.sources}
		o.gaveUp(t.Context(), livetv.FailureBlockedAddress)
		if lines := out.lines(); len(lines) != 2 {
			t.Errorf("an outage before and after an edit: %d lines, want 2:\n%s", len(lines), strings.Join(lines, "\n"))
		}
	})
}

// The outages kept are bounded: a deleted source's is dropped in time.
func TestTheOutagesKeptAreBounded(t *testing.T) {
	states := newSourceStates()
	for i := range 3 * maxSourceOutages {
		states.gaveUp(livetv.FeedTarget{Source: livetv.SourceRef{ID: "s" + strconv.Itoa(i)}}, livetv.FailureBlockedAddress)
	}
	if n := len(states.outages); n > maxSourceOutages {
		t.Errorf("%d outages kept, want at most %d", n, maxSourceOutages)
	}
}

// A stream whose recovery timer fired is held, for the feeder as for the
// log, even when the feeder's own look came just before the mark.
func TestATimerThatFiredIsTheFeedersDecisionToo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		o := &outageLog{log: slog.New(slog.NewTextHandler(&out, nil)), target: livetv.FeedTarget{Source: livetv.SourceRef{ID: "s"}, ChannelID: "c"},
			sources: newSourceStates()}
		o.stopped(t.Context(), livetv.ErrUpstreamUnavailable, time.Second)
		stop := o.opened(t.Context(), time.Millisecond, time.Now())
		// The bubble's clock: the timer has fired once this returns.
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the bubble's clock passes the timer's mark
		if !stop(false) {
			t.Error("the timer fired, and the feeder was told the stream did not hold")
		}
	})
}

// outagePair is two channels of one source, their logs sharing its outage.
func outagePair(out *lockedBuffer) (a, b *outageLog, sources *sourceStates) {
	sources = newSourceStates()
	logger := slog.New(slog.NewTextHandler(out, nil))
	source := livetv.SourceRef{ID: "s", ConfigGeneration: 1}
	a = &outageLog{log: logger, target: livetv.FeedTarget{Source: source, ChannelID: "a"}, sources: sources}
	b = &outageLog{log: logger, target: livetv.FeedTarget{Source: source, ChannelID: "b"}, sources: sources}
	return a, b, sources
}

// A recovery timer started during one outage ends that outage only: one of
// another channel, still running when the source recovered and failed
// again, does not end the new outage.
func TestARecoveryTimerEndsOnlyItsOwnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		a, b, sources := outagePair(&out)
		a.stopped(t.Context(), livetv.ErrUpstreamUnavailable, time.Second) // the first outage
		stopB := b.opened(t.Context(), StableAfter, time.Now())
		time.Sleep(10 * time.Second) //nolint:forbidigo // the bubble's clock
		stopA := a.opened(t.Context(), 5*time.Second, time.Now())
		time.Sleep(6 * time.Second) //nolint:forbidigo // the bubble's clock: a's stream held, the outage ended
		stopA(false)
		a.stopped(t.Context(), errDropped, time.Second) // a second outage
		time.Sleep(30 * time.Second)                    //nolint:forbidigo // the bubble's clock: b's timer from the first outage fires
		synctest.Wait()
		if !sources.failing(a.target) {
			t.Error("a timer from the first outage ended the second")
		}
		stopB(false)
		expectLines(t, "two outages", out.lines(), "stopped answering", "answering again", "stopped answering")
	})
}

// A call from a feed of an older config generation, still finishing after
// the source was edited, leaves the newer generation's outage alone.
func TestAnOlderGenerationLeavesTheNewerOutageAlone(t *testing.T) {
	var out lockedBuffer
	sources := newSourceStates()
	logger := slog.New(slog.NewTextHandler(&out, nil))
	newer := &outageLog{log: logger, target: livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 2}, ChannelID: "c"}, sources: sources}
	older := &outageLog{log: logger, target: livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}, ChannelID: "c"}, sources: sources}
	newer.stopped(t.Context(), livetv.ErrUpstreamUnavailable, time.Second)
	older.gaveUp(t.Context(), reasonChannelGone)
	if !sources.failing(newer.target) {
		t.Error("an older generation's call wiped the newer outage")
	}
	if lines := out.lines(); len(lines) != 1 {
		t.Errorf("%d lines, want the newer outage's one:\n%s", len(lines), strings.Join(lines, "\n"))
	}
}

// Past the bound, the outage touched least recently goes: one still being
// dialed stays, however long ago it began, while idle ones go.
func TestTheOutageEvictedIsTheLeastRecentlyTouched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sources := newSourceStates()
		active := livetv.FeedTarget{Source: livetv.SourceRef{ID: "active"}}
		sources.stop(active, reasonUnreachable, true)
		for i := range maxSourceOutages - 1 {
			time.Sleep(time.Second) //nolint:forbidigo // the bubble's clock
			sources.gaveUp(livetv.FeedTarget{Source: livetv.SourceRef{ID: "idle" + strconv.Itoa(i)}}, livetv.FailureBlockedAddress)
		}
		time.Sleep(time.Second) //nolint:forbidigo // the bubble's clock
		sources.dialed(active)
		for i := range 5 {
			sources.gaveUp(livetv.FeedTarget{Source: livetv.SourceRef{ID: "new" + strconv.Itoa(i)}}, livetv.FailureBlockedAddress)
		}
		if !sources.failing(active) {
			t.Error("an outage still being dialed was evicted ahead of idle ones")
		}
	})
}

// The wait an outage line gives is the one the feed keeps, the settle
// after a close included.
func TestAnOutageLineGivesTheWaitKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		f, _, target := feedFixture(t, lasting(StableAfter+5*time.Second), failing(livetv.ErrBlockedAddress))
		f.jitter = func() float64 { return 0 }
		f.logger = slog.New(slog.NewTextHandler(&out, nil))
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		expectLines(t, "a held stream that dropped", out.lines(),
			"level=WARN|stopped answering|next_dial_seconds=0.3",
			"level=WARN|gave up")
	})
}

package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// dialLog is an adapter whose every open answers what open says for its
// channel's address, and that records each dial.
type dialLog struct {
	livetvfake.Adapter
	open func(locator string, n int) (livetv.Stream, error)

	mu    sync.Mutex
	dials map[string][]time.Time
	all   []time.Time
}

func (d *dialLog) Open(_ context.Context, _ livetv.SourceRef, _ livetv.SourceConfig, locator livetv.Secret) (livetv.Stream, error) {
	d.mu.Lock()
	at := time.Now()
	d.dials[locator.Reveal()] = append(d.dials[locator.Reveal()], at)
	d.all = append(d.all, at)
	n := len(d.dials[locator.Reveal()])
	d.mu.Unlock()
	return d.open(locator.Reveal(), n)
}

func (d *dialLog) of(locator string) []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.dials[locator]...)
}

func (d *dialLog) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.all)
}

// pacedFixture is one source of n channels, addresses "ch0".."chN", read
// through one feeder whose jitter is fixed at its longest.
func pacedFixture(t *testing.T, n int, open func(locator string, n int) (livetv.Stream, error)) (*Feeder, *dialLog, []livetv.FeedTarget) {
	t.Helper()
	store := livetvfake.NewSourceStore()
	ctx := context.Background()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	var lineup []livetv.LineupChannel
	for i := range n {
		lineup = append(lineup, livetv.LineupChannel{Key: strconv.Itoa(i), Name: "C" + strconv.Itoa(i), Locator: livetv.NewSecret("ch" + strconv.Itoa(i))})
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: lineup}); err != nil {
		t.Fatal(err)
	}
	channels, _ := store.ListSourceChannels(ctx, source.ID)
	adapter := &dialLog{open: open, dials: map[string][]time.Time{}}
	adapter.SourceKind = tv.SourceKindPlaylist
	f := NewFeeder(func() livetv.SourceStore { return store }, func() livetv.Adapters { return Adapters{tv.SourceKindPlaylist: adapter} })
	f.jitter = func() float64 { return 1 }
	targets := make([]livetv.FeedTarget, n)
	for _, c := range channels {
		// The fake lists channels in no set order: map each to its address.
		locator, _, _ := store.Locator(ctx, c.ID)
		var at int
		_, _ = fmt.Sscanf(locator.Reveal(), "ch%d", &at)
		targets[at] = livetv.FeedTarget{Source: livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration},
			Kind: tv.SourceKindPlaylist, ChannelID: c.ID}
	}
	return f, adapter, targets
}

// silentStream gives a few packets, then nothing until closed.
func silentStream() livetv.Stream {
	return &scriptStream{data: livetvfake.Packets(5, 1), closed: make(chan struct{})}
}

// A stream that held and then dropped is dialed again almost at once: a
// one-off drop costs the viewer next to nothing.
func TestARedialAfterAHeldStreamIsAlmostAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := StableAfter + time.Second
		f, adapter, targets := pacedFixture(t, 1, func(_ string, n int) (livetv.Stream, error) {
			if n == 1 {
				return lasting(held)()
			}
			return silentStream(), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), held+5*time.Second)
		defer cancel()
		_ = f.Feed(ctx, targets[0], &blockSink{}, nil)
		dials := adapter.of("ch0")
		if len(dials) < 2 {
			t.Fatalf("%d dials", len(dials))
		}
		if gap := dials[1].Sub(dials[0]) - held; gap > 500*time.Millisecond {
			t.Errorf("redialed %v after a held stream dropped", gap)
		}
	})
}

// Streams that keep dying young are dialed ever later, so a source that
// cuts every stream after a moment sees a few dials a minute, not one every
// two seconds.
func TestStreamsThatDieYoungAreDialedEverLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, targets := pacedFixture(t, 1, func(string, int) (livetv.Stream, error) { return good(20, true)() })
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		_ = f.Feed(ctx, targets[0], &blockSink{}, nil)
		dials := adapter.of("ch0")
		var gaps []time.Duration
		for i := 1; i < len(dials); i++ {
			gaps = append(gaps, dials[i].Sub(dials[i-1]))
		}
		if len(dials) > 4 || len(gaps) < 2 || gaps[0] < 4*time.Second || gaps[1] < 16*time.Second {
			t.Errorf("%d dials, gaps %v; want few, and growing fast", len(dials), gaps)
		}
	})
}

// However many channels of one source are failing, their redials share the
// source's few: ten channels that fail for a minute do not dial seventy
// times.
func TestTheSourceBoundsTheRedialsOfAllItsChannels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const channels = 10
		f, adapter, targets := pacedFixture(t, channels, func(string, int) (livetv.Stream, error) {
			return nil, livetv.ErrUpstreamUnavailable
		})
		var wg sync.WaitGroup
		for _, target := range targets {
			wg.Go(func() { _ = f.Feed(t.Context(), target, &blockSink{}, nil) })
		}
		wg.Wait()
		// Ten first dials, the bucket's burst, then one each interval of the
		// budget.
		most := channels + sourceRedialBurst + int(livetv.RedialBudget/sourceRedialEvery)
		if got := adapter.count(); got > most {
			t.Errorf("%d dials in all; at most %d", got, most)
		}
	})
}

// A source that asks to be slowed down gets no dial from any of its feeds
// until its Retry-After has passed; a feed that starts meanwhile answers at
// once with what the source said.
func TestASourceThatAsksToSlowDownIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 40 * time.Second}
		f, adapter, targets := pacedFixture(t, 2, func(locator string, n int) (livetv.Stream, error) {
			if locator == "ch0" && n == 1 {
				return nil, tooMany
			}
			return silentStream(), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			_ = f.Feed(ctx, targets[0], &blockSink{}, nil)
			close(done)
		}()
		time.Sleep(5 * time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		start := time.Now()
		err := f.Feed(ctx, targets[1], &blockSink{}, nil)
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) || time.Since(start) != 0 || len(adapter.of("ch1")) != 0 {
			t.Errorf("a feed started during the slow-down: %v after %v, %d dials", err, time.Since(start), len(adapter.of("ch1")))
		}
		<-done
		if dials := adapter.of("ch0"); len(dials) < 2 || dials[1].Sub(dials[0]) < 40*time.Second {
			t.Errorf("dials %v; the second not before Retry-After", dials)
		}
	})
}

// Refusals of two channels end their feeds and slow the source down: a
// viewer's next try, or another channel's start, does not dial it again at
// once.
func TestARefusalSlowsTheSourceDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denied := &httpStatusError{code: http.StatusForbidden, err: livetv.ErrUpstreamDenied}
		f, adapter, targets := pacedFixture(t, 3, func(string, int) (livetv.Stream, error) { return nil, denied })
		for _, target := range targets[:2] {
			err := f.Feed(t.Context(), target, &blockSink{}, nil)
			if !errors.Is(err, livetv.ErrUpstreamDenied) {
				t.Fatalf("%v", err)
			}
			// The refusal itself says when a start may dial again.
			if delayed, ok := errors.AsType[*pausedError](err); !ok || delayed.RetryAfter() != deniedSlowDown {
				t.Fatalf("a refused channel answered %#v, want its pause of %v", err, deniedSlowDown)
			}
		}
		time.Sleep(10 * time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		if err := f.Feed(t.Context(), targets[2], &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamDenied) || adapter.count() != 2 {
			t.Errorf("a start ten seconds after two channels were refused: %v, %d dials", err, adapter.count())
		}
		time.Sleep(deniedSlowDown) //nolint:forbidigo // synctest: moves the bubble's fake clock
		_ = f.Feed(t.Context(), targets[2], &blockSink{}, nil)
		if adapter.count() != 3 {
			t.Errorf("%d dials once the slow-down ended", adapter.count())
		}
	})
}

// A stream that dies young just after another channel of its source
// opened was most likely dropped for it, by an account that allows fewer
// streams than the source's limit: it does not dial straight back, which
// would drop the other in turn, and the server log says so, once.
func TestAStreamDroppedForAnotherWaits(t *testing.T) {
	var logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		f, adapter, targets := pacedFixture(t, 2, func(locator string, n int) (livetv.Stream, error) {
			if locator == "ch0" && n == 1 {
				return lasting(3 * time.Second)()
			}
			return silentStream(), nil
		})
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		go func() { _ = f.Feed(ctx, targets[0], &blockSink{}, nil) }()
		time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		go func() { _ = f.Feed(ctx, targets[1], &blockSink{}, nil) }()
		<-ctx.Done()
		synctest.Wait()
		dials := adapter.of("ch0")
		if len(dials) < 2 || dials[1].Sub(dials[0]) < 3*time.Second+slowDownMin {
			t.Errorf("dials %v; the dropped one dialed straight back", dials)
		}
	})
	if n := strings.Count(logs.String(), "dropped a stream when another of its channels opened"); n != 1 {
		t.Errorf("%d lines: %s", n, logs.String())
	}
}

// A slow-down is logged once when it begins, with why and for how long,
// and nothing of the address.
func TestASlowDownIsLoggedOnce(t *testing.T) {
	var logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 20 * time.Second}
		f, _, targets := pacedFixture(t, 1, func(string, int) (livetv.Stream, error) { return nil, tooMany })
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		_ = f.Feed(t.Context(), targets[0], &blockSink{}, nil)
	})
	text := logs.String()
	if n := strings.Count(text, "a live source is being slowed down"); n != 1 || !strings.Contains(text, "reason=http_429") ||
		!strings.Contains(text, "wait_seconds=20") {
		t.Errorf("log: %s", text)
	}
	if strings.Contains(text, "ch0") {
		t.Errorf("the log names the address: %s", text)
	}
}

// A dial of a source waits a moment after another of its streams closed,
// for the provider to have seen the close: an account that allows one
// stream does not see the next connection arrive beside the last.
func TestADialWaitsForTheLastCloseToSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, targets := pacedFixture(t, 2, func(string, int) (livetv.Stream, error) { return silentStream(), nil })
		first, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_ = f.Feed(first, targets[0], &blockSink{}, nil)
			close(done)
		}()
		time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		cancel()
		<-done
		closed := time.Now()
		second, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_ = f.Feed(second, targets[1], &blockSink{}, nil)
		if dials := adapter.of("ch1"); len(dials) != 1 || dials[0].Sub(closed) < closeSettle {
			t.Errorf("dialed %v after the source's last stream closed", dials[0].Sub(closed))
		}
	})
}

// A refusal of one channel (not entitled, geo-blocked, gone) pauses that
// channel, not its source: a viewer who switched to it goes straight back
// to the channel that was playing. Refusals of two channels are the
// account's, and pause the source.
func TestARefusalOfOneChannelLeavesTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denied := &httpStatusError{code: http.StatusForbidden, err: livetv.ErrUpstreamDenied}
		f, adapter, targets := pacedFixture(t, 3, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch0" {
				return silentStream(), nil
			}
			return nil, denied
		})
		if err := f.Feed(t.Context(), targets[1], &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamDenied) {
			t.Fatalf("%v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		_ = f.Feed(ctx, targets[0], &blockSink{}, nil)
		cancel()
		if len(adapter.of("ch0")) != 1 {
			t.Errorf("going back to the channel that played: %d dials", len(adapter.of("ch0")))
		}
		if err := f.Feed(t.Context(), targets[1], &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamDenied) || len(adapter.of("ch1")) != 1 {
			t.Errorf("the refused channel again: %v, %d dials; want it paused", err, len(adapter.of("ch1")))
		}
		// A second channel refused: the account's, the source pauses.
		_ = f.Feed(t.Context(), targets[2], &blockSink{}, nil)
		before := len(adapter.of("ch0"))
		if err := f.Feed(t.Context(), targets[0], &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamDenied) || len(adapter.of("ch0")) != before {
			t.Errorf("after two channels refused: %v, %d dials", err, len(adapter.of("ch0"))-before)
		}
	})
}

// A source at its limit (a tuner with every tuner taken) is paused; a stream
// of the source that closes frees one, and the pause ends with it.
func TestAClosingStreamEndsALimitPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy := &httpStatusError{code: http.StatusServiceUnavailable, err: &livetv.LimitError{Scope: livetv.LimitSource}}
		limited := true
		f, adapter, targets := pacedFixture(t, 2, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch1" && limited {
				return nil, busy
			}
			return silentStream(), nil
		})
		playing, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_ = f.Feed(playing, targets[0], &blockSink{}, nil)
			close(done)
		}()
		time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		if err := f.Feed(t.Context(), targets[1], &blockSink{}, nil); !errors.As(err, new(*livetv.LimitError)) {
			t.Fatalf("%v", err)
		}
		stop()
		<-done
		limited = false
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_ = f.Feed(ctx, targets[1], &blockSink{}, nil)
		if len(adapter.of("ch1")) != 2 {
			t.Errorf("a start once a stream of the source closed: %d dials", len(adapter.of("ch1")))
		}
	})
}

// A feed that was already waiting when another feed of its source was told
// to slow down does not dial through the slow-down when its wait ends.
func TestAWaitingFeedHonoursANewSlowDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 40 * time.Second}
		f, adapter, targets := pacedFixture(t, 2, func(locator string, n int) (livetv.Stream, error) {
			switch {
			case locator == "ch1" && n == 1:
				return nil, tooMany
			case locator == "ch0" && n == 1:
				return nil, livetv.ErrUpstreamUnavailable
			}
			return silentStream(), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		go func() { _ = f.Feed(ctx, targets[0], &blockSink{}, nil) }()
		time.Sleep(500 * time.Millisecond) //nolint:forbidigo // synctest: moves the bubble's fake clock
		go func() { _ = f.Feed(ctx, targets[1], &blockSink{}, nil) }()
		<-ctx.Done()
		synctest.Wait()
		dials := adapter.of("ch0")
		if len(dials) < 2 {
			t.Fatalf("%d dials", len(dials))
		}
		if at := dials[1].Sub(dials[0]); at < 40*time.Second {
			t.Errorf("the waiting feed dialed at %v, inside the slow-down", at)
		}
	})
}

// The source's redials are given in order and never faster than its rate,
// whenever they are asked for: the dials it grants by any time are at most
// its burst and one each interval since.
func TestTheSourcesRedialsKeepTheirRate(t *testing.T) {
	p := newSourcePacing()
	target := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var dials []time.Time
	for k := range 100 {
		now := start.Add(time.Duration(k) * 500 * time.Millisecond)
		// Two asks at each instant, as two feeds would.
		for range 2 {
			dials = append(dials, now.Add(p.takeRedial(target, now)))
		}
	}
	for i, at := range dials {
		earliest := start.Add(time.Duration(i-(sourceRedialBurst-1)) * sourceRedialEvery)
		if at.Before(earliest) {
			t.Fatalf("redial %d granted at %v, before %v", i, at.Sub(start), earliest.Sub(start))
		}
		if i > 0 && at.Before(dials[i-1]) {
			t.Fatalf("redial %d granted before redial %d", i, i-1)
		}
	}
}

// A healthy watch, even one that ends with its viewer leaving, is the
// source answering again: a later slow-down is logged again.
func TestAHealthyWatchLetsTheNextSlowDownBeLogged(t *testing.T) {
	var logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 20 * time.Second}
		f, _, targets := pacedFixture(t, 3, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch1" {
				return lasting(time.Hour)()
			}
			return nil, tooMany
		})
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		once, stop := context.WithTimeout(t.Context(), time.Second)
		_ = f.Feed(once, targets[0], &blockSink{}, nil)
		stop()
		time.Sleep(time.Minute) //nolint:forbidigo // synctest: moves the bubble's fake clock
		watch, end := context.WithTimeout(t.Context(), StableAfter+5*time.Second)
		_ = f.Feed(watch, targets[1], &blockSink{}, nil)
		end()
		again, done := context.WithTimeout(t.Context(), time.Second)
		_ = f.Feed(again, targets[2], &blockSink{}, nil)
		done()
	})
	if n := strings.Count(logs.String(), "a live source is being slowed down"); n != 2 {
		t.Errorf("%d slow-down lines across two outages a healthy watch apart", n)
	}
}

// A slow-down shorter than one under way leaves that one's answer.
func TestAShorterSlowDownKeepsTheLongerOnesAnswer(t *testing.T) {
	p := newSourcePacing()
	target := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}}
	now := time.Now()
	long := errors.New("long")
	p.slowDown(target, now, 2*time.Minute, long, "http_429", false)
	p.slowDown(target, now, slowDownMin, errors.New("short"), reasonSourceLimit, false)
	if _, err := p.slowedFor(target, now.Add(time.Minute)); !errors.Is(err, long) {
		t.Errorf("answer %v, want the longer slow-down's", err)
	}
}

// A stream closed as its open succeeds, its context ending meanwhile, is a
// close: the source's next dial waits for it to settle.
func TestAStreamClosedAtItsOpenSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cancelFirst context.CancelFunc
		f, adapter, targets := pacedFixture(t, 2, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch0" {
				cancelFirst()
			}
			return silentStream(), nil
		})
		var first context.Context
		first, cancelFirst = context.WithCancel(t.Context())
		defer cancelFirst()
		_ = f.Feed(first, targets[0], &blockSink{}, nil)
		closed := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_ = f.Feed(ctx, targets[1], &blockSink{}, nil)
		if dials := adapter.of("ch1"); len(dials) != 1 || dials[0].Sub(closed) < closeSettle {
			t.Errorf("dialed %v after a stream closed at its open", dials[0].Sub(closed))
		}
	})
}

// An open given up before the source answered is a close too: the source may
// have taken a tuner for it by then, and learns a moment later that it is gone.
func TestAnOpenGivenUpSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cancelFirst context.CancelFunc
		f, adapter, targets := pacedFixture(t, 2, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch0" {
				cancelFirst()
				return nil, livetv.ErrUpstreamUnavailable
			}
			return silentStream(), nil
		})
		var first context.Context
		first, cancelFirst = context.WithCancel(t.Context())
		defer cancelFirst()
		_ = f.Feed(first, targets[0], &blockSink{}, nil)
		closed := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_ = f.Feed(ctx, targets[1], &blockSink{}, nil)
		if dials := adapter.of("ch1"); len(dials) != 1 || dials[0].Sub(closed) < closeSettle {
			t.Errorf("dialed %v after an open was given up", dials[0].Sub(closed))
		}
	})
}

// Channel pauses that ended are let go, so a source refused on many
// channels over time still pauses the next one refused.
func TestOldChannelPausesDoNotCrowdOutANewOne(t *testing.T) {
	p := newSourcePacing()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	denied := errors.New("denied")
	for i := range 70 {
		target := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}, ChannelID: strconv.Itoa(i)}
		p.slowDown(target, now, deniedSlowDown, denied, "http_403", true)
		if slowed, _ := p.slowedFor(target, now); slowed == 0 {
			t.Fatalf("refusal %d set no pause", i)
		}
		now = now.Add(deniedSlowDown + time.Second)
	}
}

// A redial that finds one of the source's burst left still waits for the
// source's last close to settle: an account that allows one stream does not
// see it arrive beside the stream that just closed.
func TestARedialWaitsForTheLastCloseToSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, targets := pacedFixture(t, 2, func(locator string, n int) (livetv.Stream, error) {
			if locator == "ch0" && n == 1 {
				return nil, livetv.ErrUpstreamUnavailable
			}
			return silentStream(), nil
		})
		playing, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_ = f.Feed(playing, targets[1], &blockSink{}, nil)
			close(done)
		}()
		redialing, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		go func() { _ = f.Feed(redialing, targets[0], &blockSink{}, nil) }()
		// ch0 failed at once and redials after MinDialGap; ch1 closes just
		// before.
		time.Sleep(MinDialGap - 50*time.Millisecond) //nolint:forbidigo // synctest: moves the bubble's fake clock
		stop()
		<-done
		closed := time.Now()
		<-redialing.Done()
		synctest.Wait()
		if dials := adapter.of("ch0"); len(dials) < 2 || dials[1].Sub(closed) < closeSettle {
			t.Errorf("ch0 dials %v; redialed %v after the source's last close", dials, dials[len(dials)-1].Sub(closed))
		}
	})
}

// When a slow-down of the source ends, its failing feeds do not all dial at
// once, whether or not they had reserved a redial before it began: they
// go back through the source's redials, one at the pause's end and then one
// each interval.
func TestTheEndOfASlowDownIsNoStampede(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 30 * time.Second}
		f, adapter, targets := pacedFixture(t, 7, func(locator string, n int) (livetv.Stream, error) {
			if locator == "ch6" && n == 1 {
				return nil, tooMany
			}
			return nil, livetv.ErrUpstreamUnavailable
		})
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		for _, target := range targets[:6] {
			go func() { _ = f.Feed(ctx, target, &blockSink{}, nil) }()
		}
		// The six redial at MinDialGap: four of the burst at once, two
		// reserved for later. Then the source asks to be left alone.
		time.Sleep(MinDialGap + 500*time.Millisecond) //nolint:forbidigo // synctest: moves the bubble's fake clock
		go func() { _ = f.Feed(ctx, targets[6], &blockSink{}, nil) }()
		synctest.Wait()
		pauseEnd := time.Now().Add(30 * time.Second)
		<-ctx.Done()
		synctest.Wait()
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		var after []time.Duration
		for _, at := range adapter.all {
			if !at.Before(pauseEnd) {
				after = append(after, at.Sub(pauseEnd))
			}
		}
		within := 0
		for _, d := range after {
			if d < sourceRedialEvery {
				within++
			}
		}
		if within != 1 {
			t.Errorf("dials after the slow-down ended, from its end: %v; want one in the first %v", after, sourceRedialEvery)
		}
	})
}

// A start that finds every stream of the source taken slows the source down
// without a line; a later slow-down, the source's own, is still logged.
func TestAQuietLimitLeavesTheNextSlowDownLogged(t *testing.T) {
	var logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		busy := &httpStatusError{code: http.StatusServiceUnavailable, err: &livetv.LimitError{Scope: livetv.LimitSource}}
		tooMany := &httpStatusError{code: http.StatusTooManyRequests, err: livetv.ErrUpstreamUnavailable, retryAfter: 20 * time.Second}
		f, _, targets := pacedFixture(t, 2, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch0" {
				return nil, busy
			}
			return nil, tooMany
		})
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		if err := f.Feed(t.Context(), targets[0], &blockSink{}, nil); !errors.As(err, new(*livetv.LimitError)) {
			t.Fatalf("%v", err)
		}
		time.Sleep(slowDownMin + time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		once, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_ = f.Feed(once, targets[1], &blockSink{}, nil)
	})
	if n := strings.Count(logs.String(), "a live source is being slowed down"); n != 1 || !strings.Contains(logs.String(), "reason=http_429") {
		t.Errorf("%d slow-down lines after a quiet limit and a 429: %s", n, logs.String())
	}
}

// One channel refused is that channel's, and no slow-down of the source;
// a second channel refused is the account's, and is logged as the source
// slowed down.
func TestARefusedChannelIsLoggedOnlyWhenItSlowsTheSource(t *testing.T) {
	var first, logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		denied := &httpStatusError{code: http.StatusForbidden, err: livetv.ErrUpstreamDenied}
		f, _, targets := pacedFixture(t, 2, func(string, int) (livetv.Stream, error) { return nil, denied })
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		_ = f.Feed(t.Context(), targets[0], &blockSink{}, nil)
		first.WriteString(logs.String())
		_ = f.Feed(t.Context(), targets[1], &blockSink{}, nil)
	})
	const line = "a live source is being slowed down"
	if strings.Contains(first.String(), line) {
		t.Errorf("one channel refused is logged as the source slowed down: %s", first.String())
	}
	if n := strings.Count(logs.String(), line); n != 1 || !strings.Contains(logs.String(), "reason=http_403") {
		t.Errorf("%d slow-down lines after two channels refused: %s", n, logs.String())
	}
}

// A feed ended by its hub as its stream drops (nobody watches it) logs no
// outage: nothing stopped answering that anyone waits on.
func TestAFeedEndedAsItsStreamDropsLogsNoOutage(t *testing.T) {
	var logs bytes.Buffer
	synctest.Test(t, func(t *testing.T) {
		f, _, targets := pacedFixture(t, 1, func(string, int) (livetv.Stream, error) { return lasting(time.Second)() })
		f.logger = slog.New(slog.NewTextHandler(&logs, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_ = f.Feed(ctx, targets[0], &blockSink{}, func(state livetv.FeedState, _ livetv.StreamInfo) {
			if state == livetv.FeedReconnecting {
				cancel()
			}
		})
	})
	if strings.Contains(logs.String(), "stopped answering") {
		t.Errorf("a feed ended on its drop logged an outage: %s", logs.String())
	}
}

// A close of a stream ends a pause for the source's limit, never a
// throttle (429) still under way beside it.
func TestACloseLeavesAThrottleInPlace(t *testing.T) {
	p := newSourcePacing()
	target := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.slowDown(target, now, 20*time.Second, errors.New("throttled"), "http_429", false)
	p.slowDown(target, now, time.Minute, errors.New("full"), reasonSourceLimit, false)
	p.closed(target, 1, now.Add(time.Second))
	if slowed, _ := p.slowedFor(target, now.Add(2*time.Second)); slowed != 18*time.Second {
		t.Errorf("slowed %v after a close; want the throttle's 18s left", slowed)
	}
}

// A feed of an older config of the source neither replaces the newer
// config's pacing nor ends its pause.
func TestAnOlderConfigLeavesTheNewersPacing(t *testing.T) {
	p := newSourcePacing()
	older := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 1}}
	newer := livetv.FeedTarget{Source: livetv.SourceRef{ID: "s", ConfigGeneration: 2}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.slowDown(newer, now, time.Minute, errors.New("full"), reasonSourceLimit, false)
	p.closed(older, 1, now.Add(time.Second))
	p.takeRedial(older, now.Add(time.Second))
	if slowed, _ := p.slowedFor(newer, now.Add(2*time.Second)); slowed != 58*time.Second {
		t.Errorf("slowed %v after an older config's close and redial; want the newer's 58s left", slowed)
	}
}

// A running HLS feed gets Retry-After after it has supplied three
// segments. The pause covers the reload, the redial and other starts.
type throttledPlaylist struct{ status, loads int }

func (p *throttledPlaylist) RoundTrip(req *http.Request) (*http.Response, error) {
	response := &http.Response{Request: req, StatusCode: http.StatusOK, Header: make(http.Header)}
	body := testSegment(1)
	if req.URL.Path == "/1.ts" {
		p.loads++
		if p.loads == 1 {
			body = []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\na.ts\n#EXTINF:2,\nb.ts\n#EXTINF:2,\nc.ts\n")
		} else {
			response.StatusCode = p.status
			response.Header.Set("Retry-After", "120")
			body = nil
		}
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	return response, nil
}

func TestRunningHLSHonorsRetryAfter(t *testing.T) {
	type retryError interface {
		error
		RetryAfter() time.Duration
	}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, 509} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				f, _, target := feedFixture(t)
				playlist := NewPlaylist("")
				clients, _ := playlist.clients.get(target.Source, livetv.AddressPolicy{})
				transport := &throttledPlaylist{status: status}
				clients.stream.Transport = transport
				f.Adapters = func() livetv.Adapters { return Adapters{target.Kind: playlist} }
				sink := &blockSink{}
				for _, channel := range []string{target.ChannelID, "another"} {
					target.ChannelID = channel
					err := f.Feed(ctx, target, sink, nil)
					pause, ok := errors.AsType[retryError](err)
					if !ok || pause.RetryAfter() < 100*time.Second || !errors.Is(err, livetv.ErrUpstreamUnavailable) {
						t.Errorf("channel %s during Retry-After: %v", channel, err)
					}
				}
				if sink.packets == 0 || transport.loads != 2 {
					t.Fatalf("delivered %d packets, made %d playlist requests, want one load and one refused reload", sink.packets, transport.loads)
				}
			})
		})
	}
}

// liveTransport is a provider in a synctest bubble: a segmented channel at
// /0 whose window moves on with the clock, and channels /1 and on that answer
// with a status.
type liveTransport struct {
	start  time.Time
	status int
	header http.Header
}

func (l *liveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response := &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{}}
	var body []byte
	switch path := req.URL.Path; {
	case path == "/0":
		first := int(time.Since(l.start) / (2 * time.Second))
		body = fmt.Appendf(nil, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		for n := first; n < first+3; n++ {
			body = fmt.Appendf(body, "#EXTINF:2,\nseg/%d.ts\n", n)
		}
	case strings.HasPrefix(path, "/seg/"):
		body = testSegment(1)
	default:
		response.StatusCode, response.Header = l.status, l.header
	}
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	return response, nil
}

// A segmented channel that plays goes on when other channels of its source
// are refused or meet a limit of streams, as a plain transport stream does.
// A rate limit is the source's, and holds its requests as well.
func TestAPlayingHLSChannelOutlastsTheOthersRefusals(t *testing.T) {
	for name, tt := range map[string]struct {
		transport liveTransport
		dropped   bool
	}{
		"refused":       {transport: liveTransport{status: http.StatusForbidden}},
		"stream limit":  {transport: liveTransport{status: 456, header: http.Header{"Retry-After": {"60"}}}},
		"rate limit":    {transport: liveTransport{status: http.StatusTooManyRequests}, dropped: true},
		"asked to wait": {transport: liveTransport{status: http.StatusServiceUnavailable, header: http.Header{"Retry-After": {"20"}}}, dropped: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, _, targets := pacedFixture(t, 3, nil)
				playlist := NewPlaylist("")
				clients, _ := playlist.clients.get(targets[0].Source, livetv.AddressPolicy{})
				tt.transport.start = time.Now()
				clients.stream.Transport = &tt.transport
				f.Adapters = func() livetv.Adapters { return Adapters{tv.SourceKindPlaylist: numberedChannels{playlist}} }

				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				states, done := &stateLog{}, make(chan error, 1)
				go func() { done <- f.Feed(ctx, targets[0], &blockSink{}, states.notify) }()
				time.Sleep(5 * time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
				for _, other := range targets[1:] {
					start, stop := context.WithTimeout(ctx, time.Second)
					_ = f.Feed(start, other, &blockSink{}, nil)
					stop()
				}
				if err := <-done; err != nil {
					t.Errorf("the channel that played ended: %v", err)
				}
				if got := states.get(); !slices.Contains(got, livetv.FeedReady) || slices.Contains(got, livetv.FeedReconnecting) != tt.dropped {
					t.Errorf("states %v; want it dropped: %v", got, tt.dropped)
				}
			})
		})
	}
}

// numberedChannels reads pacedFixture's channel "chN" from the address /N.
type numberedChannels struct{ *Playlist }

func (a numberedChannels) Open(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig, locator livetv.Secret) (livetv.Stream, error) {
	return a.Playlist.Open(ctx, ref, config, livetv.NewSecret("http://h.example/"+strings.TrimPrefix(locator.Reveal(), "ch")))
}

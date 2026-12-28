package ingest

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// scriptStream gives its packets, then either ends (eof) or goes silent
// until closed.
type scriptStream struct {
	data   []byte
	eof    bool
	closed chan struct{}
	once   sync.Once
}

func (s *scriptStream) Info() livetv.StreamInfo { return livetv.StreamInfo{VideoCodec: "h264"} }

func (s *scriptStream) Read(p []byte) (int, error) {
	if len(s.data) > 0 {
		n := copy(p, s.data)
		s.data = s.data[n:]
		return n, nil
	}
	if s.eof {
		return 0, io.EOF
	}
	<-s.closed
	return 0, io.ErrClosedPipe
}

func (s *scriptStream) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

// scriptAdapter answers each Open with the next result.
type scriptAdapter struct {
	livetvfake.Adapter
	mu      sync.Mutex
	results []func() (livetv.Stream, error)
	opens   int
	at      []time.Time
	// hurried tells of each open whether it may leave the audio's details.
	hurried []bool
}

func (a *scriptAdapter) Open(ctx context.Context, _ livetv.SourceRef, _ livetv.SourceConfig, _ livetv.Secret) (livetv.Stream, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.opens++
	a.hurried = append(a.hurried, enoughAtFirst(ctx) != nil)
	a.at = append(a.at, time.Now())
	if len(a.results) == 0 {
		return nil, livetv.ErrUpstreamUnavailable
	}
	next := a.results[0]
	if len(a.results) > 1 {
		a.results = a.results[1:]
	}
	return next()
}

func good(n int, eof bool) func() (livetv.Stream, error) {
	return func() (livetv.Stream, error) {
		return &scriptStream{data: livetvfake.Packets(n, 1), eof: eof, closed: make(chan struct{})}, nil
	}
}

// lasting gives its packets and ends after d.
func lasting(d time.Duration) func() (livetv.Stream, error) {
	return func() (livetv.Stream, error) {
		return &timedStream{scriptStream: scriptStream{data: livetvfake.Packets(5, 1), closed: make(chan struct{})}, end: time.Now().Add(d)}, nil
	}
}

type timedStream struct {
	scriptStream
	end time.Time
}

// Read gives a packet a second, as a live stream sends, until end.
func (s *timedStream) Read(p []byte) (int, error) {
	if len(s.data) > 0 {
		return s.scriptStream.Read(p)
	}
	if !time.Now().Before(s.end) {
		return 0, io.EOF
	}
	select {
	case <-time.After(min(time.Second, time.Until(s.end))):
		return copy(p, livetvfake.Packets(1, 1)), nil
	case <-s.closed:
		return 0, io.ErrClosedPipe
	}
}

func failing(err error) func() (livetv.Stream, error) {
	return func() (livetv.Stream, error) { return nil, err }
}

type blockSink struct {
	mu      sync.Mutex
	packets int
	err     error
}

func (b *blockSink) WriteBlocks(p []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.packets += len(p) / livetv.TSPacketBytes
	return b.err
}

// feedFixture is one playlist channel in a fake store, read through a
// scripted adapter.
func feedFixture(t *testing.T, results ...func() (livetv.Stream, error)) (*Feeder, *scriptAdapter, livetv.FeedTarget) {
	t.Helper()
	store := livetvfake.NewSourceStore()
	ctx := context.Background()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "k", Name: "One", Locator: livetv.NewSecret("http://h.example/1.ts")}}}); err != nil {
		t.Fatal(err)
	}
	channels, _ := store.ListSourceChannels(ctx, source.ID)
	adapter := &scriptAdapter{results: results}
	adapter.SourceKind = tv.SourceKindPlaylist
	f := NewFeeder(func() livetv.SourceStore { return store }, func() livetv.Adapters { return Adapters{tv.SourceKindPlaylist: adapter} })
	f.jitter = func() float64 { return 1 }
	return f, adapter, livetv.FeedTarget{Source: livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration},
		Kind: tv.SourceKindPlaylist, ChannelID: channels[0].ID}
}

type stateLog struct {
	mu     sync.Mutex
	states []livetv.FeedState
}

func (l *stateLog) notify(s livetv.FeedState, _ livetv.StreamInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.states = append(l.states, s)
}

func (l *stateLog) get() []livetv.FeedState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.states)
}

// A stream that drops is redialed on the schedule and comes back; one that
// goes silent is dropped by the watchdog.
func TestFeederRedials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, good(10, true), failing(livetv.ErrUpstreamUnavailable), good(5, false))
		ctx, cancel := context.WithCancel(t.Context())
		sink, log := &blockSink{}, &stateLog{}
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- f.Feed(ctx, target, sink, log.notify) }()
		// Ready, dropped at once (a stream that died young: 4 s), a failed
		// redial, back after 4 s more; then silent until the watchdog.
		time.Sleep(8*time.Second + time.Millisecond) //nolint:forbidigo // synctest: moves the bubble's fake clock
		synctest.Wait()
		want := []livetv.FeedState{livetv.FeedStarting, livetv.FeedReady, livetv.FeedReconnecting, livetv.FeedReady}
		if got := log.get(); !slices.Equal(got, want) {
			t.Fatalf("states %v, want %v", got, want)
		}
		time.Sleep(Watchdog) //nolint:forbidigo // synctest: moves the bubble's fake clock
		synctest.Wait()
		if got := log.get(); len(got) < 5 || got[4] != livetv.FeedReconnecting {
			t.Errorf("a silent stream is dropped after %v: %v", Watchdog, got)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("a feed whose context ended returns nil: %v", err)
		}
		if got := log.get(); got[len(got)-1] != livetv.FeedEnded {
			t.Errorf("the last state is ended: %v", got)
		}
		if sink.packets != 15 || adapter.opens != 3 || time.Since(start) < 13*time.Second {
			t.Errorf("%d packets, %d opens", sink.packets, adapter.opens)
		}
	})
}

// The feed gives up once the budget has passed without a valid stream, and
// at once for what no redial cures.
func TestFeederGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, good(1, true), failing(livetv.ErrUpstreamUnavailable))
		start := time.Now()
		err := f.Feed(t.Context(), target, &blockSink{}, nil)
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) || time.Since(start) > livetv.RedialBudget {
			t.Errorf("after %v: %v, want unavailable within the budget", time.Since(start), err)
		}
		// Dials at 0 (a stream that died young), 4, 8, 16 and 32 s; the next
		// would start at 62 s, past the 60 s budget, so the feed ends instead.
		if adapter.opens != 5 || adapter.at[len(adapter.at)-1].Sub(start) >= livetv.RedialBudget {
			t.Errorf("%d opens, the last at %v", adapter.opens, adapter.at[len(adapter.at)-1].Sub(start))
		}
	})
	for name, err := range map[string]error{
		"unsupported": livetv.ErrUnsupportedSource, "denied": livetv.ErrUpstreamDenied, "blocked": livetv.ErrBlockedAddress,
		"first limit": &livetv.LimitError{Scope: livetv.LimitSource},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, adapter, target := feedFixture(t, failing(err))
			start := time.Now()
			if got := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(got, err) || time.Since(start) != 0 || adapter.opens != 1 {
				t.Errorf("%s: %v after %v and %d opens, want it at once", name, got, time.Since(start), adapter.opens)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		f, _, target := feedFixture(t, good(3, false))
		refused := errors.New("hub closed")
		if got := f.Feed(t.Context(), target, &blockSink{err: refused}, nil); !errors.Is(got, refused) {
			t.Errorf("a writer that refuses ends the feed with its error: %v", got)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, good(3, false))
		target.Source.ConfigGeneration++
		if got := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(got, livetv.ErrNotFound) || adapter.opens != 0 {
			t.Errorf("a source whose config changed under the feed: %v, %d opens", got, adapter.opens)
		}
	})
}

// A viewer waits on a first open. A source that says the channel is not
// there, or answers with a page, is asked twice more, two and five seconds
// after the first dial: some answer so while they start a channel. The feed
// then ends. One that only fails for now keeps the redial schedule, and so
// does a channel that has played.
func TestADeadChannelFailsAfterTwoQuickRetries(t *testing.T) {
	const dead = 5 * time.Second
	status := func(code int) error { return &httpStatusError{code: code, err: livetv.ErrUpstreamUnavailable} }
	for _, c := range []struct {
		name    string
		results []func() (livetv.Stream, error)
		opens   int
		within  time.Duration
	}{
		{"404", []func() (livetv.Stream, error){failing(status(404))}, 3, dead},
		{"410", []func() (livetv.Stream, error){failing(status(410))}, 3, dead},
		{"a page", []func() (livetv.Stream, error){failing(errDocument)}, 3, dead},
		{"a finished clip", []func() (livetv.Stream, error){failing(livetv.ErrStreamUnreadable)}, 3, dead},
		{"500, then 404", []func() (livetv.Stream, error){failing(status(500)), failing(status(404))}, 4, MinDialGap + dead},
		{"500", []func() (livetv.Stream, error){failing(status(500))}, 6, livetv.RedialBudget},
		{"played, then 404", []func() (livetv.Stream, error){lasting(StableAfter), failing(status(404))}, 7, StableAfter + livetv.RedialBudget},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, adapter, target := feedFixture(t, c.results...)
			start := time.Now()
			err := f.Feed(t.Context(), target, &blockSink{}, nil)
			if took := time.Since(start); !errors.Is(err, livetv.ErrUpstreamUnavailable) || adapter.opens != c.opens || took > c.within || took < c.within/2 {
				t.Errorf("%s: %v after %v and %d opens; want %d opens within %v", c.name, err, took, adapter.opens, c.opens, c.within)
			}
		})
	}
	// A channel that its source takes some seconds to start.
	for opens, results := range map[int][]func() (livetv.Stream, error){
		2: {failing(status(404)), good(5, false)},
		3: {failing(status(404)), failing(errDocument), good(5, false)},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, adapter, target := feedFixture(t, results...)
			ctx, cancel := context.WithTimeout(t.Context(), dead+time.Second)
			defer cancel()
			log := &stateLog{}
			if err := f.Feed(ctx, target, &blockSink{}, log.notify); err != nil || adapter.opens != opens || !slices.Contains(log.get(), livetv.FeedReady) {
				t.Errorf("a channel that plays at open %d: %v, %d opens, states %v", opens, err, adapter.opens, log.get())
			}
		})
	}
	// A viewer looking through dead channels spends the source's redials:
	// the next one is then told sooner rather than wait its turn.
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, failing(status(404)))
		start := time.Now()
		for range 2 * sourceRedialBurst {
			began := time.Now()
			if _ = f.Feed(t.Context(), target, &blockSink{}, nil); time.Since(began) > dead {
				t.Errorf("a dead channel took %v", time.Since(began))
			}
		}
		redials := adapter.opens - 2*sourceRedialBurst
		if most := sourceRedialBurst + int(time.Since(start)/sourceRedialEvery); redials > most || redials < sourceRedialBurst {
			t.Errorf("%d redials in %v, want no more than the source's %d", redials, time.Since(start), most)
		}
	})
}

// Viewers who open dead channels of one source together share its few
// redials: a feed whose retry another took is told at once, rather than wait
// for the source's next one.
func TestDeadChannelsOpenedTogetherDoNotWaitForEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, failing(&httpStatusError{code: 404, err: livetv.ErrUpstreamUnavailable}))
		const channels = 2 * sourceRedialBurst
		var feeds sync.WaitGroup
		for i := range channels {
			feeds.Go(func() {
				began := time.Now()
				if err := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamUnavailable) || time.Since(began) > 5*time.Second {
					t.Errorf("channel %d: %v after %v, want it within the two quick retries", i, err, time.Since(began))
				}
			})
		}
		feeds.Wait()
		if redials := adapter.opens - channels; redials < sourceRedialBurst || redials > sourceRedialBurst+1 {
			t.Errorf("%d redials, want the source's %d and the one that came free", redials, sourceRedialBurst)
		}
	})
}

// A source that answers every open with a short valid clip and hangs up (an
// account at its connection limit, often) is not redialed without end: a
// stream counts as recovered only after it has run StableAfter, and streams
// that die young climb the schedule two steps at a time, so the budget ends
// the feed after four dials (0, 4, 20 and 50 s).
func TestFeederStopsOnShortLivedStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, good(20, true))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		start := time.Now()
		err := f.Feed(ctx, target, &blockSink{}, nil)
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) || ctx.Err() != nil {
			t.Fatalf("after %v and %d opens: %v; want the feed to end by itself", time.Since(start), adapter.opens, err)
		}
		if adapter.opens != 4 {
			t.Errorf("%d connections, want 4", adapter.opens)
		}
		for i := 1; i < len(adapter.at); i++ {
			if gap := adapter.at[i].Sub(adapter.at[i-1]); gap < MinDialGap {
				t.Errorf("dials %d and %d were %v apart", i-1, i, gap)
			}
		}
	})
}

// A stream that stays up StableAfter is a recovery: the next drop starts
// the schedule and the budget over, so a feed that drops twice an hour runs
// for as long as it has viewers.
func TestFeederRecoversAfterAStableStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, lasting(StableAfter+time.Second))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		if err := f.Feed(ctx, target, &blockSink{}, nil); err != nil {
			t.Errorf("a feed of stable streams ended with %v", err)
		}
		if adapter.opens <= MaxShortLived {
			t.Errorf("%d opens in ten minutes of streams that each ran %v", adapter.opens, StableAfter+time.Second)
		}
	})
}

// An open that ran out of its time is not tried again for slowDownMin.
func TestFeederWaitsAfterAnOpenOutOfTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, failing(errOpenBudget))
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		_ = f.Feed(ctx, target, &blockSink{}, nil)
		for i := 1; i < len(adapter.at); i++ {
			if gap := adapter.at[i].Sub(adapter.at[i-1]); gap < slowDownMin {
				t.Errorf("an open out of time was tried again after %v", gap)
			}
		}
	})
}

// A stream refused for its codecs is marked on its channel at open, with
// when; a feed of a marked channel answers at once and dials nothing.
func TestFeederMarksAnUnplayableStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, failing(&UnsupportedStreamError{Video: "hevc", Audio: "aac"}))
		store := f.Store().(*livetvfake.SourceStore)
		f.Playability = func() livetv.Playability { return store }
		if err := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(err, livetv.ErrUnsupportedSource) || adapter.opens != 1 {
			t.Fatalf("%v after %d opens", err, adapter.opens)
		}
		mark, _, _ := store.Unplayable(t.Context(), target.ChannelID, time.Now())
		if mark.Reason != livetv.UnsupportedSource || mark.VideoCodec != "hevc" || mark.AudioCodec != "aac" || !mark.Since.Equal(time.Now()) {
			t.Errorf("marked %+v", mark)
		}
		if err := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(err, livetv.ErrUnsupportedSource) || adapter.opens != 1 {
			t.Errorf("a marked channel: %v after %d opens; want unsupported and no dial", err, adapter.opens)
		}
	})
}

// versionedStore is a source store that records the version each mark was made
// under and what was cleared.
type versionedStore struct {
	livetv.SourceStore
	mu       sync.Mutex
	version  time.Time
	markedAt []time.Time
	cleared  [][2]string
}

func (s *versionedStore) LocatorVersion(ctx context.Context, channelID string) (livetv.Secret, int64, time.Time, error) {
	l, g, err := s.Locator(ctx, channelID)
	return l, g, s.version, err
}

func (s *versionedStore) MarkUnplayableIf(_ context.Context, _ string, _ livetv.Unplayable, version time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markedAt = append(s.markedAt, version)
	return nil
}

func (s *versionedStore) ClearUnplayable(_ context.Context, _, video, audio string, version time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version.Equal(s.version) {
		s.cleared = append(s.cleared, [2]string{video, audio})
	}
	return nil
}

// An open's mark is conditional on the address it read, and an open that plays
// clears a mark.
func TestFeederMarksUnderTheAddressItOpened(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, target := feedFixture(t, failing(&UnsupportedStreamError{Video: "hevc"}))
		opened := time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC)
		store := &versionedStore{SourceStore: f.Store(), version: opened}
		f.Store = func() livetv.SourceStore { return store }
		_ = f.Feed(t.Context(), target, &blockSink{}, nil)
		if len(store.markedAt) != 1 || !store.markedAt[0].Equal(opened) {
			t.Errorf("marks made under %v; want one under the version opened", store.markedAt)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f, _, target := feedFixture(t, good(3, false))
		store := &versionedStore{SourceStore: f.Store(), version: time.Now()}
		f.Store = func() livetv.SourceStore { return store }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- f.Feed(ctx, target, &blockSink{}, nil) }()
		synctest.Wait()
		cancel()
		<-done
		if len(store.cleared) != 1 || store.cleared[0][0] != "h264" {
			t.Errorf("cleared %v; want one clear with the stream's codecs", store.cleared)
		}
	})
}

// No dial starts once the budget would be spent before it: a source that
// hangs up just short of StableAfter gets two connections, not a third past
// the budget.
func TestFeederDialsNothingPastItsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, lasting(StableAfter-time.Second))
		start := time.Now()
		if err := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Fatalf("%v", err)
		}
		for i, at := range adapter.at {
			if at.Sub(start) >= livetv.RedialBudget {
				t.Errorf("dial %d at %v, past the %v budget", i, at.Sub(start), livetv.RedialBudget)
			}
		}
	})
}

// Only the first open may leave the audio's details: the outputs that run by a
// redial are planned again from what it finds.
func TestOnlyTheFirstOpenLeavesTheAudio(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, target := feedFixture(t, good(5, true), good(5, false))
		target.Enough = func(livetv.StreamInfo) bool { return true }
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_ = f.Feed(ctx, target, &blockSink{}, func(livetv.FeedState, livetv.StreamInfo) {})
		if opens := adapter.hurried; len(opens) < 2 || !opens[0] || slices.Contains(opens[1:], true) {
			t.Errorf("hurried %v, want the first alone", opens)
		}
	})
}

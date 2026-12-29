package hub

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// feeder is a Feeder a test drives: a feed is ready once ready is closed
// (at once when nil), runs until its context ends or fail sends it an
// error, and counts the upstream connections open per source, which is
// what a source's stream limit is about.
type feeder struct {
	ready chan struct{}
	fail  chan error
	info  livetv.StreamInfo
	// hold, when set, keeps a canceled feed from returning until it is
	// closed: a connection that is slow to close.
	hold chan struct{}
	// holdFor, when it has the channel, holds that channel's close as hold
	// does every channel's.
	holdFor map[string]chan struct{}
	// redial, when sent an ack, has the feed drop and come back as a
	// redialed upstream does (reconnecting, then ready), and closes the ack.
	redial chan chan struct{}

	mu      sync.Mutex
	feeds   int
	target  livetv.FeedTarget
	open    map[string]int
	maxOpen map[string]int
}

// plainStream is one every client plays as it is: the planner copies it.
var plainStream = livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac",
	AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}

func newFeeder() *feeder {
	return &feeder{fail: make(chan error), open: map[string]int{}, maxOpen: map[string]int{}, info: plainStream}
}

func (f *feeder) Feed(ctx context.Context, target livetv.FeedTarget, w livetv.BlockWriter, notify func(livetv.FeedState, livetv.StreamInfo)) error {
	f.mu.Lock()
	f.feeds++
	f.target = target
	f.open[target.Source.ID]++
	f.maxOpen[target.Source.ID] = max(f.maxOpen[target.Source.ID], f.open[target.Source.ID])
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.open[target.Source.ID]--
		f.mu.Unlock()
	}()
	notify(livetv.FeedStarting, livetv.StreamInfo{})
	if f.ready != nil {
		select {
		case <-f.ready:
		case <-ctx.Done():
			return nil
		}
	}
	if err := w.WriteBlocks(livetvfake.Packets(2, 1)); err != nil {
		return err
	}
	notify(livetv.FeedReady, f.info)
	for {
		select {
		case <-ctx.Done():
			f.mu.Lock()
			own := f.holdFor[target.ChannelID]
			f.mu.Unlock()
			switch {
			case own != nil:
				<-own
			case f.hold != nil:
				<-f.hold
			}
			notify(livetv.FeedEnded, f.info)
			return nil
		case err := <-f.fail:
			notify(livetv.FeedEnded, f.info)
			return err
		case ack := <-f.redial:
			notify(livetv.FeedReconnecting, livetv.StreamInfo{})
			notify(livetv.FeedReady, f.info)
			close(ack)
		}
	}
}

func (f *feeder) stats() (feeds int, maxOpen map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.feeds, maps.Clone(f.maxOpen)
}

// owners counts every claim the hub took and every release of one, so a
// test can see that each claim was given back exactly once.
type owners struct {
	*Owners
	mu       sync.Mutex
	taken    map[string]int // by ingest id
	released map[string]int
}

func newOwners() *owners {
	return &owners{Owners: NewOwners(), taken: map[string]int{}, released: map[string]int{}}
}

func (o *owners) Claim(ctx context.Context, channelID, ingestID string, limits livetv.ClaimLimits) error {
	err := o.Owners.Claim(ctx, channelID, ingestID, limits)
	if err == nil {
		o.mu.Lock()
		o.taken[ingestID]++
		o.mu.Unlock()
	}
	return err
}

func (o *owners) Release(ctx context.Context, channelID, ingestID string) error {
	o.mu.Lock()
	o.released[ingestID]++
	o.mu.Unlock()
	return o.Owners.Release(ctx, channelID, ingestID)
}

// releasedOnce fails unless every claim was given back exactly once.
func (o *owners) releasedOnce(t *testing.T) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	for id, n := range o.taken {
		if n != 1 || o.released[id] != 1 {
			t.Errorf("ingest %s: claimed %d times, released %d times; want once each", id, n, o.released[id])
		}
	}
	if usage := o.Usage(); usage.Claims != 0 {
		t.Errorf("slots still held after every ingest ended: %+v", usage)
	}
}

type fixture struct {
	hub     *Hub
	feeder  *feeder
	owners  *owners
	sources *livetvfake.SourceStore
	parts   *livetv.Parts
	ended   chan endedCall

	mu       sync.Mutex
	settings tv.Settings
	// noTranscoding is the playback switch turned off.
	noTranscoding bool
}

// conversions is how many ingests convert, ending ones included.
func (h *Hub) conversions() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, all := range []map[string]*ingest{h.byID, h.ending} {
		for _, in := range all {
			if in.encoder != nil {
				n++
			}
		}
	}
	return n
}

// ingestState is the state of an ingest the hub runs.
func (h *Hub) ingestState(ingestID string) livetv.IngestState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in := h.byID[ingestID]; in != nil {
		return in.stateLocked()
	}
	return livetv.IngestEnded
}

// fullNode is a packager whose conversions all go to one transcode node with a
// job cap. It refuses one past the cap, as worker.Router does.
type fullNode struct {
	livetv.Packager
	places int

	mu   sync.Mutex
	jobs []livetv.Rendition
	// draining is a node that takes no job for one that ends.
	draining bool
}

// places has the fixture's packager convert at most n channels at once.
func (f *fixture) places(n int) *fullNode {
	node := &fullNode{Packager: f.parts.Packager, places: n}
	f.parts.Packager = node
	return node
}

func (p *fullNode) drain() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.draining = true
}

func (p *fullNode) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	if !req.Plan.Transcodes() {
		return p.Packager.Start(ctx, req)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = slices.DeleteFunc(p.jobs, func(job livetv.Rendition) bool {
		select {
		case <-job.Done():
			return true
		default:
			return false
		}
	})
	if p.draining || len(p.jobs) >= p.places {
		return nil, &livetv.FullError{Frees: func(livetv.Rendition) bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return !p.draining
		}}
	}
	r, err := p.Packager.Start(ctx, req)
	if err == nil {
		p.jobs = append(p.jobs, r)
	}
	return r, err
}

type endedCall struct {
	ids    []string
	reason livetv.EndReason
}

func newFixture(t *testing.T, cfg Config) *fixture {
	t.Helper()
	f := &fixture{feeder: newFeeder(), owners: newOwners(), sources: livetvfake.NewSourceStore(), ended: make(chan endedCall, 64)}
	f.settings = tv.DefaultSettings()
	cfg.TranscodeCapacity = func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.noTranscoding {
			return 0
		}
		return 1
	}
	f.parts = &livetv.Parts{Sources: f.sources, Feeder: f.feeder, Planner: livetvfake.Planner{}, Packager: &livetvfake.Packager{}}
	cfg.Parts, cfg.Owners = f.parts, f.owners
	cfg.Settings = func(context.Context) (tv.Settings, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.settings, nil
	}
	if cfg.Grace == 0 {
		cfg.Grace = time.Hour
	}
	f.hub = New(cfg)
	f.hub.SetSessionEnder(func(_ context.Context, ids []string, reason livetv.EndReason) { f.ended <- endedCall{ids, reason} })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := f.hub.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return f
}

func (f *fixture) source(t *testing.T, limit int) string {
	t.Helper()
	source, err := f.sources.CreateSource(context.Background(), tv.SourceKindPlaylist, livetv.SourceEdit{StreamLimit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	return source.ID
}

func (f *fixture) join(t *testing.T, session, channel, source, replace string) (livetv.Attachment, error) {
	t.Helper()
	return f.hub.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: source, ReplaceSessionID: replace, UserID: 1})
}

func (f *fixture) mustJoin(t *testing.T, session, channel, source, replace string) livetv.Attachment {
	t.Helper()
	attached, err := f.join(t, session, channel, source, replace)
	if err != nil {
		t.Fatalf("join %s to %s: %v", session, channel, err)
	}
	return attached
}

func limitScope(err error) livetv.LimitScope {
	if limit, ok := errors.AsType[*livetv.LimitError](err); ok {
		return limit.Scope
	}
	return ""
}

// TestViewersShareOneIngest: a second viewer of a channel joins the running
// ingest, takes no slot and opens no connection; a retried join of the same
// session takes nothing either.
func TestViewersShareOneIngest(t *testing.T) {
	f := newFixture(t, Config{})
	source := f.source(t, 1)
	first := f.mustJoin(t, "s1", "c1", source, "")
	second := f.mustJoin(t, "s2", "c1", source, "")
	again := f.mustJoin(t, "s2", "c1", source, "")
	if first.Shared || !second.Shared || second.IngestID != first.IngestID || again.IngestID != first.IngestID {
		t.Fatalf("attachments %+v, %+v, %+v: want the second and the repeat on the first's ingest", first, second, again)
	}
	if feeds, _ := f.feeder.stats(); feeds != 1 {
		t.Fatalf("%d feeds opened, want 1", feeds)
	}
	if usage := f.owners.Usage(); usage.Claims != 1 || usage.BySource[source] != 1 {
		t.Fatalf("usage %+v, want one claim", usage)
	}
	if got := f.hub.Attached(); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("attached %v", got)
	}
}

// TestGraceGivesItsSlotToAClaimThatNeedsIt: a channel nobody watches keeps
// its ingest for the grace period, unless another channel of the same
// source needs the slot.
func TestGraceGivesItsSlotToAClaimThatNeedsIt(t *testing.T) {
	f := newFixture(t, Config{})
	source, other := f.source(t, 1), f.source(t, 1)
	first := f.mustJoin(t, "s1", "c1", source, "")
	_ = f.hub.Leave(t.Context(), "s1")
	if state := f.hub.ingestState(first.IngestID); state != livetv.IngestGrace {
		t.Fatalf("state after the last viewer left: %s", state)
	}
	// Another source's channel does not take it.
	f.mustJoin(t, "s2", "c9", other, "")
	if state := f.hub.ingestState(first.IngestID); state != livetv.IngestGrace {
		t.Fatalf("another source's claim ended the grace period: %s", state)
	}
	// A rejoin within the grace period continues the same ingest.
	if again := f.mustJoin(t, "s3", "c1", source, ""); again.IngestID != first.IngestID {
		t.Fatal("a viewer within the grace period got a new ingest")
	}
	_ = f.hub.Leave(t.Context(), "s3")
	second := f.mustJoin(t, "s4", "c2", source, "")
	if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) || second.Shared {
		t.Fatalf("the ingest in grace was not given up: %v", err)
	}
	if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
		t.Fatalf("the source had %d connections at once, limit 1", maxOpen[source])
	}
}

// TestGraceEndsTheIngest: with nobody back, the ingest ends after the grace
// period and its slot is free.
func TestGraceEndsTheIngest(t *testing.T) {
	f := newFixture(t, Config{Grace: 20 * time.Millisecond})
	source := f.source(t, 1)
	first := f.mustJoin(t, "s1", "c1", source, "")
	_ = f.hub.Leave(t.Context(), "s1")
	deadline := time.After(5 * time.Second)
	for f.owners.Usage().Claims != 0 {
		select {
		case <-deadline:
			t.Fatal("the ingest outlived its grace period")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
		t.Fatalf("rendition after grace: %v", err)
	}
}

// TestChannelSwitch pins the switch's three cases on a source of one stream:
// release first when the replaced session is its channel's last viewer,
// refuse and keep the old channel when it is not, and open first when a
// slot is free.
func TestChannelSwitch(t *testing.T) {
	t.Run("release first", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.source(t, 1)
		old := f.mustJoin(t, "a", "c1", source, "")
		next := f.mustJoin(t, "b", "c2", source, "a")
		if !next.ReleasedFirst || slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("attachment %+v, attached %v: want released first and the old session gone", next, f.hub.Attached())
		}
		if _, err := f.hub.Rendition(old.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
			t.Fatalf("the old channel's ingest: %v", err)
		}
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections at once on a one-stream source", maxOpen[source])
		}
	})
	t.Run("shared old channel", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.source(t, 1)
		f.mustJoin(t, "a", "c1", source, "")
		f.mustJoin(t, "other", "c1", source, "")
		_, err := f.join(t, "b", "c2", source, "a")
		if limitScope(err) != livetv.LimitSource || !slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("err %v, attached %v: want a source limit and the old session kept", err, f.hub.Attached())
		}
	})
	t.Run("another source's slot does not help", func(t *testing.T) {
		f := newFixture(t, Config{})
		source, other := f.source(t, 1), f.source(t, 1)
		f.mustJoin(t, "busy", "c1", source, "")
		f.mustJoin(t, "a", "c9", other, "")
		_, err := f.join(t, "b", "c2", source, "a")
		if limitScope(err) != livetv.LimitSource || !slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("err %v, attached %v: ending the other source's channel would not free this one", err, f.hub.Attached())
		}
	})
	t.Run("within a source, released first below the limit", func(t *testing.T) {
		// The account may allow fewer streams than the source's limit: a
		// sole viewer's switch never holds two of its connections.
		f := newFixture(t, Config{})
		source := f.source(t, 2)
		f.mustJoin(t, "a", "c1", source, "")
		next := f.mustJoin(t, "b", "c2", source, "a")
		if !next.ReleasedFirst || slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("attachment %+v, attached %v: want released first and the old session gone", next, f.hub.Attached())
		}
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections of the source at once on a switch", maxOpen[source])
		}
	})
	t.Run("within a source, after the old channel ended on its own", func(t *testing.T) {
		// The channel left ended just before the switch (a failed
		// rendition) and is still closing its connection: the switch waits
		// for it.
		f := newFixture(t, Config{})
		f.feeder.hold = make(chan struct{})
		source := f.source(t, 2)
		f.mustJoin(t, "a", "c1", source, "")
		ended := make(chan error, 1)
		go func() { ended <- f.hub.EndChannel(context.Background(), "c1") }()
		for slices.Contains(f.hub.Attached(), "a") {
			runtime.Gosched()
		}
		go func() {
			time.Sleep(100 * time.Millisecond) //nolint:forbidigo // the old connection takes a moment to close
			close(f.feeder.hold)
		}()
		f.mustJoin(t, "b", "c2", source, "a")
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections of the source at once on a switch", maxOpen[source])
		}
	})
	t.Run("across sources, open first", func(t *testing.T) {
		f := newFixture(t, Config{})
		source, other := f.source(t, 2), f.source(t, 2)
		f.mustJoin(t, "a", "c1", source, "")
		next := f.mustJoin(t, "b", "c2", other, "a")
		if next.ReleasedFirst || !slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("attachment %+v, attached %v: want it opened beside the old session", next, f.hub.Attached())
		}
	})
	t.Run("to a running channel, joined", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.source(t, 2)
		f.mustJoin(t, "other", "c2", source, "")
		f.mustJoin(t, "a", "c1", source, "")
		next := f.mustJoin(t, "b", "c2", source, "a")
		if next.ReleasedFirst || !next.Shared || !slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("attachment %+v, attached %v: want joined beside the old session", next, f.hub.Attached())
		}
	})
}

// TestFailedStartsGiveTheirSlotBack: whatever stops a start (the feed, the
// plan, the transcode limit, the start timeout), the slot is free after.
func TestFailedStartsGiveTheirSlotBack(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fixture)
		check func(error) bool
	}{
		"feed fails": {func(f *fixture) {
			f.parts.Feeder = &livetvfake.Feeder{Err: livetv.ErrUpstreamDenied}
		}, func(err error) bool { return errors.Is(err, livetv.ErrUpstreamDenied) }},
		"unsupported stream": {func(f *fixture) {
			f.feeder.info = livetv.StreamInfo{VideoCodec: "vvc"}
		}, func(err error) bool { return errors.Is(err, livetv.ErrUnsupportedSource) }},
		"transcoding is off": {func(f *fixture) {
			f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", Interlaced: true}
			f.noTranscoding = true
		}, func(err error) bool { return limitScope(err) == livetv.LimitConversionOff }},
		"start timeout": {func(f *fixture) {
			f.feeder.ready = make(chan struct{})
		}, func(err error) bool { return errors.Is(err, livetv.ErrUpstreamUnavailable) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Config{StartTimeout: 100 * time.Millisecond})
			c.setup(f)
			source := f.source(t, 1)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Go(func() { _, errs[i] = f.join(t, fmt.Sprint("s", i), "c1", source, "") })
			}
			wg.Wait()
			for _, err := range errs {
				if !c.check(err) {
					t.Fatalf("join: %v", err)
				}
			}
			if attached := f.hub.Attached(); len(attached) != 0 {
				t.Fatalf("viewers of a failed start stayed attached: %v", attached)
			}
			waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
		})
	}
}

// TestATranscodeRunsOnceAndIsChargedToItsStarter: a transcoding
// rendition is one conversion, whatever its viewer count, and
// only the join that started it says so.
func TestATranscodeRunsOnceAndIsChargedToItsStarter(t *testing.T) {
	f := newFixture(t, Config{})
	f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	source := f.source(t, 2)
	first := f.mustJoin(t, "s1", "c1", source, "")
	second := f.mustJoin(t, "s2", "c1", source, "")
	if !first.StartedTranscode || second.StartedTranscode {
		t.Fatalf("started transcode: %v and %v, want the first only", first.StartedTranscode, second.StartedTranscode)
	}
	if n := f.hub.conversions(); n != 1 {
		t.Fatalf("%d conversions, want 1", n)
	}
}

// TestFeedFailureEndsTheSessions: a feed that fails for good ends its
// ingest, its slot is free, and the session service is told why.
func TestFeedFailureEndsTheSessions(t *testing.T) {
	f := newFixture(t, Config{})
	source := f.source(t, 1)
	attached := f.mustJoin(t, "s1", "c1", source, "")
	f.mustJoin(t, "s2", "c1", source, "")
	f.feeder.fail <- livetv.ErrUpstreamUnavailable
	call := <-f.ended
	if call.reason != livetv.EndUpstreamLost || !slices.Equal(call.ids, []string{"s1", "s2"}) {
		t.Fatalf("told %+v", call)
	}
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
	if _, err := f.hub.Rendition(attached.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
		t.Fatalf("rendition: %v", err)
	}
}

// TestEndChannelAndClose: a source change ends its channel's sessions, and
// closing the hub ends the rest; every slot is given back once.
func TestEndChannelAndClose(t *testing.T) {
	f := newFixture(t, Config{})
	source := f.source(t, 2)
	f.mustJoin(t, "s1", "c1", source, "")
	f.mustJoin(t, "s2", "c2", source, "")
	if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	if call := <-f.ended; call.reason != livetv.EndSourceChanged || !slices.Equal(call.ids, []string{"s1"}) {
		t.Fatalf("told %+v", call)
	}
	if err := f.hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if call := <-f.ended; call.reason != livetv.EndServerStopped || !slices.Equal(call.ids, []string{"s2"}) {
		t.Fatalf("told %+v", call)
	}
	f.owners.releasedOnce(t)
	if _, err := f.join(t, "s3", "c3", source, ""); !errors.Is(err, livetv.ErrNotAvailable) {
		t.Fatalf("join after close: %v", err)
	}
}

// TestCapacityEventsAreFolded: a burst of changes is told once, and a change
// after the interval is told again.
func TestCapacityEventsAreFolded(t *testing.T) {
	var told atomic.Int32
	f := newFixture(t, Config{CapacityEvery: 200 * time.Millisecond, OnCapacityChanged: func(context.Context) { told.Add(1) }})
	source := f.source(t, 4)
	for i := range 4 {
		f.mustJoin(t, fmt.Sprint("s", i), fmt.Sprint("c", i), source, "")
	}
	waitFor(t, func() bool { return told.Load() == 1 })
	time.Sleep(100 * time.Millisecond) //nolint:forbidigo // a negative check: within the folding interval nothing more may be told, which only time can show.
	if n := told.Load(); n != 1 {
		t.Fatalf("a burst of changes was told %d times", n)
	}
	_ = f.hub.Leave(t.Context(), "s0")
	waitFor(t, func() bool { return told.Load() == 2 })
}

// TestSlotsUnderConcurrentViewers runs viewers that join, leave and switch
// channels at random on two sources, one of a single stream, with a short
// grace period. Upstream connections of a source never exceed its limit,
// and once everything has ended every claim was given back exactly once.
// Run it under -race.
func TestSlotsUnderConcurrentViewers(t *testing.T) {
	t.Run("copy", func(t *testing.T) { concurrentViewers(t, false) })
	// Every channel transcoded, on a node that takes one job: its place is freed
	// from grace and released first as the stream slots are.
	t.Run("transcode", func(t *testing.T) { concurrentViewers(t, true) })
}

func concurrentViewers(t *testing.T, transcode bool) {
	f := newFixture(t, Config{Grace: 2 * time.Millisecond, StartTimeout: 5 * time.Second})

	if transcode {
		transcoding(f, 1)
	}
	sources := []string{f.source(t, 1), f.source(t, 2)}
	limits := map[string]int{sources[0]: 1, sources[1]: 2}
	channels := []struct{ id, source string }{{"a1", sources[0]}, {"a2", sources[0]}, {"b1", sources[1]}, {"b2", sources[1]}, {"b3", sources[1]}}
	var joined, refused atomic.Int64
	var wg sync.WaitGroup
	for viewer := range 12 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(viewer), 7))
			current, n := "", 0
			for range 60 {
				n++
				session := fmt.Sprintf("v%d-%d", viewer, n)
				channel := channels[rng.IntN(len(channels))]
				replace := ""
				if current != "" && rng.IntN(2) == 0 {
					replace = current
				}
				_, err := f.join(t, session, channel.id, channel.source, replace)
				switch {
				case err == nil:
					joined.Add(1)
					if replace != "" {
						// The hub detached the replaced session.
						current = ""
					}
					if current != "" {
						_ = f.hub.Leave(context.Background(), current)
					}
					current = session
				case limitScope(err) != "":
					refused.Add(1)
				default:
					t.Errorf("join: %v", err)
					return
				}
				if rng.IntN(4) == 0 && current != "" {
					_ = f.hub.Leave(context.Background(), current)
					current = ""
				}
			}
			if current != "" {
				_ = f.hub.Leave(context.Background(), current)
			}
		})
	}
	wg.Wait()
	if err := f.hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, maxOpen := f.feeder.stats()
	for source, limit := range limits {
		if maxOpen[source] > limit {
			t.Errorf("source with limit %d had %d connections at once", limit, maxOpen[source])
		}
	}
	f.owners.releasedOnce(t)
	if joined.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("joined %d, refused %d: the run should reach both", joined.Load(), refused.Load())
	}
	t.Logf("joined %d, refused %d", joined.Load(), refused.Load())
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // the poll interval of waitFor, which waits on observable state.
	}
}

// TestUnwatchedChannelsGiveWay: a channel of a source that nobody watches
// (in its grace period) gives way to any new channel of that source, not
// only at a full limit or on its own viewer's switch: the source's limit is
// the administrator's figure, and an account that allows fewer streams
// would see both. A start also waits for a channel of the source still
// closing.
func TestUnwatchedChannelsGiveWay(t *testing.T) {
	t.Run("a start beside a channel in its grace period", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.source(t, 6)
		first := f.mustJoin(t, "a", "c1", source, "")
		_ = f.hub.Leave(t.Context(), "a")
		f.mustJoin(t, "b", "c2", source, "")
		if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
			t.Fatalf("the channel in its grace period: %v", err)
		}
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections of the source at once", maxOpen[source])
		}
	})
	t.Run("a switch beside another viewer's channel in its grace period", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.source(t, 6)
		f.mustJoin(t, "other", "c1", source, "")
		_ = f.hub.Leave(t.Context(), "other")
		f.mustJoin(t, "a", "c2", source, "")
		f.mustJoin(t, "b", "c3", source, "a")
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections of the source at once", maxOpen[source])
		}
	})
	t.Run("a start beside a channel still closing", func(t *testing.T) {
		f := newFixture(t, Config{})
		f.feeder.hold = make(chan struct{})
		source := f.source(t, 6)
		f.mustJoin(t, "a", "c1", source, "")
		ended := make(chan error, 1)
		go func() { ended <- f.hub.EndChannel(context.Background(), "c1") }()
		for slices.Contains(f.hub.Attached(), "a") {
			runtime.Gosched()
		}
		go func() {
			time.Sleep(100 * time.Millisecond) //nolint:forbidigo // the old connection takes a moment to close
			close(f.feeder.hold)
		}()
		f.mustJoin(t, "b", "c2", source, "")
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		if _, maxOpen := f.feeder.stats(); maxOpen[source] != 1 {
			t.Fatalf("%d connections of the source at once", maxOpen[source])
		}
	})
	t.Run("another source's channel keeps its grace period", func(t *testing.T) {
		f := newFixture(t, Config{})
		source, other := f.source(t, 6), f.source(t, 6)
		first := f.mustJoin(t, "a", "c1", source, "")
		_ = f.hub.Leave(t.Context(), "a")
		f.mustJoin(t, "b", "c9", other, "")
		if state := f.hub.ingestState(first.IngestID); state != livetv.IngestGrace {
			t.Fatalf("another source's start ended the grace period: %s", state)
		}
	})
}

// TestAnUnwatchedChannelDoesNotRedial: a channel in its grace period whose
// upstream drops ends, rather than dial again for nobody and drop, on an
// account that allows fewer streams, a channel somebody watches.
func TestAnUnwatchedChannelDoesNotRedial(t *testing.T) {
	f := newFixture(t, Config{})
	f.feeder.redial = make(chan chan struct{})
	source := f.source(t, 6)
	first := f.mustJoin(t, "a", "c1", source, "")
	_ = f.hub.Leave(t.Context(), "a")
	ack := make(chan struct{})
	f.feeder.redial <- ack
	<-ack
	if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
		t.Fatalf("an unwatched channel that redialed: %v", err)
	}
}

// TestWaitsForClosingChannelsAreNoLimit: a start that waits for one channel
// of its source after another to close (no limit refused it) is not
// refused as if the server's limit were full.
func TestWaitsForClosingChannelsAreNoLimit(t *testing.T) {
	f := newFixture(t, Config{})

	source := f.source(t, 20)
	const closing = 10
	holds := map[string]chan struct{}{}
	for i := range closing {
		channel := fmt.Sprint("c", i)
		holds[channel] = make(chan struct{})
		f.mustJoin(t, fmt.Sprint("v", i), channel, source, "")
	}
	f.feeder.mu.Lock()
	f.feeder.holdFor = holds
	f.feeder.mu.Unlock()
	end := func(i int) {
		go func() { _ = f.hub.EndChannel(context.Background(), fmt.Sprint("c", i)) }()
		for slices.Contains(f.hub.Attached(), fmt.Sprint("v", i)) {
			runtime.Gosched()
		}
	}
	// One channel of the source is closing at a time: the next starts to
	// close before the last is let go, so the start waits for each in turn.
	end(0)
	go func() {
		for i := 1; i < closing; i++ {
			end(i)
			time.Sleep(5 * time.Millisecond) //nolint:forbidigo // the start is waiting on the last one
			close(holds[fmt.Sprint("c", i-1)])
		}
		close(holds[fmt.Sprint("c", closing-1)])
	}()
	if _, err := f.join(t, "new", "c-new", source, ""); err != nil {
		t.Errorf("a start that waited for %d channels to close: %v", closing, err)
	}
}

func (f *fixture) tunerSource(t *testing.T, limit int) string {
	t.Helper()
	source, err := f.sources.CreateSource(context.Background(), tv.SourceKindTuner, livetv.SourceEdit{StreamLimit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	return source.ID
}

// TestATunerKeepsItsGracePeriod: a tuner's limit is its tuner count, read
// from the device, so its channels keep the warm grace period below the
// limit: a switch opens the new channel first, a start beside a channel in
// its grace period leaves it, and flipping back finds it warm. At the
// limit a switch still releases first, and a channel nobody watches whose
// upstream drops still ends.
func TestATunerKeepsItsGracePeriod(t *testing.T) {
	t.Run("a switch below the limit opens first", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.tunerSource(t, 2)
		f.mustJoin(t, "a", "c1", source, "")
		next := f.mustJoin(t, "b", "c2", source, "a")
		if next.ReleasedFirst {
			t.Fatalf("a tuner's switch below its limit released first: %+v", next)
		}
		_ = f.hub.Leave(t.Context(), "a")
		back := f.mustJoin(t, "c", "c1", source, "b")
		if !back.Shared {
			t.Fatalf("flipping back did not find the channel warm: %+v", back)
		}
	})
	t.Run("a start beside a channel in its grace period leaves it", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.tunerSource(t, 2)
		first := f.mustJoin(t, "a", "c1", source, "")
		_ = f.hub.Leave(t.Context(), "a")
		f.mustJoin(t, "b", "c2", source, "")
		if state := f.hub.ingestState(first.IngestID); state != livetv.IngestGrace {
			t.Fatalf("a tuner's channel in its grace period: %s", state)
		}
	})
	t.Run("a switch at the limit releases first", func(t *testing.T) {
		f := newFixture(t, Config{})
		source := f.tunerSource(t, 1)
		f.mustJoin(t, "a", "c1", source, "")
		if next := f.mustJoin(t, "b", "c2", source, "a"); !next.ReleasedFirst {
			t.Fatalf("a tuner's switch at its limit: %+v", next)
		}
	})
	t.Run("an unwatched channel does not redial", func(t *testing.T) {
		f := newFixture(t, Config{})
		f.feeder.redial = make(chan chan struct{})
		source := f.tunerSource(t, 2)
		first := f.mustJoin(t, "a", "c1", source, "")
		_ = f.hub.Leave(t.Context(), "a")
		ack := make(chan struct{})
		f.feeder.redial <- ack
		<-ack
		if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
			t.Fatalf("an unwatched tuner channel that redialed: %v", err)
		}
	})
}

// slowStops is a packager whose renditions take until release to stop, as
// a packager slow to exit does.
type slowStops struct {
	livetvfake.Packager
	release chan struct{}
}

type slowStop struct {
	livetv.Rendition
	release chan struct{}
}

func (p *slowStops) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.Packager.Start(ctx, req)
	return &slowStop{Rendition: r, release: p.release}, err
}

func (r *slowStop) Stop(ctx context.Context) error {
	<-r.release
	return r.Rendition.Stop(ctx)
}

// TestAStartWaitsOnlyForTheConnection: a start on a playlist source waits
// for a channel of the source to close its upstream connection, not for
// the rest of its teardown (its packager stopping), which the provider
// never sees.
func TestAStartWaitsOnlyForTheConnection(t *testing.T) {
	f := newFixture(t, Config{})
	slow := &slowStops{release: make(chan struct{})}
	f.parts.Packager = slow
	source := f.source(t, 6)
	f.mustJoin(t, "a", "c1", source, "")
	ended := make(chan error, 1)
	go func() { ended <- f.hub.EndChannel(context.Background(), "c1") }()
	for slices.Contains(f.hub.Attached(), "a") {
		runtime.Gosched()
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := f.hub.Join(ctx, livetv.JoinRequest{SessionID: "b", ChannelID: "c2", SourceID: source, UserID: 1})
	if err != nil || time.Since(start) > 500*time.Millisecond {
		t.Errorf("a start beside a channel whose packager is slow to stop: %v after %v", err, time.Since(start))
	}
	close(slow.release)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestIndependentSourceLimits(t *testing.T) {
	f := newFixture(t, Config{})
	f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	a, b := f.source(t, 1), f.source(t, 1)
	f.mustJoin(t, "a", "c1", a, "")
	f.mustJoin(t, "b", "c2", b, "")
	if _, err := f.join(t, "c", "c3", a, ""); limitScope(err) != livetv.LimitSource {
		t.Fatalf("second channel from first source: %v", err)
	}
}

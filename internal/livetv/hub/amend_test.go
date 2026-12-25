package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// rendition is a Rendition a test ends: Ready when the test says (at once
// when the packager is ready), and ended with the error it gives. It keeps
// the context it was started under.
type rendition struct {
	id    string
	plan  livetv.RenditionPlan
	info  livetv.StreamInfo
	input func() livetv.RingReader
	ctx   context.Context //nolint:containedctx // the test reads the context the hub started the rendition under.
	ready chan struct{}
	done  chan struct{}
	// stops holds Stop until it is closed.
	stops chan struct{}

	// restarts is how many new epochs the packager started, and base the
	// epoch it numbers on from.
	restarts            atomic.Int64
	clip                atomic.Bool // what RepeatingClip answers
	base                int64
	readyOnce, doneOnce sync.Once
	mu                  sync.Mutex
	err                 error
}

func (r *rendition) ID() string                  { return r.id }
func (r *rendition) Plan() livetv.RenditionPlan  { return r.plan }
func (r *rendition) Inventory() livetv.Inventory { return livetv.Inventory{} }
func (r *rendition) Epoch() int64                { return r.base + 1 + r.restarts.Load() }
func (r *rendition) Ready() <-chan struct{}      { return r.ready }
func (r *rendition) Master() []byte              { return nil }
func (r *rendition) RepeatingClip() bool         { return r.clip.Load() }
func (r *rendition) Done() <-chan struct{}       { return r.done }
func (r *rendition) makeReady()                  { r.readyOnce.Do(func() { close(r.ready) }) }
func (r *rendition) OpenSegment(context.Context, int64, string) (livetv.Segment, error) {
	return livetv.Segment{}, livetv.ErrNotFound
}

func (r *rendition) Playlist(context.Context, int64, time.Duration) (livetv.Playlist, error) {
	return livetv.Playlist{}, nil
}

func (r *rendition) Stop(context.Context) error {
	if r.stops != nil {
		<-r.stops
	}
	r.end(nil)
	return nil
}

func (r *rendition) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// end ends the rendition with err; Ready closes too, as for a rendition
// that ended first.
func (r *rendition) end(err error) {
	r.doneOnce.Do(func() {
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
		close(r.done)
		r.makeReady()
	})
}

// packager starts renditions a test drives. With holdReady they are not
// ready until the test says so, and with holdStop they take until it is closed
// to stop.
type packager struct {
	holdReady bool
	holdStop  chan struct{}
	startErr  error
	mu        sync.Mutex
	started   []*rendition
	made      chan *rendition
}

func newPackager() *packager { return &packager{made: make(chan *rendition, 16)} }

func (p *packager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	if p.startErr != nil {
		return nil, p.startErr
	}
	p.mu.Lock()
	r := &rendition{base: req.AfterEpoch, id: fmt.Sprint("r", len(p.started)+1), plan: req.Plan, info: req.Info, input: req.Input, ctx: ctx, ready: make(chan struct{}), done: make(chan struct{}),
		stops: p.holdStop}
	p.started = append(p.started, r)
	p.mu.Unlock()
	if !p.holdReady {
		r.makeReady()
	}
	p.made <- r
	return r, nil
}

func (p *packager) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.started)
}

// playability records the marks the hub makes.
type playability struct {
	mu    sync.Mutex
	marks map[string]livetv.Unplayable
}

func (p *playability) MarkUnplayable(_ context.Context, channelID string, mark livetv.Unplayable) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.marks == nil {
		p.marks = map[string]livetv.Unplayable{}
	}
	p.marks[channelID] = mark
	return nil
}

func (p *playability) Unplayable(_ context.Context, channelID string, _ time.Time) (livetv.Unplayable, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mark, ok := p.marks[channelID]
	return mark, ok, nil
}

func (p *playability) marked(channelID string) bool {
	_, ok, _ := p.Unplayable(context.Background(), channelID, time.Time{})
	return ok
}

func withPackager(f *fixture) (*packager, *playability) {
	p, marks := newPackager(), &playability{}
	f.parts.Packager, f.parts.Playability = p, marks
	return p, marks
}

// TestViewersAreAnsweredOnceTheRenditionIsReady: a start answers its
// viewers when the rendition is Ready, under the ingest's own context, so
// the request that started the channel can end and the rendition runs on.
func TestViewersAreAnsweredOnceTheRenditionIsReady(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	request, done := context.WithCancel(context.Background())
	joined := make(chan error, 1)
	go func() {
		_, err := f.hub.Join(request, livetv.JoinRequest{SessionID: "s1", ChannelID: "c1", SourceID: source, UserID: 1})
		joined <- err
	}()
	r := <-p.made
	select {
	case err := <-joined:
		t.Fatalf("a viewer was answered before the rendition was ready: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	r.makeReady()
	if err := <-joined; err != nil {
		t.Fatal(err)
	}
	done()
	if r.ctx.Err() != nil {
		t.Fatal("the rendition ran under the request's context")
	}
}

// TestARenditionThatEndsBeforeItIsReady: the waiting viewers are answered
// by why: unsupported (and the channel is marked), or a 503 to retry for a
// packager that failed or a full scratch space; a stream that changed is
// planned again and then plays.
func TestARenditionThatEndsBeforeItIsReady(t *testing.T) {
	for _, c := range []struct {
		err    error
		want   error
		marked bool
	}{
		{livetv.ErrUnsupportedSource, livetv.ErrUnsupportedSource, true},
		{livetv.ErrPackagerFailed, livetv.ErrUpstreamUnavailable, false},
		{livetv.ErrScratchFull, livetv.ErrUpstreamUnavailable, false},
		// The transcode node was lost: not a server without live TV.
		{livetv.ErrNotAvailable, livetv.ErrUpstreamUnavailable, false},
		{livetv.ErrStreamChanged, nil, false},
	} {
		t.Run(c.err.Error(), func(t *testing.T) {
			f := newFixture(t, Config{})
			p, marks := withPackager(f)
			p.holdReady = true
			source := f.source(t, 1)
			go func() {
				r := <-p.made
				r.end(c.err)
				if next := <-p.made; next != nil {
					next.makeReady()
				}
			}()
			_, err := f.join(t, "s1", "c1", source, "")
			if c.want == nil && (err != nil || p.count() != 2) {
				t.Fatalf("after a stream change: %v with %d renditions; want it planned again", err, p.count())
			}
			if c.want != nil && (!errors.Is(err, c.want) || marks.marked("c1") != c.marked) {
				t.Fatalf("join: %v, marked %v", err, marks.marked("c1"))
			}
			if c.want != nil {
				p.made <- nil
				waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
			}
		})
	}
	t.Run("scratch full at start", func(t *testing.T) {
		f := newFixture(t, Config{})
		p, _ := withPackager(f)
		p.startErr = livetv.ErrScratchFull
		if _, err := f.join(t, "s1", "c1", f.source(t, 1), ""); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Fatalf("join: %v", err)
		}
	})
}

// TestAPackagerBeginsWithAllTheSourceGave: the packager that opens a channel
// reads from the first picture of what the source sent when it was dialed, and
// so does one planned again for the same stream before anybody watched. One
// that begins again, or is planned for another stream, reads from the newest.
func TestAPackagerBeginsWithAllTheSourceGave(t *testing.T) {
	first, newest := cat(tables(streamTypeH264), idrUnit(), pUnit()), cat(tables(streamTypeH264), recoveryUnit(), pUnit())
	for name, c := range map[string]struct {
		err  error
		want []byte
	}{
		"refused as a copy": {livetv.ErrStreamChanged, first},
		"another stream":    {&livetv.StreamChangeError{Info: livetv.StreamInfo{VideoCodec: "h264", Width: 640}, Cause: livetv.ErrStreamChanged}, newest},
	} {
		t.Run(name, func(t *testing.T) {
			ring := NewRingOf(livetv.RingBytes)
			writeAll(t, ring, first, newest)
			f := newFixture(t, Config{NewRing: func() livetv.Ring { return ring }})
			p, _ := withPackager(f)
			p.holdReady = true
			reads := make(chan []byte, 4)
			go func() {
				r := <-p.made
				reads <- firstTwo(t, r.input())
				reads <- firstTwo(t, r.input())
				r.end(c.err)
				next := <-p.made
				reads <- firstTwo(t, next.input())
				next.makeReady()
			}()
			f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
			for i, want := range [][]byte{first, newest, c.want} {
				if got := <-reads; !bytes.Equal(got[:len(want)], want) {
					t.Errorf("read %d of the packagers began elsewhere", i+1)
				}
			}
		})
	}
}

// TestAChannelsGapIsKnownAtItsNextStart: what a rendition measured is what the
// channel's next one is started with. A short look that finds less takes half of
// it back, one too short to say takes nothing, and two days take the rest.
func TestAChannelsGapIsKnownAtItsNextStart(t *testing.T) {
	now := time.Now()
	f := newFixture(t, Config{Grace: time.Millisecond, Now: func() time.Time { return now }})
	p := &gapPackager{packager: newPackager()}
	f.parts.Packager = p
	source := f.source(t, 1)
	watch := func(channel string, measured time.Duration) time.Duration {
		t.Helper()
		p.measured = measured
		f.mustJoin(t, "s", channel, source, "")
		if err := f.hub.Leave(t.Context(), "s"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
		return p.given
	}
	watch("c1", 16*time.Second)
	if got := watch("c2", 0); got != 0 {
		t.Errorf("another channel is started with a gap of %v", got)
	}
	if got := watch("c1", 2*time.Second); got != 16*time.Second {
		t.Errorf("the channel's second start is given %v", got)
	}
	if got := watch("c1", 0); got != 8*time.Second {
		t.Errorf("after an even look, %v", got)
	}
	if got := watch("c1", 0); got != 8*time.Second {
		t.Errorf("after one too short to say, %v", got)
	}
	now = now.Add(gapKnownFor + time.Second)
	if got := watch("c1", 0); got != 0 {
		t.Errorf("two days later, %v", got)
	}
}

// gapPackager keeps the gap its last rendition was given, and has each measure
// one.
type gapPackager struct {
	*packager
	given, measured time.Duration
}

func (p *gapPackager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	p.given = req.Gap
	r, err := p.packager.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return gapRendition{r.(*rendition), p.measured}, nil
}

type gapRendition struct {
	*rendition
	measured time.Duration
}

func (r gapRendition) Decision() livetv.Decision { return livetv.Decision{Plan: r.plan} }
func (r gapRendition) Stats() livetv.RenditionStats {
	return livetv.RenditionStats{Epochs: 1, Gap: r.measured}
}

// TestARunningRenditionEndsAsTheContractSays: a stream that changed is
// planned again on the same ingest, its sessions kept, as a conversion while
// the new plan transcodes and as a copy once it no longer
// does; one the server cannot play ends its sessions as unsupported and
// marks the channel; a packager that failed ends them as ingest_ended.
func TestARunningRenditionEndsAsTheContractSays(t *testing.T) {
	t.Run("stream changed", func(t *testing.T) {
		f := newFixture(t, Config{})
		p, _ := withPackager(f)
		source := f.source(t, 1)
		attached := f.mustJoin(t, "s1", "c1", source, "")
		first := <-p.made
		// The feed reports the stream as it now is, then the packager finds
		// it no longer fits its plan.
		f.hub.mu.Lock()
		in := f.hub.byID[attached.IngestID]
		f.hub.mu.Unlock()
		f.hub.setReconnecting(in, false, livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"})
		first.end(livetv.ErrStreamChanged)
		second := <-p.made
		if !second.plan.Transcodes() || f.hub.conversions() != 1 || !f.hub.IsAttached("s1") {
			t.Fatalf("after a change to a stream that needs a transcode: %+v, %+v, attached %v", second.plan, f.owners.Usage(), f.hub.IsAttached("s1"))
		}
		f.hub.setReconnecting(in, false, plainStream)
		second.end(livetv.ErrStreamChanged)
		third := <-p.made
		if third.plan.Transcodes() || f.hub.conversions() != 0 || !f.hub.IsAttached("s1") {
			t.Fatalf("after a change back: %+v, %+v", third.plan, f.owners.Usage())
		}
		// The packager hands it over just before the hub holds it.
		waitFor(t, func() bool {
			r, err := f.hub.Rendition(attached.IngestID)
			return err == nil && r.ID() == third.ID()
		})
	})
	for _, c := range []struct {
		err    error
		reason livetv.EndReason
		marked bool
	}{
		{nil, livetv.EndServerStopped, false},
		{livetv.ErrUnsupportedSource, livetv.EndUnsupported, true},
		{livetv.ErrPackagerFailed, livetv.EndIngestEnded, false},
		{livetv.ErrScratchFull, livetv.EndIngestEnded, false},
	} {
		name := "orderly shutdown"
		if c.err != nil {
			name = c.err.Error()
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Config{})
			p, marks := withPackager(f)
			f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
			(<-p.made).end(c.err)
			if call := <-f.ended; call.reason != c.reason || !slices.Equal(call.ids, []string{"s1"}) || marks.marked("c1") != c.marked {
				t.Fatalf("told %+v, marked %v", call, marks.marked("c1"))
			}
			waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
		})
	}
}

// A running copy can outlive the settings it started with. Turning transcoding
// off disallows a new transcode when the stream changes.
func TestReplanUsesTheCurrentTranscodeSwitch(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	joined := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	first := <-p.made
	f.mu.Lock()
	f.noTranscoding = true
	f.mu.Unlock()
	f.hub.mu.Lock()
	in := f.hub.byID[joined.IngestID]
	f.hub.mu.Unlock()
	f.hub.setReconnecting(in, false, livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"})
	first.end(livetv.ErrStreamChanged)
	select {
	case next := <-p.made:
		t.Fatalf("started another rendition with transcoding off: %+v", next.plan)
	case ended := <-f.ended:
		if ended.reason != livetv.EndIngestEnded || f.hub.conversions() != 0 {
			t.Fatalf("end %q, %d conversions", ended.reason, f.hub.conversions())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no replan decision")
	}
}

// TestASessionReleasedFirstIsToldWhenTheSwitchFails: a switch that released
// its old channel first and then failed tells the session service that the
// old session ended as replaced.
func TestASessionReleasedFirstIsToldWhenTheSwitchFails(t *testing.T) {
	f := newFixture(t, Config{})
	source := f.source(t, 1)
	f.mustJoin(t, "a", "c1", source, "")
	f.parts.Feeder = &livetvfake.Feeder{Err: livetv.ErrUpstreamDenied}
	if _, err := f.join(t, "b", "c2", source, "a"); !errors.Is(err, livetv.ErrUpstreamDenied) {
		t.Fatalf("the switch: %v", err)
	}
	if call := <-f.ended; call.reason != livetv.EndReplaced || !slices.Equal(call.ids, []string{"a"}) {
		t.Fatalf("told %+v", call)
	}
}

// TestEndIngestOfEndsItForEveryViewer: a refused starter's ingest ends for
// those who joined it too, and they are told.
func TestEndIngestOfEndsItForEveryViewer(t *testing.T) {
	f := newFixture(t, Config{})
	source := f.source(t, 2)
	f.mustJoin(t, "starter", "t1", source, "")
	f.mustJoin(t, "joiner", "t1", source, "")
	if err := f.hub.EndIngestOf(t.Context(), "starter", livetv.EndIngestEnded); err != nil {
		t.Fatal(err)
	}
	if call := <-f.ended; call.reason != livetv.EndIngestEnded || !slices.Equal(call.ids, []string{"joiner", "starter"}) {
		t.Fatalf("told %+v", call)
	}
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
}

// TestTheRingHoldsTheContractsSize: an ingest's ring holds RingBytes.
func TestTheRingHoldsTheContractsSize(t *testing.T) {
	r, ok := NewRing().(*Ring)
	if !ok || r.limit != livetv.RingBytes || livetv.RingBytes != 32<<20 {
		t.Fatalf("ring limit %d, contract %d", r.limit, livetv.RingBytes)
	}
}

// TestAReplanToATranscodeIsAdmittedFirst: a running copy that must become a
// transcode is admitted, as a join that starts a transcode is, before the
// transcode starts. Refused, its viewers are told ingest_ended and nothing
// is transcoded; admitted, the admitter was given the viewers.
func TestAReplanToATranscodeIsAdmittedFirst(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		t.Run(map[bool]string{true: "refused", false: "admitted"}[refuse], func(t *testing.T) {
			f := newFixture(t, Config{})
			p, _ := withPackager(f)
			asked := make(chan []string, 1)
			f.hub.SetTranscodeAdmitter(func(_ context.Context, ids []string) error {
				asked <- ids
				if refuse {
					return &livetv.LimitError{Scope: livetv.LimitAccount}
				}
				return nil
			})
			attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
			first := <-p.made
			if first.plan.Transcodes() {
				t.Fatal("the first plan transcodes")
			}
			f.hub.mu.Lock()
			in := f.hub.byID[attached.IngestID]
			f.hub.mu.Unlock()
			f.hub.setReconnecting(in, false, livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"})
			first.end(livetv.ErrStreamChanged)
			select {
			case ids := <-asked:
				if !slices.Equal(ids, []string{"s1"}) {
					t.Fatalf("asked for %v", ids)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the transcode was not admitted before it started")
			}
			if refuse {
				if call := <-f.ended; call.reason != livetv.EndIngestEnded || !slices.Equal(call.ids, []string{"s1"}) {
					t.Fatalf("told %+v", call)
				}
				waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
				if p.count() != 1 || f.hub.conversions() != 0 {
					t.Fatalf("%d renditions, usage %+v", p.count(), f.owners.Usage())
				}
				return
			}
			if second := <-p.made; !second.plan.Transcodes() || f.hub.conversions() != 1 || !f.hub.IsAttached("s1") {
				t.Fatalf("after admission: %+v, %+v", second.plan, f.owners.Usage())
			}
		})
	}
}

// Asking the accounts of a conversion's viewers takes a moment, and someone may
// join meanwhile. They are asked too before the channel ends for everyone:
// when its payer left, and when a channel that plays needs converting.
func TestAViewerWhoJoinsWhileTheOthersAreAskedIsAskedToo(t *testing.T) {
	mpeg2 := livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	for _, replan := range []bool{false, true} {
		t.Run(map[bool]string{false: "the payer left", true: "a channel that plays"}[replan], func(t *testing.T) {
			f := newFixture(t, Config{})
			p, _ := withPackager(f)
			if !replan {
				f.feeder.info = mpeg2
			}
			source := f.source(t, 1)
			var asked [][]string
			answered := make(chan struct{})
			f.hub.SetTranscodeAdmitter(func(_ context.Context, ids []string) error {
				if asked = append(asked, ids); len(asked) == 1 {
					f.mustJoin(t, "late", "c1", source, "")
					return &livetv.LimitError{Scope: livetv.LimitConversionOff}
				}
				close(answered)
				return nil
			})
			attached := f.mustJoin(t, "s1", "c1", source, "")
			first := <-p.made
			if replan {
				f.hub.mu.Lock()
				in := f.hub.byID[attached.IngestID]
				f.hub.mu.Unlock()
				f.hub.setReconnecting(in, false, mpeg2)
				first.end(livetv.ErrStreamChanged)
			} else {
				f.hub.PassCharge(t.Context(), attached.IngestID)
			}
			select {
			case <-answered:
			case call := <-f.ended:
				t.Fatalf("ended %v as %s, asked %v", call.ids, call.reason, asked)
			case <-time.After(5 * time.Second):
				t.Fatalf("nobody was asked again: %v", asked)
			}
			if len(asked) != 2 || !slices.Equal(asked[0], []string{"s1"}) || !slices.Equal(asked[1], []string{"late"}) {
				t.Fatalf("asked %v", asked)
			}
			if replan {
				<-p.made
			}
			if !f.hub.IsAttached("late") || !f.hub.IsAttached("s1") {
				t.Fatalf("attached %v", f.hub.Attached())
			}
		})
	}
}

// An account that may not convert may watch what another converts. Somebody
// can start the channel while the account is asked: it joins them.
func TestARefusedConversionJoinsOneThatBeganMeanwhile(t *testing.T) {
	f := newFixture(t, Config{})
	f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	source := f.source(t, 1)
	f.mustJoin(t, "before", "c1", source, "")
	if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	attached, err := f.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "s1", ChannelID: "c1", SourceID: source, UserID: 1,
		MayTranscode: func(context.Context) error {
			f.mustJoin(t, "other", "c1", source, "")
			return &livetv.LimitError{Scope: livetv.LimitConversionOff}
		}})
	if err != nil || !attached.Shared || attached.StartedTranscode {
		t.Fatalf("the join: %+v, %v", attached, err)
	}
}

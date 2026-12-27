package hub

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// byParts is a packager whose renditions can be begun on, and are ready, when
// the test says so.
type byParts struct {
	livetvfake.Packager
	made chan *inParts
}

func (p *byParts) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.Packager.Start(ctx, req)
	made := &inParts{Rendition: r, opened: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
	p.made <- made
	return made, err
}

type inParts struct {
	livetv.Rendition
	opened, ready, done chan struct{}

	mu  sync.Mutex
	err error
}

func (r *inParts) Opened() <-chan struct{} { return r.opened }
func (r *inParts) Ready() <-chan struct{}  { return r.ready }
func (r *inParts) Done() <-chan struct{}   { return r.done }
func (r *inParts) QuickMaster() []byte     { return r.Master() }

func (r *inParts) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, _ livetv.Await) (livetv.Playlist, error) {
	return r.Playlist(ctx, epoch, window)
}
func (r *inParts) AwaitPart(context.Context, int64, string) bool { return false }

func (r *inParts) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// fail ends it as a rendition that failed: Ready closes too.
func (r *inParts) fail(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
	close(r.done)
	close(r.ready)
}

type joined struct {
	attached livetv.Attachment
	err      error
}

func (f *fixture) joinWith(t *testing.T, session, source string, quick bool) <-chan joined {
	t.Helper()
	out := make(chan joined, 1)
	go func() {
		attached, err := f.hub.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: "c1", SourceID: source, UserID: 1,
			Capabilities: livetv.ClientCapabilities{QuickStart: quick}})
		out <- joined{attached, err}
	}()
	return out
}

// A player that takes parts begins as soon as there is one. Any other is let in
// when the channel is ready, as ever: it can do nothing with less.
func TestAPlayerThatTakesPartsIsLetInFirst(t *testing.T) {
	f := newFixture(t, Config{})
	packager := &byParts{made: make(chan *inParts, 1)}
	f.parts.Packager = packager
	source := f.source(t, 1)
	quick, plain := f.joinWith(t, "quick", source, true), f.joinWith(t, "plain", source, false)
	rendition := <-packager.made
	waitFor(t, func() bool { return len(f.hub.Attached()) == 2 })
	select {
	case got := <-quick:
		t.Fatalf("let in with nothing to show: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}

	close(rendition.opened)
	if got := <-quick; got.err != nil || got.attached.State != livetv.IngestReady || !got.attached.InParts {
		t.Fatalf("the player that takes parts: %+v", got)
	}
	// One that comes now has nothing to wait for either.
	if got := <-f.joinWith(t, "late", source, true); got.err != nil || got.attached.State != livetv.IngestReady || !got.attached.Shared {
		t.Fatalf("the next one: %+v", got)
	}
	select {
	case got := <-plain:
		t.Fatalf("let in before the channel is ready: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
	close(rendition.ready)
	if got := <-plain; got.err != nil || got.attached.State != livetv.IngestReady || got.attached.InParts {
		t.Fatalf("the player that takes no parts: %+v", got)
	}
}

// What was opened can turn out not to be a copy players could be given, and is set
// up anew. Who comes then waits for that, and is not let in with nothing to show.
func TestAChannelThatIsSetUpAnewIsWaitedForAgain(t *testing.T) {
	f := newFixture(t, Config{})
	packager := &byParts{made: make(chan *inParts, 2)}
	f.parts.Packager = packager
	source := f.source(t, 1)
	first := f.joinWith(t, "first", source, true)
	refused := <-packager.made
	close(refused.opened)
	if got := <-first; got.err != nil {
		t.Fatal(got.err)
	}
	refused.fail(livetv.ErrStreamChanged)
	again := <-packager.made
	late := f.joinWith(t, "late", source, true)
	waitFor(t, func() bool { return len(f.hub.Attached()) == 2 })
	select {
	case got := <-late:
		t.Fatalf("let in with nothing to show: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
	close(again.opened)
	if got := <-late; got.err != nil || got.attached.State != livetv.IngestReady {
		t.Fatalf("the one who came meanwhile: %+v", got)
	}
}

// Who was let in on the first parts can leave before the channel is ready. It is then
// one nobody watches, like any other: it is kept for the grace period, gives its place
// to who needs it, and is not dialed again.
func TestAChannelLeftBeforeItIsReadyIsOneNobodyWatches(t *testing.T) {
	left := func(t *testing.T, cfg Config) (*fixture, string, livetv.Attachment, *inParts) {
		t.Helper()
		f := newFixture(t, cfg)
		f.feeder.redial = make(chan chan struct{})
		packager := &byParts{made: make(chan *inParts, 2)}
		f.parts.Packager = packager
		source := f.source(t, 1)
		quick := f.joinWith(t, "quick", source, true)
		rendition := <-packager.made
		close(rendition.opened)
		got := <-quick
		if got.err != nil {
			t.Fatal(got.err)
		}
		_ = f.hub.Leave(t.Context(), "quick")
		return f, source, got.attached, rendition
	}
	t.Run("kept for the grace period", func(t *testing.T) {
		f, source, first, rendition := left(t, Config{})
		if state := f.hub.ingestState(first.IngestID); state != livetv.IngestGrace {
			t.Fatalf("state after the only viewer left: %s", state)
		}
		close(rendition.ready)
		if again := <-f.joinWith(t, "back", source, true); again.err != nil || again.attached.IngestID != first.IngestID {
			t.Fatalf("back within the grace period: %+v", again)
		}
	})
	t.Run("ended after it", func(t *testing.T) {
		f, _, _, _ := left(t, Config{Grace: 20 * time.Millisecond})
		waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
	})
	t.Run("not dialed again", func(t *testing.T) {
		f, _, first, _ := left(t, Config{})
		ack := make(chan struct{})
		f.feeder.redial <- ack
		<-ack
		if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
			t.Fatalf("a channel nobody watches was dialed again: %v", err)
		}
	})
}

// When it is a conversion that it is set up as, the viewers who watch are asked to
// pay for it first, as those of any running channel are.
func TestAViewerWhoWasLetInIsAskedBeforeTheChannelIsConverted(t *testing.T) {
	f := newFixture(t, Config{})
	packager := &byParts{made: make(chan *inParts, 2)}
	f.parts.Packager = packager
	f.hub.SetTranscodeAdmitter(func(context.Context, []string) error { return &livetv.LimitError{Scope: livetv.LimitConversions} })
	quick := f.joinWith(t, "quick", f.source(t, 1), true)
	copied := <-packager.made
	close(copied.opened)
	if got := <-quick; got.err != nil || got.attached.StartedTranscode {
		t.Fatalf("%+v", got)
	}
	copied.fail(&livetv.StreamChangeError{Info: livetv.StreamInfo{VideoCodec: "h264", Interlaced: true}, Cause: livetv.ErrStreamChanged})
	if ended := <-f.ended; !slices.Contains(ended.ids, "quick") {
		t.Errorf("ended %+v", ended)
	}
	if len(packager.made) != 0 {
		t.Error("the channel was converted for somebody who may not have that")
	}
}

// A channel can still fail once somebody watches its first parts. Their session
// ends like any whose channel is lost, and who waits is told why.
func TestAChannelThatFailsAfterItsFirstPart(t *testing.T) {
	f := newFixture(t, Config{})
	packager := &byParts{made: make(chan *inParts, 1)}
	f.parts.Packager = packager
	source := f.source(t, 1)
	quick, plain := f.joinWith(t, "quick", source, true), f.joinWith(t, "plain", source, false)
	rendition := <-packager.made
	waitFor(t, func() bool { return len(f.hub.Attached()) == 2 })
	close(rendition.opened)
	if got := <-quick; got.err != nil {
		t.Fatal(got.err)
	}
	rendition.fail(livetv.ErrUnsupportedSource)
	if got := <-plain; !errors.Is(got.err, livetv.ErrUnsupportedSource) {
		t.Errorf("who waited is told %v", got.err)
	}
	select {
	case ended := <-f.ended:
		if !slices.Contains(ended.ids, "quick") {
			t.Errorf("ended %+v, and not the session that played", ended)
		}
	case <-time.After(5 * time.Second):
		t.Error("the session that played goes on with nothing")
	}
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 && len(f.hub.Attached()) == 0 })
}

// ratedParts is byParts, whose renditions say what they send.
type ratedParts struct {
	byParts
	bitrate int64
}

type rated struct {
	*inParts
	bitrate int64
}

func (r rated) Decision() livetv.Decision    { return livetv.Decision{Source: hevcStream, Plan: r.Plan()} }
func (r rated) Stats() livetv.RenditionStats { return livetv.RenditionStats{OutputBitrate: r.bitrate} }

func (p *ratedParts) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.byParts.Start(ctx, req)
	return rated{r.(*inParts), p.bitrate}, err
}

// What a copy of H.265 had the last time says nothing sure of what it has now, and a player
// that was let in is not asked again. One that takes so much and no more waits until it is
// known.
func TestAPlayerWithALimitWaitsForTheRateOfTheCopy(t *testing.T) {
	f := newHEVCFixture(t, Config{Grace: time.Millisecond})
	packager := &ratedParts{byParts: byParts{made: make(chan *inParts, 4)}, bitrate: 4_000_000}
	f.parts.Packager = packager
	join := func(session string, limit int64) <-chan joined {
		out := make(chan joined, 1)
		go func() {
			attached, err := f.tune(t.Context(), session, "c1", livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, QuickStart: true, MaxBitrate: limit})
			out <- joined{attached, err}
		}()
		return out
	}
	before := join("before", 0)
	made := <-packager.made
	close(made.opened)
	close(made.ready)
	if got := <-before; got.err != nil {
		t.Fatal(got.err)
	}
	if err := f.hub.Leave(t.Context(), "before"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.hub.Ingests()) == 0 })

	packager.bitrate = 15_000_000
	limited := join("limited", 8_000_000)
	copied := <-packager.made
	waitFor(t, func() bool { return len(f.hub.Attached()) == 1 })
	close(copied.opened)
	if got := <-join("free", 0); got.err != nil {
		t.Fatal(got.err)
	}
	select {
	case got := <-limited:
		t.Fatalf("let in by what the last copy had: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
	close(copied.ready)
	converted := <-packager.made
	close(converted.opened)
	close(converted.ready)
	if got := <-limited; got.err != nil {
		t.Fatal(got.err)
	}
	if output, why := f.hub.SessionOutput("limited"); output != livetv.OutputCommon || why != livetv.NotThatFast {
		t.Errorf("given %s (%q), of 15 Mbit/s with a limit of 8", output, why)
	}
}

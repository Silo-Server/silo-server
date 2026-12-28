package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// hevcStream is a channel with two outputs: its H.265 copied, and H.264 made
// from it.
var hevcStream = livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, Width: 3840, Height: 2160, AudioCodec: "aac",
	AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}

var takesHEVC = livetv.ClientCapabilities{VideoCodecs: []string{livetv.VideoHEVC}}

// copyPlanner is the fake planner, which finds no copy once unsafe is set, as
// the real one does after one failed.
type copyPlanner struct {
	livetvfake.Planner
	unsafe *atomic.Bool
}

func (p copyPlanner) PlanHEVC(info livetv.StreamInfo) (livetv.RenditionPlan, bool) {
	plan, ok := p.Planner.PlanHEVC(info)
	return plan, ok && !p.unsafe.Load()
}

func (p copyPlanner) CopyUnsafeReason(livetv.StreamInfo) string {
	if p.unsafe.Load() {
		return livetv.CopyUnsafeSets
	}
	return ""
}

type hevcFixture struct {
	*fixture
	p      *packager
	unsafe *atomic.Bool
	source string
	marks  *playability
}

func newHEVCFixture(t *testing.T, cfg Config) *hevcFixture {
	t.Helper()
	f := &hevcFixture{fixture: newFixture(t, cfg), unsafe: &atomic.Bool{}}
	f.p, f.marks = withPackager(f.fixture)
	f.parts.Planner = copyPlanner{unsafe: f.unsafe}
	f.feeder.info = hevcStream
	f.source = f.fixture.source(t, 1)
	return f
}

func (f *hevcFixture) tune(ctx context.Context, session, channel string, caps livetv.ClientCapabilities) (livetv.Attachment, error) {
	return f.hub.Join(ctx, livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: f.source, UserID: 1, Capabilities: caps})
}

// watch joins a session, and answers the rendition it is given.
func (f *hevcFixture) watch(t *testing.T, session string, caps livetv.ClientCapabilities) *rendition {
	t.Helper()
	if _, err := f.tune(t.Context(), session, "c1", caps); err != nil {
		t.Fatalf("%s: %v", session, err)
	}
	return f.plays(t, session)
}

func (f *hevcFixture) plays(t *testing.T, session string) *rendition {
	t.Helper()
	r, err := f.hub.SessionRendition(session)
	if err != nil {
		t.Fatalf("%s: %v", session, err)
	}
	return r.(*rendition)
}

func (r *rendition) running() bool {
	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

// become is the stream of channel c1 changing while its feed runs.
func (f *hevcFixture) become(info livetv.StreamInfo) {
	f.hub.mu.Lock()
	in := f.hub.byChannel["c1"]
	f.hub.mu.Unlock()
	f.hub.setReconnecting(in, false, info)
}

// onlyFeed fails unless the channel has taken one stream of its source.
func (f *hevcFixture) onlyFeed(t *testing.T) {
	t.Helper()
	if feeds, _ := f.feeder.stats(); feeds != 1 {
		t.Errorf("%d feeds opened, want one for both outputs", feeds)
	}
}

// Each kind of player gets its output from one stream of the source. An output
// starts for the first who needs it and stops after the last, and only the one
// that encodes counts as a conversion. Nothing of that touches the other.
func TestAChannelRunsTheOutputsItsViewersNeed(t *testing.T) {
	f := newHEVCFixture(t, Config{Grace: 20 * time.Millisecond})
	copied := f.watch(t, "tv", takesHEVC)
	if copied.plan.Output() != livetv.OutputHEVC || f.hub.conversions() != 0 || f.p.count() != 1 {
		t.Fatalf("a player that takes HEVC: %+v, %+v, %d packagers", copied.plan, f.owners.Usage(), f.p.count())
	}
	converted := f.watch(t, "browser", livetv.ClientCapabilities{})
	if !converted.plan.Transcodes() || f.hub.conversions() != 1 || f.plays(t, "tv") != copied || !copied.running() {
		t.Fatalf("beside one that does not: %+v, %+v", converted.plan, f.owners.Usage())
	}
	if again := f.watch(t, "phone", livetv.ClientCapabilities{}); again != converted {
		t.Fatal("the second viewer of the conversion got another")
	}
	_ = f.hub.Leave(t.Context(), "phone")
	if !converted.running() {
		t.Fatal("stopped while somebody watches")
	}
	_ = f.hub.Leave(t.Context(), "browser")
	waitFor(t, func() bool { return !converted.running() && f.hub.conversions() == 0 })
	if !copied.running() || f.plays(t, "tv") != copied {
		t.Fatal("the copy stopped with the conversion")
	}
	// The other way round: the conversion goes on without the copy.
	converted = f.watch(t, "browser", livetv.ClientCapabilities{})
	_ = f.hub.Leave(t.Context(), "tv")
	waitFor(t, func() bool { return !copied.running() })
	if !converted.running() || f.plays(t, "browser") != converted {
		t.Fatal("the conversion stopped with the copy")
	}
	f.onlyFeed(t)
	select {
	case told := <-f.ended:
		t.Fatalf("told %+v", told)
	default:
	}
}

// Nobody has seen anything of a channel that is only being opened. So each output
// that starts for its first viewers reads all the source gave when it was dialed.
// One that starts beside another that plays goes on from the newest picture.
func TestAnOutputThatOpensTheChannelReadsAllOfIt(t *testing.T) {
	next := pes(videoPID, hevcP, false)
	first, newest := cat(tables(streamTypeHEVC), hevcStart(), next), cat(tables(streamTypeHEVC), hevcStart(), next, next)
	players := map[livetv.Output]livetv.ClientCapabilities{livetv.OutputCommon: {}, livetv.OutputHEVC: takesHEVC}
	for opens, joins := range map[livetv.Output]livetv.Output{livetv.OutputCommon: livetv.OutputHEVC, livetv.OutputHEVC: livetv.OutputCommon} {
		for name, together := range map[string]bool{"one plays when the other starts": false, "both open it": true} {
			t.Run(fmt.Sprintf("%s first, %s", opens, name), func(t *testing.T) {
				ring := NewRingOf(livetv.RingBytes)
				writeAll(t, ring, first, newest)
				f := newHEVCFixture(t, Config{NewRing: func() livetv.Ring { return ring }})
				f.p.holdReady = true
				var joined sync.WaitGroup
				defer joined.Wait()
				start := func(session string, kind livetv.Output) *rendition {
					joined.Go(func() {
						if _, err := f.tune(context.Background(), session, "c1", players[kind]); err != nil {
							t.Errorf("%s: %v", session, err)
						}
					})
					r := <-f.p.made
					if got := r.plan.Output(); got != kind {
						t.Errorf("%s started the %s output", session, got)
					}
					return r
				}
				reads := func(r *rendition, want []byte) {
					t.Helper()
					if got := firstTwo(t, r.input()); !bytes.HasPrefix(got, want) {
						t.Errorf("the %s output begins elsewhere", r.plan.Output())
					}
				}
				one := start("a", opens)
				reads(one, first)
				if !together {
					one.makeReady()
					joined.Wait()
				}
				other := start("b", joins)
				if together {
					reads(other, first)
				} else {
					reads(other, newest)
				}
				reads(other, newest) // it begins again
				one.makeReady()
				other.makeReady()
			})
		}
	}
}

// What the copy finds of how unevenly a channel arrives holds for both outputs,
// also while it runs. What a conversion finds may be its own doing: one too slow
// for its channel leaves gaps that the source doesn't. So it holds for
// conversions, and never keeps a player of the copy waiting.
func TestTheCopyIsNotGivenTheGapOfAConversion(t *testing.T) {
	const measured = 16 * time.Second
	type gaps map[livetv.Output]time.Duration
	players := map[livetv.Output]livetv.ClientCapabilities{livetv.OutputCommon: {}, livetv.OutputHEVC: takesHEVC}
	for _, tc := range []struct {
		name  string
		first livetv.Output
		stays bool
		given gaps
	}{
		{"a copy ran before", livetv.OutputHEVC, false, gaps{livetv.OutputHEVC: measured, livetv.OutputCommon: measured}},
		{"a conversion ran before", livetv.OutputCommon, false, gaps{livetv.OutputHEVC: 0, livetv.OutputCommon: measured}},
		{"a copy runs beside it", livetv.OutputHEVC, true, gaps{livetv.OutputCommon: measured}},
		{"a conversion runs beside it", livetv.OutputCommon, true, gaps{livetv.OutputHEVC: 0}},
	} {
		for starts, want := range tc.given {
			t.Run(fmt.Sprintf("%s, the %s output starts", tc.name, starts), func(t *testing.T) {
				f := newHEVCFixture(t, Config{Grace: time.Millisecond})
				p := &gapPackager{packager: f.p, measured: measured}
				f.parts.Packager = p
				watch := func(session string, kind livetv.Output) time.Duration {
					t.Helper()
					if _, err := f.tune(t.Context(), session, "c1", players[kind]); err != nil {
						t.Fatal(err)
					}
					return p.given
				}
				if got := watch("first", tc.first); got != 0 {
					t.Errorf("the channel's first start is given a gap of %v", got)
				}
				if !tc.stays {
					_ = f.hub.Leave(t.Context(), "first")
					waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
				}
				if got := watch("next", starts); got != want {
					t.Errorf("given a gap of %v, want %v", got, want)
				}
			})
		}
	}
}

// A start waits for more to begin on while it has the time. One whose source took
// long to answer has not, and is not given the gap. The channel's other output
// starts later, with time of its own.
func TestAStartWithNoTimeLeftIsNotGivenTheGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHEVCFixture(t, Config{Grace: time.Millisecond})
		p := &gapPackager{packager: f.p, measured: 16 * time.Second}
		f.parts.Packager = p
		tune := func(session string, caps livetv.ClientCapabilities) {
			if _, err := f.tune(context.Background(), session, "c1", caps); err != nil {
				t.Errorf("%s: %v", session, err)
			}
		}
		tune("a", takesHEVC)
		_ = f.hub.Leave(t.Context(), "a")
		time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock

		f.feeder.ready = make(chan struct{})
		var late sync.WaitGroup
		late.Go(func() { tune("tv", takesHEVC) })
		time.Sleep(livetv.StartTimeout/2 + time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		f.feeder.ready <- struct{}{}
		late.Wait()
		if p.given != 0 {
			t.Errorf("a start with less than half its time left is given a gap of %v", p.given)
		}
		tune("browser", livetv.ClientCapabilities{})
		if p.given != 16*time.Second {
			t.Errorf("the output that starts later is given a gap of %v", p.given)
		}
	})
}

// Only a start can run out of time. An output that is planned again while it is
// watched, long after its start, is still given the gap.
func TestAnOutputPlannedAgainLaterIsGivenTheGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		p := &gapPackager{packager: f.p, measured: 16 * time.Second}
		f.parts.Packager = p
		if _, err := f.tune(context.Background(), "tv", "c1", takesHEVC); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * livetv.StartTimeout) //nolint:forbidigo // synctest: moves the bubble's fake clock
		(<-f.p.made).end(livetv.ErrStreamChanged)
		synctest.Wait()
		if n := f.p.count(); n != 2 || p.given != 16*time.Second {
			t.Errorf("after %d packagers, the last was given a gap of %v", n, p.given)
		}
		_ = f.hub.Leave(context.Background(), "tv")
	})
}

// What the player says it takes decides: the codec, HDR, the size, and the bitrate,
// which shows only once the copy runs.
func TestTheCopyFitsThePlayer(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps livetv.ClientCapabilities
		want livetv.Output
		why  string
		hdr  string
	}{
		{name: "no HEVC", want: livetv.OutputCommon, why: livetv.NotDeclared},
		{name: "HEVC", caps: takesHEVC, want: livetv.OutputHEVC},
		{name: "HEVC on an SDR screen, of an HDR10 channel", caps: takesHEVC, want: livetv.OutputCommon, why: livetv.NotHDR, hdr: livetv.DynamicRangeHDR10},
		{name: "HEVC and HDR10, of an HDR10 channel", want: livetv.OutputHEVC, hdr: livetv.DynamicRangeHDR10,
			caps: livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, DynamicRanges: []string{livetv.DynamicRangeHDR10}}},
		{name: "HEVC and HDR10, of an HLG channel", want: livetv.OutputCommon, why: livetv.NotHDR, hdr: livetv.DynamicRangeHLG,
			caps: livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, DynamicRanges: []string{livetv.DynamicRangeHDR10}}},
		{name: "HEVC at 2160p", want: livetv.OutputHEVC,
			caps: livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, MaxWidth: 3840, MaxHeight: 2160, MaxBitrate: 20_000_000}},
		{name: "HEVC at 1080p", caps: livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, MaxHeight: 1080}, want: livetv.OutputCommon, why: livetv.NotThatLarge},
		{name: "HEVC at 10 Mbit/s", want: livetv.OutputCommon, why: livetv.NotThatFast,
			caps: livetv.ClientCapabilities{VideoCodecs: takesHEVC.VideoCodecs, MaxBitrate: 10_000_000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHEVCFixture(t, Config{})
			f.feeder.info.DynamicRange = tc.hdr
			f.parts.Packager = measuredPackager{f.p}
			attached, err := f.tune(t.Context(), "s1", "c1", tc.caps)
			if err != nil {
				t.Fatal(err)
			}
			r, err := f.hub.SessionRendition("s1")
			if err != nil || r.Plan().Output() != tc.want || r.ID() != attached.RenditionID {
				t.Fatalf("given %+v (%v), answered %s; want %s", r, err, attached.RenditionID, tc.want)
			}
			if output, why := f.hub.SessionOutput("s1"); output != tc.want || why != tc.why {
				t.Errorf("says %s, %q", output, why)
			}
			if attached.StartedTranscode != (tc.want == livetv.OutputCommon) {
				t.Errorf("charged %v for %s", attached.StartedTranscode, tc.want)
			}
			f.onlyFeed(t)
		})
	}
}

// measuredPackager's renditions say they send 15 Mbit/s.
type measuredPackager struct{ *packager }

type measuredRendition struct{ *rendition }

func (r measuredRendition) Decision() livetv.Decision {
	return livetv.Decision{Source: r.info, Plan: r.plan}
}
func (r measuredRendition) Stats() livetv.RenditionStats {
	return livetv.RenditionStats{Epochs: 1, OutputBitrate: 15_000_000}
}

func (p measuredPackager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.packager.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return measuredRendition{r.(*rendition)}, nil
}

// A player that takes the copy never waits for a conversion that is starting.
func TestTheCopyDoesNotWaitForAConversion(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.p.holdReady = true
	browser := make(chan error, 1)
	go func() {
		_, err := f.tune(context.Background(), "browser", "c1", livetv.ClientCapabilities{})
		browser <- err
	}()
	slow := <-f.p.made
	tv := make(chan error, 1)
	go func() {
		_, err := f.tune(context.Background(), "tv", "c1", takesHEVC)
		tv <- err
	}()
	copied := <-f.p.made
	copied.makeReady()
	if err := <-tv; err != nil {
		t.Fatalf("the player that takes the copy: %v", err)
	}
	if state, _ := f.hub.SessionState("tv"); state != livetv.IngestReady {
		t.Fatalf("its state while the conversion starts: %s", state)
	}
	if state, _ := f.hub.SessionState("browser"); state != livetv.IngestStarting {
		t.Fatalf("the other's: %s", state)
	}
	slow.makeReady()
	if err := <-browser; err != nil {
		t.Fatal(err)
	}
}

// A player that comes late into the start of a slow conversion, and takes the
// copy, has the whole time a start may take, not what the conversion left.
func TestALatePlayerOfTheCopyHasItsOwnTimeToStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		f.p.holdReady = true
		join := func(session string, caps livetv.ClientCapabilities) (<-chan error, *rendition) {
			answer := make(chan error, 1)
			go func() {
				_, err := f.tune(context.Background(), session, "c1", caps)
				answer <- err
			}()
			return answer, <-f.p.made
		}
		browser, _ := join("browser", livetv.ClientCapabilities{})
		time.Sleep(livetv.StartTimeout - time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		tv, copied := join("tv", takesHEVC)
		if err := <-browser; !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Fatalf("a conversion that never got ready answered %v", err)
		}
		copied.makeReady()
		if err := <-tv; err != nil {
			t.Fatalf("a second later the copy was ready: %v", err)
		}
	})
}

// The stream turns into H.265 while its conversion starts. A waiting player
// that takes it is moved to the copy, and answered when that is ready, not when
// the conversion is.
func TestAPlayerMovedDuringTheStartWaitsForItsOwnOutput(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	f.p.holdReady = true
	answers := map[string]chan error{}
	for session, caps := range map[string]livetv.ClientCapabilities{"browser": {}, "tv": takesHEVC} {
		answer := make(chan error, 1)
		answers[session] = answer
		go func() {
			_, err := f.tune(context.Background(), session, "c1", caps)
			answer <- err
		}()
	}
	first := <-f.p.made
	waitFor(t, func() bool { return len(f.hub.Attached()) == 2 })
	f.become(hevcStream)
	first.end(livetv.ErrStreamChanged)
	for range 2 { // the copy, and a conversion that never gets ready
		if r := <-f.p.made; r.plan.Output() == livetv.OutputHEVC {
			r.makeReady()
		}
	}
	select {
	case err := <-answers["tv"]:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the player waits on for the conversion")
	}
}

// A conversion that may not start, or fails, is its own viewers' trouble: they
// are told why, and the copy plays on. Its rest keeps out only those who need
// it.
func TestAConversionFailsAlone(t *testing.T) {
	playsOn := func(t *testing.T, f *hevcFixture, copied *rendition) {
		t.Helper()
		if !copied.running() || f.plays(t, "tv") != copied || f.owners.Usage().Claims != 1 {
			t.Error("the copy did not play on")
		}
		f.onlyFeed(t)
	}
	t.Run("not allowed", func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		copied := f.watch(t, "tv", takesHEVC)
		f.mu.Lock()
		f.noTranscoding = true
		f.mu.Unlock()
		if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); limitScope(err) != livetv.LimitConversionOff {
			t.Fatalf("answered %v", err)
		}
		playsOn(t, f, copied)
		// Nor is one who takes the copy refused for it before the channel runs.
		if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
			t.Fatal(err)
		}
		f.watch(t, "tablet", takesHEVC)
	})
	t.Run("too large", func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		copied := f.watch(t, "tv", takesHEVC)
		f.p.startErr = livetv.ErrTooLargeToConvert
		if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); !errors.Is(err, livetv.ErrTooLargeToConvert) {
			t.Fatalf("answered %v", err)
		}
		if f.marks.marked("c1") {
			t.Error("the channel is marked, which keeps everyone out")
		}
		playsOn(t, f, copied)
	})
	t.Run("too large once its stream changed", func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		copied := f.watch(t, "tv", takesHEVC)
		converted := f.watch(t, "browser", livetv.ClientCapabilities{})
		f.p.startErr = livetv.ErrTooLargeToConvert
		converted.end(livetv.ErrStreamChanged)
		if told := <-f.ended; !slices.Equal(told.ids, []string{"browser"}) {
			t.Fatalf("told %+v", told)
		}
		waitFor(t, func() bool { return f.hub.conversions() == 0 })
		if f.marks.marked("c1") {
			t.Error("the channel is marked, which keeps everyone out")
		}
		playsOn(t, f, copied)
	})
	for _, c := range []struct {
		name         string
		err, refused error
		rest         livetv.RestReason
	}{
		{"fails while it runs", livetv.ErrPackagerFailed, livetv.ErrUpstreamUnavailable, livetv.RestPackagerFailed},
		{"is too slow", livetv.ErrConversionTooSlow, livetv.ErrConversionTooSlow, livetv.RestTooSlow},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHEVCFixture(t, Config{})
			copied := f.watch(t, "tv", takesHEVC)
			converted := f.watch(t, "browser", livetv.ClientCapabilities{})
			converted.end(c.err)
			if told := <-f.ended; !slices.Equal(told.ids, []string{"browser"}) || told.reason != livetv.EndIngestEnded {
				t.Fatalf("told %+v", told)
			}
			waitFor(t, func() bool { return f.hub.conversions() == 0 })
			playsOn(t, f, copied)
			if rests := f.hub.Resting(t.Context()); len(rests) != 1 || rests[0].Output != livetv.OutputCommon || rests[0].Reason != c.rest {
				t.Fatalf("resting %+v", rests)
			}
			if _, err := f.tune(t.Context(), "phone", "c1", livetv.ClientCapabilities{}); !errors.Is(err, c.refused) {
				t.Fatalf("a conversion that rests answered %v", err)
			}
			if f.marks.marked("c1") {
				t.Error("the channel is marked, which keeps everyone out")
			}
			if got := f.watch(t, "tablet", takesHEVC); got != copied {
				t.Fatal("the rest kept out a player that takes the copy")
			}
		})
	}
	t.Run("is too slow before it is ready", func(t *testing.T) {
		f := newHEVCFixture(t, Config{})
		f.p.holdReady = true
		answer := make(chan error, 1)
		go func() {
			_, err := f.tune(context.Background(), "browser", "c1", livetv.ClientCapabilities{})
			answer <- err
		}()
		(<-f.p.made).end(livetv.ErrConversionTooSlow)
		if err := <-answer; !errors.Is(err, livetv.ErrConversionTooSlow) {
			t.Fatalf("answered %v", err)
		}
		if rests := f.hub.Resting(t.Context()); len(rests) != 1 || rests[0].Reason != livetv.RestTooSlow || f.marks.marked("c1") {
			t.Fatalf("resting %+v, marked %v", rests, f.marks.marked("c1"))
		}
	})
}

// slowPlanner plans less for a conversion that was too slow, as the real one
// does.
type slowPlanner struct {
	copyPlanner
	slow *atomic.Bool
}

func (p slowPlanner) Plan(info livetv.StreamInfo) (livetv.RenditionPlan, error) {
	plan, err := p.copyPlanner.Plan(info)
	plan.Width, plan.Height = 1920, 1080
	if p.slow.Load() {
		plan.Width, plan.Height = 1280, 720
	}
	return plan, err
}

func (p slowPlanner) TooSlow(_ livetv.StreamInfo, plan livetv.RenditionPlan) bool {
	return plan.Height > 720 && p.slow.CompareAndSwap(false, true)
}

// A conversion that is too slow goes on with a smaller picture for the same
// viewers, on the same connection. Only when that is too slow as well does it
// end and rest.
func TestATooSlowConversionGoesOnSmaller(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.parts.Planner = slowPlanner{copyPlanner{unsafe: f.unsafe}, &atomic.Bool{}}
	full := f.watch(t, "browser", livetv.ClientCapabilities{})
	full.end(livetv.ErrConversionTooSlow)
	var smaller *rendition
	waitFor(t, func() bool {
		r, err := f.hub.SessionRendition("browser")
		smaller, _ = r.(*rendition)
		return err == nil && smaller != nil && smaller != full
	})
	if plan := smaller.Plan(); plan.Height != 720 {
		t.Fatalf("goes on as %+v", plan)
	}
	f.onlyFeed(t)
	if rests := f.hub.Resting(t.Context()); len(rests) != 0 {
		t.Fatalf("resting %+v while it plays", rests)
	}
	if report, _ := f.hub.SessionReport("browser"); report.Decision.Replanned == nil || report.Decision.Replanned.Reason != livetv.ReasonTooSlow {
		t.Errorf("replanned %+v", report.Decision.Replanned)
	}
	smaller.end(livetv.ErrConversionTooSlow)
	if told := <-f.ended; !slices.Equal(told.ids, []string{"browser"}) || told.reason != livetv.EndIngestEnded {
		t.Fatalf("told %+v", told)
	}
	if rests := f.hub.Resting(t.Context()); len(rests) != 1 || rests[0].Reason != livetv.RestTooSlow {
		t.Fatalf("resting %+v", rests)
	}
}

// One that ends to make room for an earlier conversion takes no processor time
// again at once, and one past the replan limit rests as what it is.
func TestATooSlowConversionThatMayNotGoOnRests(t *testing.T) {
	for name, end := range map[string]func(*hevcFixture, *rendition){
		"it made room": func(_ *hevcFixture, r *rendition) { r.end(livetv.ErrConversionMadeRoom) },
		"it was planned again too often": func(f *hevcFixture, r *rendition) {
			f.hub.mu.Lock()
			for range maxReplans {
				o := f.hub.byChannel["c1"].outputs[livetv.OutputCommon]
				o.replans = append(o.replans, time.Now())
			}
			f.hub.mu.Unlock()
			r.end(livetv.ErrConversionTooSlow)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHEVCFixture(t, Config{})
			planner := slowPlanner{copyPlanner{unsafe: f.unsafe}, &atomic.Bool{}}
			f.parts.Planner = planner
			end(f, f.watch(t, "browser", livetv.ClientCapabilities{}))
			if told := <-f.ended; told.reason != livetv.EndIngestEnded {
				t.Fatalf("told %+v", told)
			}
			if rests := f.hub.Resting(t.Context()); len(rests) != 1 || rests[0].Reason != livetv.RestTooSlow {
				t.Fatalf("resting %+v", rests)
			}
			if !planner.slow.Load() {
				t.Error("the next start is planned in full size")
			}
		})
	}
}

// What rests after a slow conversion is the conversion. A channel that comes
// back as H.264, which is only copied, keeps the viewers of its HEVC and takes
// new ones.
func TestASlowConversionsRestSparesACopy(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	copied := f.watch(t, "tv", takesHEVC)
	f.watch(t, "browser", livetv.ClientCapabilities{}).end(livetv.ErrConversionTooSlow)
	<-f.ended
	f.become(plainStream)
	copied.end(livetv.ErrStreamChanged)
	waitFor(t, func() bool {
		r, err := f.hub.SessionRendition("tv")
		return err == nil && r != livetv.Rendition(copied)
	})
	f.watch(t, "phone", livetv.ClientCapabilities{})
	select {
	case told := <-f.ended:
		t.Fatalf("told %+v", told)
	default:
	}
	// Nor does it once the channel was closed.
	if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	f.feeder.info = plainStream
	f.watch(t, "tablet", takesHEVC)
}

// A channel known to need a conversion that is switched off is refused before
// the source is dialed, or the channel a viewer is on is closed for it.
func TestAChannelThatMayNotBeConvertedIsNotDialedForIt(t *testing.T) {
	var off atomic.Bool
	f := newHEVCFixture(t, Config{MayConvert: func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error {
		if off.Load() {
			return &livetv.LimitError{Scope: livetv.LimitConversionOff}
		}
		return nil
	}})
	f.watch(t, "browser", livetv.ClientCapabilities{})
	if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	off.Store(true)
	if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); limitScope(err) != livetv.LimitConversionOff {
		t.Fatalf("answered %v", err)
	}
	f.onlyFeed(t)
}

// A server too small for a channel finds out once in a while. Until it asks
// again, a player that needs the conversion is refused before the channel it
// watches is closed or the source is dialed.
func TestAChannelTooLargeToConvertIsNotDialedForIt(t *testing.T) {
	now := time.Now()
	f := newHEVCFixture(t, Config{Now: func() time.Time { return now }})
	f.p.startErr = livetv.ErrTooLargeToConvert
	refused := func(what string, dialed int) {
		t.Helper()
		if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); !errors.Is(err, livetv.ErrTooLargeToConvert) {
			t.Fatalf("%s: %v", what, err)
		}
		if feeds, _ := f.feeder.stats(); feeds != dialed {
			t.Fatalf("%s: %d feeds opened, want %d", what, feeds, dialed)
		}
	}
	refused("the first start", 1)
	refused("the next", 1)
	now = now.Add(tooLargeFor)
	refused("one much later", 2)
	f.p.startErr = nil
	f.watch(t, "tv", takesHEVC)
}

// A copy fails alone too.
func TestACopyFailsAlone(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	converted := f.watch(t, "browser", livetv.ClientCapabilities{})
	f.watch(t, "tv", takesHEVC).end(livetv.ErrPackagerFailed)
	if told := <-f.ended; !slices.Equal(told.ids, []string{"tv"}) {
		t.Fatalf("told %+v", told)
	}
	if !converted.running() || f.plays(t, "browser") != converted {
		t.Fatal("the conversion did not play on")
	}
	f.onlyFeed(t)
}

// A source that sends nothing to play rests its channel for every player,
// whichever output theirs would be, and the channel is listed once.
func TestASourceWithNothingToPlayRestsTheWholeChannel(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.watch(t, "tv", takesHEVC)
	if err := f.hub.EndChannel(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	f.parts.Feeder = &livetvfake.Feeder{Err: livetv.ErrStreamUnreadable}
	if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); !errors.Is(err, livetv.ErrUpstreamUnavailable) || resting(err) {
		t.Fatalf("the start that found nothing: %v", err)
	}
	for _, caps := range []livetv.ClientCapabilities{takesHEVC, {}} {
		if _, err := f.tune(t.Context(), "next", "c1", caps); !resting(err) {
			t.Errorf("a start of %v while the channel rests: %v", caps.VideoCodecs, err)
		}
	}
	if rests := f.hub.Resting(t.Context()); len(rests) != 1 || rests[0].Output != wholeChannel {
		t.Errorf("resting %+v", rests)
	}
}

// A stream the packager finds it cannot copy after all, or that comes back as
// another codec, moves the copy's viewers to the common output, in their
// sessions. A conversion that starts for them is paid for by one of them.
func TestTheCopysViewersMoveWhenThereIsNone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *hevcFixture)
		slots  int
		reason livetv.PlanReasonCode
	}{
		{"unsafe to copy", func(f *hevcFixture) { f.unsafe.Store(true) }, 1, livetv.ReasonCopyUnsafe},
		{"H.264 now", func(f *hevcFixture) { f.become(plainStream) }, 0, livetv.ReplanStreamChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHEVCFixture(t, Config{})
			asked := make(chan []string, 1)
			f.hub.SetTranscodeAdmitter(func(_ context.Context, ids []string) error { asked <- ids; return nil })
			copied := f.watch(t, "tv", takesHEVC)
			f.watch(t, "tablet", takesHEVC)
			tc.change(f)
			copied.end(livetv.ErrStreamChanged)
			waitFor(t, func() bool {
				r, err := f.hub.SessionRendition("tv")
				return err == nil && r.Plan().Output() == livetv.OutputCommon
			})
			moved := f.plays(t, "tv")
			if f.plays(t, "tablet") != moved || !f.hub.IsAttached("tv") || moved.plan.Transcodes() != (tc.slots == 1) {
				t.Fatalf("moved to %+v", moved.plan)
			}
			if tc.slots == 1 {
				if ids := <-asked; !slices.Equal(ids, []string{"tablet", "tv"}) {
					t.Errorf("asked %v to pay", ids)
				}
			}
			if used := f.hub.conversions(); used != tc.slots {
				t.Errorf("%d slots taken, want %d", used, tc.slots)
			}
			if report, ok := f.hub.SessionReport("tv"); !ok || report.Decision.Replanned == nil || report.Decision.Replanned.Reason != tc.reason {
				t.Errorf("the report does not say why: %+v", report.Decision.Replanned)
			}
			f.onlyFeed(t)
			select {
			case told := <-f.ended:
				t.Fatalf("told %+v", told)
			default:
			}
		})
	}
}

// Nobody may pay for the conversion: the copy's viewers cannot go on, and the
// channel ends for them as it does for a conversion refused while it runs.
func TestAMoveNobodyMayPayForEndsTheSessions(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.hub.SetTranscodeAdmitter(func(context.Context, []string) error { return &livetv.LimitError{Scope: livetv.LimitConversions} })
	copied := f.watch(t, "tv", takesHEVC)
	f.unsafe.Store(true)
	copied.end(livetv.ErrStreamChanged)
	if told := <-f.ended; !slices.Equal(told.ids, []string{"tv"}) || told.reason != livetv.EndIngestEnded {
		t.Fatalf("told %+v", told)
	}
	waitFor(t, func() bool { return f.owners.Usage().Claims == 0 })
}

// The viewer a conversion was started for leaves before it is answered, and
// only viewers who were moved to it stay. It does not run on unpaid: one of
// them pays, or it ends for them. One who comes when they are gone, while they
// are still asked, pays as any starter does, and is not ended for them.
func TestAConversionItsStarterLeftIsPaidFor(t *testing.T) {
	refused := &livetv.LimitError{Scope: livetv.LimitConversions}
	for name, tc := range map[string]struct {
		answer error
		late   bool
	}{"by a moved viewer": {}, "by nobody": {answer: refused}, "by one who came later": {answer: refused, late: true}} {
		t.Run(name, func(t *testing.T) {
			f := newHEVCFixture(t, Config{})
			asked := make(chan []string, 4)
			f.hub.SetTranscodeAdmitter(func(_ context.Context, ids []string) error {
				asked <- ids
				if ids[0] != "tv" {
					return nil
				}
				if tc.late {
					_ = f.hub.Leave(context.Background(), "tv")
					if late, err := f.tune(context.Background(), "late", "c1", livetv.ClientCapabilities{}); err != nil || !late.StartedTranscode {
						t.Errorf("the one who came later: %+v, %v", late, err)
					}
				}
				return tc.answer
			})
			copied := f.watch(t, "tv", takesHEVC)
			<-f.p.made
			f.p.holdReady = true
			ctx, giveUp := context.WithCancel(context.Background())
			browser := make(chan error, 1)
			go func() {
				_, err := f.tune(ctx, "browser", "c1", livetv.ClientCapabilities{})
				browser <- err
			}()
			converted := <-f.p.made
			f.unsafe.Store(true)
			copied.end(livetv.ErrStreamChanged)
			waitFor(t, func() bool {
				r, err := f.hub.SessionRendition("tv")
				return err == nil && r == livetv.Rendition(converted)
			})
			giveUp()
			<-browser
			converted.makeReady()
			if ids := <-asked; !slices.Equal(ids, []string{"tv"}) {
				t.Fatalf("asked %v to pay", ids)
			}
			if tc.late {
				select {
				case ids := <-asked:
					if !slices.Equal(ids, []string{"late"}) || !f.hub.IsAttached("late") {
						t.Fatalf("asked %v, and %v watch", ids, f.hub.Attached())
					}
				case told := <-f.ended:
					t.Fatalf("told %+v", told)
				}
				return
			}
			if tc.answer == nil {
				if again, err := f.tune(t.Context(), "phone", "c1", livetv.ClientCapabilities{}); err != nil || again.StartedTranscode {
					t.Fatalf("charged twice: %+v, %v", again, err)
				}
				return
			}
			if told := <-f.ended; !slices.Equal(told.ids, []string{"tv"}) {
				t.Fatalf("told %+v", told)
			}
			waitFor(t, func() bool { return f.hub.conversions() == 0 })
		})
	}
}

// On a node that takes one job, a conversion nobody watches ends at once for another
// channel, though its own channel is still watched as a copy.
func TestAnUnwatchedConversionGivesItsPlaceUp(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.places(1)
	other := f.fixture.source(t, 1)
	copied := f.watch(t, "tv", takesHEVC)
	converted := f.watch(t, "browser", livetv.ClientCapabilities{})
	if _, err := f.join(t, "phone", "c2", other, ""); limitScope(err) != livetv.LimitConversions {
		t.Fatalf("a second conversion on a full node: %v", err)
	}
	_ = f.hub.Leave(t.Context(), "browser")
	f.mustJoin(t, "phone", "c2", other, "")
	if converted.running() || !copied.running() || f.hub.conversions() != 1 {
		t.Fatalf("conversion running %v, copy running %v, %+v", converted.running(), copied.running(), f.owners.Usage())
	}
}

// A conversion waits for the one before it to stop, which holds its place until
// then, also when somebody asked for one in between and gave up waiting.
func TestAConversionWaitsForTheOneBeforeIt(t *testing.T) {
	f := newHEVCFixture(t, Config{Grace: time.Millisecond})
	f.watch(t, "tv", takesHEVC)
	stopped := make(chan struct{})
	f.p.holdStop = stopped
	f.watch(t, "browser", livetv.ClientCapabilities{})
	<-f.p.made
	first := <-f.p.made
	f.p.holdStop = nil
	_ = f.hub.Leave(t.Context(), "browser")
	<-first.ctx.Done()

	ask := func(ctx context.Context, session string) <-chan error {
		answer := make(chan error, 1)
		go func() {
			_, err := f.tune(ctx, session, "c1", livetv.ClientCapabilities{})
			answer <- err
		}()
		waitFor(t, func() bool { return f.hub.IsAttached(session) })
		return answer
	}
	ctx, giveUp := context.WithCancel(context.Background())
	phone := ask(ctx, "phone")
	giveUp()
	<-phone
	tablet := ask(context.Background(), "tablet")
	select {
	case <-f.p.made:
		t.Error("a conversion started while the one before it still ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(stopped)
	if err := <-tablet; err != nil {
		t.Fatal(err)
	}
}

// A stop, or a source that is gone, ends the channel for all of its viewers.
func TestTheChannelsEndIsEveryViewers(t *testing.T) {
	f := newHEVCFixture(t, Config{})
	f.watch(t, "tv", takesHEVC)
	attached, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.StopIngest(t.Context(), attached.IngestID); err != nil {
		t.Fatal(err)
	}
	if told := <-f.ended; !slices.Equal(told.ids, []string{"browser", "tv"}) || told.reason != livetv.EndStoppedByAdmin {
		t.Fatalf("told %+v", told)
	}
	f.owners.releasedOnce(t)
}

// encoders counts the conversions that run at once, from their start until the
// packager has stopped.
type encoders struct {
	*livetvfake.Packager
	mu         sync.Mutex
	now, most  int
	copies     atomic.Int64
	stopsAfter time.Duration
}

type countedRendition struct {
	livetv.Rendition
	stop func()
}

func (r countedRendition) Stop(ctx context.Context) error {
	r.stop()
	return r.Rendition.Stop(ctx)
}

func (e *encoders) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := e.Packager.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	if !req.Plan.Transcodes() {
		e.copies.Add(1)
		return r, nil
	}
	e.mu.Lock()
	e.now++
	e.most = max(e.most, e.now)
	e.mu.Unlock()
	return countedRendition{r, sync.OnceFunc(func() {
		time.Sleep(e.stopsAfter) //nolint:forbidigo // an encoder takes a moment to go, and holds its place until then.
		e.mu.Lock()
		e.now--
		e.mu.Unlock()
	})}, nil
}

// TestOutputsUnderConcurrentViewers runs players of both kinds that join, leave
// and switch at random on two sources, with a node that converts one channel at once and a grace
// period so short that outputs stop and start all the time. A source never has
// more connections than its limit, two encoders never run at once, and every
// claim is given back once. Run it under -race.
func TestOutputsUnderConcurrentViewers(t *testing.T) {
	f := newFixture(t, Config{Grace: time.Millisecond, StartTimeout: 5 * time.Second})
	f.feeder.info = hevcStream
	running := &encoders{Packager: &livetvfake.Packager{}, stopsAfter: time.Millisecond}
	f.parts.Packager = running
	f.places(1)
	limits := map[string]int{f.source(t, 1): 1, f.source(t, 2): 2}
	type channel struct{ id, source string }
	var channels []channel
	for source := range limits {
		channels = append(channels, channel{source + "-1", source}, channel{source + "-2", source})
	}
	var joined, refused atomic.Int64
	var wg sync.WaitGroup
	for player := range 12 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(player), 11))
			caps := livetv.ClientCapabilities{}
			if player%2 == 0 {
				caps = takesHEVC
			}
			current := ""
			for n := range 60 {
				session, to, replace := fmt.Sprintf("p%d-%d", player, n), channels[rng.IntN(len(channels))], ""
				if rng.IntN(2) == 0 {
					replace = current
				}
				_, err := f.hub.Join(context.Background(), livetv.JoinRequest{SessionID: session, ChannelID: to.id, SourceID: to.source, UserID: 1,
					ReplaceSessionID: replace, Capabilities: caps})
				switch {
				case err == nil:
					joined.Add(1)
					_ = f.hub.Leave(context.Background(), current)
					current = session
				case limitScope(err) != "":
					refused.Add(1)
				default:
					t.Errorf("join: %v", err)
					return
				}
				if rng.IntN(4) == 0 {
					_ = f.hub.Leave(context.Background(), current)
				}
			}
			_ = f.hub.Leave(context.Background(), current)
		})
	}
	wg.Wait()
	if err := f.hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, maxOpen := f.feeder.stats()
	for source, limit := range limits {
		if maxOpen[source] > limit {
			t.Errorf("a source with limit %d had %d connections at once", limit, maxOpen[source])
		}
	}
	f.owners.releasedOnce(t)
	running.mu.Lock()
	defer running.mu.Unlock()
	if running.most > 1 || running.now != 0 {
		t.Errorf("%d encoders ran at once on a node that takes one, %d still run", running.most, running.now)
	}
	if joined.Load() == 0 || refused.Load() == 0 || running.most == 0 || running.copies.Load() == 0 {
		t.Fatalf("joined %d, refused %d, encoders %d, copies %d: the run should reach all", joined.Load(), refused.Load(), running.most, running.copies.Load())
	}
	t.Logf("joined %d, refused %d, copies %d", joined.Load(), refused.Load(), running.copies.Load())
}

// A copy that failed rests. Until it is over the players that take H.265 are
// given the other output, in the same start, and the copy again afterwards.
func TestWhileTheCopyRestsItsPlayersAreGivenTheOtherOutput(t *testing.T) {
	var off atomic.Bool
	f := newHEVCFixture(t, Config{Grace: 20 * time.Millisecond, MayConvert: func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error {
		if off.Load() {
			return &livetv.LimitError{Scope: livetv.LimitConversionOff}
		}
		return nil
	}})
	now := time.Now()
	f.hub.cfg.Now = func() time.Time { return now }
	browser := f.watch(t, "browser", livetv.ClientCapabilities{})
	f.watch(t, "tv", takesHEVC).end(livetv.ErrPackagerFailed)
	if told := <-f.ended; !slices.Equal(told.ids, []string{"tv"}) {
		t.Fatalf("told %+v", told)
	}
	if got := f.watch(t, "tv again", takesHEVC); got != browser {
		t.Fatal("while the copy rests, its player was not given the common output")
	}
	for _, id := range []string{"browser", "tv again"} {
		if err := f.hub.Leave(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return f.hub.conversions() == 0 })

	// Where the server does not convert, the copy is worth waiting for.
	off.Store(true)
	_, err := f.tune(t.Context(), "tv later", "c1", takesHEVC)
	if rest, ok := errors.AsType[*CooldownError](err); !ok || rest.After <= 0 {
		t.Fatalf("answered %v, want when to come back", err)
	}
	if _, err := f.tune(t.Context(), "browser later", "c1", livetv.ClientCapabilities{}); !livetv.ConversionRefused(err) {
		t.Fatalf("a player that takes no copy was answered %v", err)
	}
	// When both rest, the one that is back first is named.
	off.Store(false)
	f.hub.mu.Lock()
	hevc := f.hub.cooldowns[restKey{"c1", livetv.OutputHEVC}].until
	f.hub.cooldowns[restKey{"c1", livetv.OutputCommon}] = &cooldown{last: now.Add(time.Minute), revision: 1 << 30, until: hevc.Add(time.Hour), reason: livetv.RestPackagerFailed, sourceID: f.source}
	f.hub.mu.Unlock()
	_, err = f.tune(t.Context(), "tv between", "c1", takesHEVC)
	if rest, ok := errors.AsType[*CooldownError](err); !ok || !rest.Until.Equal(hevc) {
		t.Fatalf("both rest: answered %v", err)
	}
	for name, tc := range map[string]struct {
		rests  livetv.Output
		reason livetv.RestReason
		until  time.Time
	}{
		"the conversion is back first": {livetv.OutputCommon, livetv.RestTooSlow, now.Add(time.Second)},
		"the whole channel rests on":   {wholeChannel, livetv.RestPackagerFailed, hevc.Add(time.Hour)},
	} {
		f.hub.mu.Lock()
		f.hub.cooldowns[restKey{"c1", tc.rests}] = &cooldown{last: now.Add(time.Minute), revision: 1 << 30, until: tc.until, reason: tc.reason, sourceID: f.source}
		f.hub.mu.Unlock()
		_, err := f.tune(t.Context(), "tv meanwhile", "c1", takesHEVC)
		if rest, ok := errors.AsType[*CooldownError](err); !ok || !rest.Until.Equal(tc.until) {
			t.Errorf("%s: answered %v", name, err)
		}
		if tc.rests == wholeChannel {
			// Nor does a refusal to convert hide it.
			off.Store(true)
			_, err := f.tune(t.Context(), "tv refused", "c1", takesHEVC)
			if rest, ok := errors.AsType[*CooldownError](err); !ok || !rest.Until.Equal(tc.until) {
				t.Errorf("%s, and nothing is converted: answered %v", name, err)
			}
			off.Store(false)
		}
		f.hub.mu.Lock()
		delete(f.hub.cooldowns, restKey{"c1", wholeChannel})
		f.hub.mu.Unlock()
	}
	now = now.Add(time.Hour)
	if got := f.watch(t, "tv at last", takesHEVC); got.plan.Output() != livetv.OutputHEVC {
		t.Fatal("after its rest the copy is not given")
	}
}

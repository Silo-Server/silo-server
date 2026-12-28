package hub

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// broadcast is a stream that has to be converted for every player but one that
// takes it as it came.
var broadcast = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3", Width: 1920, Height: 1080, Interlaced: true,
	BitDepth: 8, Chroma: livetv.Chroma420}

var takesDirect = livetv.ClientCapabilities{Direct: &livetv.DirectCapabilities{
	VideoCodecs: []string{"h264", "mpeg2video", livetv.VideoHEVC}, AudioCodecs: []string{"aac", "ac3"}, Interlaced: true}}

func TestWhoTakesAStreamAsItCame(t *testing.T) {
	if !takesDirect.TakesDirect(broadcast) || (livetv.ClientCapabilities{}).TakesDirect(broadcast) {
		t.Fatal("the declaration does not decide")
	}
	for name, change := range map[string]func(*livetv.StreamInfo, *livetv.ClientCapabilities){
		"other programs":      func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) { i.OtherPrograms = true },
		"no height":           func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) { i.Height = 0 },
		"unknown picture":     func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) { i.BitDepth, i.Chroma = 0, "" },
		"another audio codec": func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) { i.AudioCodec = "mp2" },
		"a codec for later": func(i *livetv.StreamInfo, c *livetv.ClientCapabilities) {
			i.AudioCodec = "dts"
			direct := *c.Direct
			direct.AudioCodecs = []string{"dts"}
			c.Direct = &direct
		},
		"AAC in private framing": func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) { i.AudioCodec, i.AudioType = "aac", 0x06 },
		"HDR it shows in playlists only": func(i *livetv.StreamInfo, c *livetv.ClientCapabilities) {
			i.VideoCodec, i.VideoProfile, i.Interlaced, i.BitDepth, i.DynamicRange = livetv.VideoHEVC, "main10", false, 10, livetv.DynamicRangeHDR10
			c.DynamicRanges = []string{livetv.DynamicRangeHDR10} // In playlists alone.
		},
		"HDR of 8 bits, which is mislabeled": func(i *livetv.StreamInfo, c *livetv.ClientCapabilities) {
			i.VideoCodec, i.VideoProfile, i.Interlaced, i.DynamicRange = livetv.VideoHEVC, "main10", false, livetv.DynamicRangeHLG
			direct := *c.Direct
			direct.DynamicRanges = []string{livetv.DynamicRangeHLG}
			c.Direct = &direct
		},
		"HEVC of a profile few decode": func(i *livetv.StreamInfo, _ *livetv.ClientCapabilities) {
			i.VideoCodec, i.Interlaced, i.VideoProfile = livetv.VideoHEVC, false, "range_extensions"
		},
		"too large":       func(_ *livetv.StreamInfo, c *livetv.ClientCapabilities) { c.MaxHeight = 720 },
		"a bitrate limit": func(_ *livetv.StreamInfo, c *livetv.ClientCapabilities) { c.MaxBitrate = 50_000_000 },
	} {
		info, caps := broadcast, takesDirect
		if change(&info, &caps); caps.TakesDirect(info) {
			t.Errorf("%s: given as it came", name)
		}
	}
}

func TestHDRIsGivenAsItCameToWhoShowsIt(t *testing.T) {
	hdr := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, VideoProfile: "main10", AudioCodec: "ac3", Width: 3840, Height: 2160,
		BitDepth: 10, Chroma: livetv.Chroma420, DynamicRange: livetv.DynamicRangeHLG}
	direct := *takesDirect.Direct
	direct.DynamicRanges = []string{livetv.DynamicRangeHDR10}
	caps := livetv.ClientCapabilities{Direct: &direct}
	if caps.TakesDirect(hdr) {
		t.Error("a range the player does not name")
	}
	if hdr.DynamicRange = livetv.DynamicRangeHDR10; !caps.TakesDirect(hdr) {
		t.Error("the range it names was refused")
	}
}

// The open waits for the audio's details as long as one who waits for it needs
// them: a packager copies the audio only when it knows them.
func TestTheOpenWaitsForAudioAPackagerNeeds(t *testing.T) {
	f := newDirectFixture(t, Config{})
	f.feeder.ready = make(chan struct{})
	enough := func() bool {
		f.feeder.mu.Lock()
		ask := f.feeder.target.Enough
		f.feeder.mu.Unlock()
		return ask != nil && ask(broadcast)
	}
	joined := make(chan error, 2)
	join := func(id string, caps livetv.ClientCapabilities) {
		_, err := f.tune(t.Context(), id, "c1", caps)
		joined <- err
	}
	go join("tv", takesDirect)
	waitFor(t, enough)
	go join("browser", livetv.ClientCapabilities{})
	waitFor(t, func() bool { return !enough() })
	close(f.feeder.ready)
	for range 2 {
		if err := <-joined; err != nil {
			t.Error(err)
		}
	}
}

func newDirectFixture(t *testing.T, cfg Config) *hevcFixture {
	t.Helper()
	f := newHEVCFixture(t, cfg)
	f.feeder.info = broadcast
	return f
}

// A direct viewer needs no packager, also where the server may not convert, and
// shares the source with those who do. The channel lives as long as one of them.
func TestADirectViewerNeedsNoPackager(t *testing.T) {
	off := &livetv.LimitError{Scope: livetv.LimitConversionOff}
	f := newDirectFixture(t, Config{Grace: 20 * time.Millisecond, MayConvert: func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error { return off }})
	for _, id := range []string{"tv", "tablet"} {
		out, err := f.tune(t.Context(), id, "c1", takesDirect)
		if err != nil || !out.Direct || out.State != livetv.IngestReady || out.StartedTranscode {
			t.Fatalf("%s: %+v, %v", id, out, err)
		}
	}
	if running := f.hub.Ingests(); len(running) != 1 || running[0].Info.VideoCodec != broadcast.VideoCodec {
		t.Errorf("listed as %+v", running)
	}
	if f.p.count() != 0 || f.hub.conversions() != 0 {
		t.Fatalf("%d packagers for direct viewers", f.p.count())
	}
	if _, err := f.tune(t.Context(), "browser", "c1", livetv.ClientCapabilities{}); !livetv.ConversionRefused(err) {
		t.Fatalf("a player that needs a conversion was answered %v", err)
	}
	f.onlyFeed(t)
	if state, ok := f.hub.SessionState("tv"); !ok || state != livetv.IngestReady {
		t.Fatalf("another viewer's refusal changed the state to %v", state)
	}
	report, ok := f.hub.SessionReport("tv")
	if !ok || livetv.MethodOf(report.Decision.Plan) != livetv.PlayMethodCopy || report.Health.Viewers != 2 {
		t.Errorf("reported %+v", report)
	}
	_ = f.hub.Leave(t.Context(), "tv")
	time.Sleep(60 * time.Millisecond) //nolint:forbidigo // longer than the grace period
	if !f.hub.IsAttached("tablet") || len(f.hub.Ingests()) != 1 {
		t.Fatal("the channel ended with a viewer on it")
	}
	_ = f.hub.Leave(t.Context(), "tablet")
	waitFor(t, func() bool { return len(f.hub.Ingests()) == 0 })
}

// One viewer reads the stream, another a rendition of it.
func TestADirectViewerBesideAPackagedOne(t *testing.T) {
	f := newDirectFixture(t, Config{})
	converted := f.watch(t, "browser", livetv.ClientCapabilities{})
	if out, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil || !out.Direct || !out.Shared {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, err := f.hub.SessionReader(t.Context(), "browser", livetv.StartDelay{}, time.Hour); err == nil {
		t.Error("a packaged viewer was given the stream")
	}
	if rr, err := f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{}, time.Hour); err != nil {
		t.Error(err)
	} else {
		rr.Close()
	}
	converted.end(livetv.ErrPackagerFailed)
	if told := <-f.ended; !slices.Equal(told.ids, []string{"browser"}) {
		t.Fatalf("told %+v", told)
	}
	if !f.hub.IsAttached("tv") {
		t.Fatal("the packager's end took the direct viewer with it")
	}
}

// What a session is given never changes: once its player does not take the
// stream any more it ends, and the next start is given another form.
func TestADirectSessionEndsWithTheStreamItsPlayerTakes(t *testing.T) {
	f := newDirectFixture(t, Config{})
	if _, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	in := f.hub.byChannel["c1"]
	f.hub.mu.Unlock()
	if _, err := f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	in.viewers["tv"].reading.(*directReader).lead.Store(int64(7 * time.Second))
	f.hub.mu.Unlock()
	var last livetv.PlaybackReport
	f.hub.SetSessionEnder(func(_ context.Context, ids []string, reason livetv.EndReason) {
		last, _ = f.hub.SessionReport(ids[0]) // as the session service reads it
		f.ended <- endedCall{ids, reason}
	})
	// Nor what a redial found that its player never opened.
	unseen := broadcast
	unseen.AudioCodec = "aac"
	unseen.AudioType = 0x0f
	f.hub.feedState(in, livetv.FeedReady, unseen, make(chan struct{}, 1))
	other := broadcast
	other.AudioCodec = "mp2"
	f.hub.feedState(in, livetv.FeedReady, other, make(chan struct{}, 1))
	if told := <-f.ended; !slices.Equal(told.ids, []string{"tv"}) || told.reason != livetv.EndSourceChanged {
		t.Fatalf("told %+v", told)
	}
	// What is recorded of it is what it played, not what ended it.
	if last.Decision.Source.AudioCodec != broadcast.AudioCodec || last.Lead != 7*time.Second {
		t.Errorf("reported %q and a lead of %v", last.Decision.Source.AudioCodec, last.Lead)
	}
	if _, err := f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{}, time.Hour); !errors.Is(err, livetv.ErrIngestEnded) {
		t.Errorf("read after its end: %v", err)
	}
	if out, err := f.tune(t.Context(), "tv again", "c1", takesDirect); err != nil || out.Direct {
		t.Fatalf("%+v, %v", out, err)
	}
}

// An encoder whose viewers left in the grace period is not kept running by a
// direct viewer who comes.
func TestADirectViewerDoesNotKeepAnIdleEncoder(t *testing.T) {
	f := newDirectFixture(t, Config{Grace: 100 * time.Millisecond})
	converted := f.watch(t, "browser", livetv.ClientCapabilities{})
	_ = f.hub.Leave(t.Context(), "browser")
	if out, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil || !out.Direct {
		t.Fatalf("%+v, %v", out, err)
	}
	waitFor(t, func() bool { return !converted.running() })
	if !f.hub.IsAttached("tv") {
		t.Fatal("the direct viewer went with it")
	}
}

// A player opens the stream again while the source is dialed again, and waits. It
// goes by what the new dial found, and spoils it for nobody.
func TestADirectReaderWaitsOverARedialToAnotherStream(t *testing.T) {
	f := newDirectFixture(t, Config{NewRing: func() livetv.Ring { return NewRingOf(livetv.RingBytes) }})
	if _, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil {
		t.Fatal(err)
	}
	f.hub.mu.Lock()
	in := f.hub.byChannel["c1"]
	f.hub.mu.Unlock()
	ring, ready := in.ring.(*Ring), make(chan struct{}, 1)
	f.hub.feedState(in, livetv.FeedReconnecting, livetv.StreamInfo{}, ready)
	rr, err := f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	found := livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac", AudioType: 0x0f}
	if err := mpegts.ParseSPS(sps[5:], &found); err != nil { // the pictures that come are of this
		t.Fatal(err)
	}
	f.hub.feedState(in, livetv.FeedReady, found, ready)
	groups(t, ring, 0, 2)
	if got, err := drain(t, rr); pictures(got) != 2 || !errors.Is(err, context.DeadlineExceeded) || ring.reformed() {
		t.Errorf("%d pictures, %v, reformed %t", pictures(got), err, ring.reformed())
	}
	// A probe that read a set no picture uses does not put them in their place.
	f.hub.feedState(in, livetv.FeedReconnecting, livetv.StreamInfo{}, ready)
	found.Height += 8
	f.hub.feedState(in, livetv.FeedReady, found, ready)
	if rr, err = f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	groups(t, ring, 0, 2)
	if got, err := drain(t, rr); len(got) > 0 || !errors.Is(err, io.EOF) || !ring.reformed() {
		t.Errorf("other pictures than were found: %d bytes, %v", len(got), err)
	}
}

// Who needs a packager on a channel that direct viewers opened begins at live, not
// with what the source sent at first.
func TestAPackagerThatJoinsDirectViewersBeginsAtLive(t *testing.T) {
	ring := NewRingOf(livetv.RingBytes)
	f := newDirectFixture(t, Config{NewRing: func() livetv.Ring { return ring }})
	if _, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil {
		t.Fatal(err)
	}
	groups(t, ring, 0, 20)
	joined := f.watch(t, "browser", livetv.ClientCapabilities{})
	if got, _ := drain(t, joined.input()); pictures(got) != 1 {
		t.Errorf("it begins %d pictures back", pictures(got))
	}
}

// So does one that comes after the first packager failed as the channel opened.
func TestAPackagerAfterOneThatFailedBeginsAtLive(t *testing.T) {
	var refuse atomic.Bool
	refuse.Store(true)
	ring := NewRingOf(livetv.RingBytes)
	f := newDirectFixture(t, Config{NewRing: func() livetv.Ring { return ring },
		MayConvert: func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error {
			if refuse.Load() {
				return &livetv.LimitError{Scope: livetv.LimitConversionOff}
			}
			return nil
		}})
	f.feeder.ready = make(chan struct{})
	first := make(chan error, 2)
	for id, caps := range map[string]livetv.ClientCapabilities{"tv": takesDirect, "browser": {}} {
		go func() {
			_, err := f.tune(t.Context(), id, "c1", caps)
			first <- err
		}()
		waitFor(t, func() bool { return f.hub.IsAttached(id) })
	}
	close(f.feeder.ready)
	if one, other := <-first, <-first; (one == nil) == (other == nil) {
		t.Fatalf("answered %v and %v", one, other)
	}
	groups(t, ring, 0, 20)
	refuse.Store(false)
	joined := f.watch(t, "browser later", livetv.ClientCapabilities{})
	if got, _ := drain(t, joined.input()); pictures(got) != 1 {
		t.Errorf("it begins %d pictures back", pictures(got))
	}
}

// How a channel arrives is known from the store, also where only direct players
// have watched since the server began.
func TestADirectPlayerBeginsByTheKeptGap(t *testing.T) {
	now := time.Now()
	store := &sharedGaps{gap: livetv.ChannelGap{Output: livetv.OutputCommon, Gap: 16 * time.Second, At: now, Until: now.Add(time.Hour)}}
	f := newDirectFixture(t, Config{Gaps: store})
	if _, err := f.tune(t.Context(), "tv", "c1", takesDirect); err != nil {
		t.Fatal(err)
	}
	rr, err := f.hub.SessionReader(t.Context(), "tv", livetv.StartDelay{Extra: 5 * time.Second}, time.Hour)
	if err != nil || rr.(*directReader).behind != 23*time.Second {
		t.Fatalf("%+v, %v", rr, err)
	}
}

// The viewer's extra buffer is on top of the channel's distance, which is the
// administrator's where they set one.
func TestHowFarBackADirectPlayerBegins(t *testing.T) {
	f := newDirectFixture(t, Config{})
	in := &ingest{channelID: "c1"}
	for _, tc := range []struct {
		gap, want time.Duration
		delay     livetv.StartDelay
	}{
		{0, 8 * time.Second, livetv.StartDelay{}},
		{16 * time.Second, 23 * time.Second, livetv.StartDelay{Extra: 5 * time.Second}},
		{16 * time.Second, 10 * time.Second, livetv.StartDelay{Fixed: 10 * time.Second}},
	} {
		f.hub.mu.Lock()
		f.hub.gaps[restKey{"c1", livetv.OutputCommon}] = livetv.ChannelGap{Gap: tc.gap, Until: f.hub.cfg.Now().Add(time.Hour)}
		if tc.gap == 0 {
			delete(f.hub.gaps, restKey{"c1", livetv.OutputCommon})
		}
		got := f.hub.behindLocked(in, tc.delay)
		f.hub.mu.Unlock()
		if got != tc.want {
			t.Errorf("%v and %+v: %v, want %v", tc.gap, tc.delay, got, tc.want)
		}
	}
}

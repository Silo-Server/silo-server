package hub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// errClipFailure is how a rendition fails whose restart budget is spent and
// whose clock looks like a repeating clip (hls: restartedTooOften).
var errClipFailure = errors.Join(livetv.ErrRepeatingClip, livetv.ErrPackagerFailed)

// A start that fails on a repeating clip is said so to the viewers waiting
// on it, the channel rests as after a packager failure, a start refused
// while it rests says why, and the stream list names the channel resting
// and why.
func TestARepeatingClipIsSaidAndTheChannelRests(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	go func() { (<-p.made).end(errClipFailure) }()
	_, first := f.join(t, "s1", "c1", source, "")
	if !errors.Is(first, livetv.ErrRepeatingClip) {
		t.Fatalf("the start answered %v, want a repeating clip", first)
	}
	// The start that found the clip says how long the channel rests.
	if rest, ok := errors.AsType[*CooldownError](first); !ok || rest.RetryAfter() > CooldownBase || rest.RetryAfter() < CooldownBase-time.Second {
		t.Fatalf("the start that found the clip answered %v, want the rest's %v", first, CooldownBase)
	}
	if !strings.Contains(first.Error(), "repeating clip") {
		t.Fatalf("the rest says %q", first.Error())
	}
	_, err := f.join(t, "s2", "c1", source, "")
	cooling, ok := errors.AsType[*CooldownError](err)
	if !ok || !errors.Is(err, livetv.ErrRepeatingClip) {
		t.Fatalf("a start while it rests answered %v, want a rest that says why", err)
	}
	if cooling.RetryAfter() <= 0 {
		t.Fatalf("no wait said: %v", cooling.RetryAfter())
	}
	resting := f.hub.Resting(context.Background())
	if len(resting) != 1 || resting[0].ChannelID != "c1" || resting[0].SourceID != source ||
		resting[0].Reason != livetv.RestRepeatingClip || resting[0].Failures != 1 || !resting[0].Until.After(resting[0].Since) {
		t.Fatalf("resting %+v", resting)
	}
}

// A running channel that fails on a repeating clip ends its sessions
// saying so.
func TestARunningStreamThatFailsOnARepeatingClipSaysSo(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	(<-p.made).end(errClipFailure)
	select {
	case call := <-f.ended:
		if call.reason != livetv.EndRepeatingClip || !slices.Equal(call.ids, []string{"s1"}) {
			t.Fatalf("told %+v", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no session was told")
	}
	if r := f.hub.Resting(context.Background()); len(r) != 1 || r[0].Reason != livetv.RestRepeatingClip {
		t.Fatalf("resting %+v", r)
	}
}

// An administrator's stop ends the stream and every viewer's session with
// stopped_by_admin, and gives its place back before it answers: a channel of
// the same source, whose limit is one, starts at once. It is no failure:
// the channel does not rest.
func TestAStoppedStreamEndsItsViewersAndFreesItsPlace(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	source := f.source(t, 1)
	first := f.mustJoin(t, "s1", "c1", source, "")
	f.mustJoin(t, "s2", "c1", source, "")
	<-p.made
	stopped, err := f.hub.StopIngest(context.Background(), first.IngestID)
	if err != nil || stopped.ChannelID != "c1" || stopped.Viewers != 2 {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	if claims := f.owners.Usage().Claims; claims != 0 {
		t.Fatalf("%d claims held after the stop answered", claims)
	}
	select {
	case call := <-f.ended:
		if call.reason != livetv.EndStoppedByAdmin || !slices.Equal(call.ids, []string{"s1", "s2"}) {
			t.Fatalf("told %+v", call)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no session was told")
	}
	if r := f.hub.Resting(context.Background()); len(r) != 0 {
		t.Fatalf("a stopped channel rests: %+v", r)
	}
	f.mustJoin(t, "s3", "c2", source, "")
	f.mustJoin(t, "s4", "c1", source, "s3")
	if _, err := f.hub.StopIngest(context.Background(), "no-such-ingest"); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("stopping what is not running: %v", err)
	}
}

// A stream stopped while it starts answers the viewers waiting on it that
// an administrator stopped it, not a source to try again at once.
func TestAStreamStoppedWhileItStartsSaysSo(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	joined := make(chan error, 1)
	go func() {
		_, err := f.join(t, "s1", "c1", source, "")
		joined <- err
	}()
	<-p.made
	f.hub.mu.Lock()
	in := f.hub.byChannel["c1"]
	f.hub.mu.Unlock()
	if _, err := f.hub.StopIngest(context.Background(), in.id); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; !errors.Is(err, livetv.ErrStreamStopped) {
		t.Fatalf("the waiting start answered %v", err)
	}
	if claims := f.owners.Usage().Claims; claims != 0 {
		t.Fatalf("%d claims held after the stop answered", claims)
	}
	if r := f.hub.Resting(context.Background()); len(r) != 0 {
		t.Fatalf("a stopped start rests: %+v", r)
	}
}

// A channel that failed rests, listed with why.
func TestAFailedChannelIsListedResting(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	go func() { (<-p.made).end(livetv.ErrPackagerFailed) }()
	if _, err := f.join(t, "s1", "c1", source, ""); err == nil {
		t.Fatal("the failed start answered no error")
	}
	// It names no output: the channel has no other that somebody could start.
	if r := f.hub.Resting(context.Background()); len(r) != 1 || r[0].Reason != livetv.RestPackagerFailed || r[0].Output != wholeChannel {
		t.Fatalf("resting %+v", r)
	}
}

// A rest ends, and the channel is no longer listed as resting, once its
// source is refreshed, changed or removed: the administrator who just
// fixed the source sees no warning and may start the channel at once.
func TestARestEndsWhenItsSourceIsRefreshedChangedOrRemoved(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		lift func(f *fixture, source string)
	}{
		{"refreshed", func(f *fixture, source string) {
			if _, err := f.sources.ApplyLineup(ctx, source, 0, livetv.Lineup{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"changed", func(f *fixture, source string) {
			s, _ := f.sources.GetSource(ctx, source)
			limit := 2
			if _, err := f.sources.UpdateSource(ctx, source, s.Revision, livetv.SourceEdit{StreamLimit: &limit}); err != nil {
				t.Fatal(err)
			}
		}},
		{"removed", func(f *fixture, source string) {
			s, _ := f.sources.GetSource(ctx, source)
			if err := f.sources.DeleteSource(ctx, source, s.Revision); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, Config{})
			p, _ := withPackager(f)
			p.holdReady = true
			source := f.source(t, 1)
			go func() { (<-p.made).end(errClipFailure) }()
			if _, err := f.join(t, "s1", "c1", source, ""); !errors.Is(err, livetv.ErrRepeatingClip) {
				t.Fatalf("the start answered %v", err)
			}
			if r := f.hub.Resting(ctx); len(r) != 1 {
				t.Fatalf("resting %+v", r)
			}
			c.lift(f, source)
			if r := f.hub.Resting(ctx); len(r) != 0 {
				t.Fatalf("still resting after the source was %s: %+v", c.name, r)
			}
			if c.name == "removed" {
				return
			}
			go func() { (<-p.made).makeReady() }()
			if _, err := f.join(t, "s2", "c1", source, ""); err != nil {
				t.Fatalf("a start once the source was %s: %v", c.name, err)
			}
		})
	}
}

// A viewer whose join was answered after an administrator stopped the
// stream is told it was stopped, not that it ended.
func TestAJoinFinishedAfterAStopIsToldItWasStopped(t *testing.T) {
	f := newFixture(t, Config{})
	withPackager(f)
	attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	f.hub.mu.Lock()
	in := f.hub.byID[attached.IngestID]
	f.hub.mu.Unlock()
	if _, err := f.hub.StopIngest(context.Background(), attached.IngestID); err != nil {
		t.Fatal(err)
	}
	// A second viewer attached before the stop, answered after it.
	_, err := f.hub.finishJoin(context.Background(), in, livetv.JoinRequest{SessionID: "s2", ChannelID: "c1"}, livetv.Attachment{})
	if !errors.Is(err, livetv.ErrStreamStopped) {
		t.Fatalf("answered %v, want the stream stopped", err)
	}
}

// A rest ended by an edit of a source that was never refreshed lets the
// start go ahead, and says it ended because the source was changed.
func TestARestEndedByAnEditOfASourceNeverRefreshed(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	if s, _ := f.sources.GetSource(ctx, source); s.LastRefreshAt != nil {
		t.Fatalf("the source was refreshed: %v", s.LastRefreshAt)
	}
	go func() { (<-p.made).end(errClipFailure) }()
	if _, err := f.join(t, "s1", "c1", source, ""); !errors.Is(err, livetv.ErrRepeatingClip) {
		t.Fatalf("the start answered %v", err)
	}
	s, _ := f.sources.GetSource(ctx, source)
	limit := 2
	if _, err := f.sources.UpdateSource(ctx, source, s.Revision, livetv.SourceEdit{StreamLimit: &limit}); err != nil {
		t.Fatal(err)
	}
	go func() { (<-p.made).makeReady() }()
	if _, err := f.join(t, "s2", "c1", source, ""); err != nil {
		t.Fatalf("a start once the source was changed: %v", err)
	}
}

// A stop answers only once the stream's connection has closed and its
// place is given back: a source slow to close holds the answer, not the
// place after it.
func TestAStopWaitsForTheStreamsConnectionToClose(t *testing.T) {
	f := newFixture(t, Config{})
	withPackager(f)
	f.feeder.hold = make(chan struct{})
	attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	stopped := make(chan error, 1)
	go func() {
		_, err := f.hub.StopIngest(context.Background(), attached.IngestID)
		stopped <- err
	}()
	select {
	case err := <-stopped:
		t.Fatalf("the stop answered %v before the connection closed", err)
	case <-time.After(100 * time.Millisecond):
	}
	if claims := f.owners.Usage().Claims; claims != 1 {
		t.Fatalf("%d claims while the connection closes, want its 1", claims)
	}
	close(f.feeder.hold)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if claims := f.owners.Usage().Claims; claims != 0 {
		t.Fatalf("%d claims after the stop answered", claims)
	}
}

// A stream nobody watches any more, in its grace period, is stopped too,
// and gives its place back at once.
func TestAStopEndsAStreamInItsGracePeriod(t *testing.T) {
	f := newFixture(t, Config{})
	withPackager(f)
	attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	if err := f.hub.Leave(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if state := f.hub.ingestState(attached.IngestID); state != livetv.IngestGrace {
		t.Fatalf("state %s, want grace", state)
	}
	stopped, err := f.hub.StopIngest(context.Background(), attached.IngestID)
	if err != nil || stopped.Viewers != 0 || stopped.State != livetv.IngestGrace {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	if claims := f.owners.Usage().Claims; claims != 0 {
		t.Fatalf("%d claims after the stop answered", claims)
	}
}

// A start that times out, its rendition never ready, is asked whether what
// the rendition saw looks like a repeating clip, as a copied clip whose
// every seam restarts the packager before two segments are written does.
// When it does, the start says so and the channel rests, as after any
// repeating clip; when it does not, it fails as it always has, unreachable
// and with no rest.
func TestAStartThatTimesOutSaysWhenItSawARepeatingClip(t *testing.T) {
	for _, clip := range []bool{true, false} {
		t.Run(fmt.Sprint("looks like a clip ", clip), func(t *testing.T) {
			f := newFixture(t, Config{StartTimeout: 200 * time.Millisecond})
			p, _ := withPackager(f)
			p.holdReady = true
			source := f.source(t, 1)
			go func() { (<-p.made).clip.Store(clip) }()
			_, err := f.join(t, "s1", "c1", source, "")
			if !errors.Is(err, livetv.ErrUpstreamUnavailable) {
				t.Fatalf("the start answered %v", err)
			}
			if errors.Is(err, livetv.ErrRepeatingClip) != clip {
				t.Fatalf("the start answered %v: a repeating clip said %v, want %v", err, !clip, clip)
			}
			resting := f.hub.Resting(context.Background())
			if clip && (len(resting) != 1 || resting[0].Reason != livetv.RestRepeatingClip) {
				t.Fatalf("resting %+v, want the channel resting for its clip", resting)
			}
			if !clip && len(resting) != 0 {
				t.Fatalf("resting %+v, want none", resting)
			}
		})
	}
}

// A running stream ended for restarting its packager too often over the
// hour says, when its clock's jumps look like one, that its source sends a
// repeating clip.
func TestACyclingStreamSaysWhenItSawARepeatingClip(t *testing.T) {
	f := newFixture(t, Config{EpochCheck: time.Millisecond, MaxEpochsPerHour: 2})
	p, _ := withPackager(f)
	f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	r := <-p.made
	r.clip.Store(true)
	from := f.hub.epochChecks.Load()
	waitFor(t, func() bool { return f.hub.epochChecks.Load() >= from+1 })
	r.restarts.Store(3)
	if call := <-f.ended; call.reason != livetv.EndRepeatingClip {
		t.Fatalf("told %+v", call)
	}
	if resting := f.hub.Resting(context.Background()); len(resting) != 1 || resting[0].Reason != livetv.RestRepeatingClip {
		t.Fatalf("resting %+v", resting)
	}
}

// A read of a source taken before the edit a rest was recorded at (the
// rest's revision is newer) does not end the rest; only an edit after it
// does. Hub.Join and Hub.Resting read the source outside the hub's lock.
func TestAStaleReadOfASourceDoesNotLiftANewerRest(t *testing.T) {
	rest := &cooldown{last: time.Now(), revision: 2}
	for _, c := range []struct {
		revision int64
		want     bool
	}{{1, false}, {2, false}, {3, true}} {
		if got := restLifted(rest, livetv.Source{Revision: c.revision}); got != c.want {
			t.Errorf("a source read at revision %d lifts a rest of revision 2: %v, want %v", c.revision, got, c.want)
		}
	}
}

func TestSuspendedStartLeavesTheRefusalToTheWaitingCaller(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	p.holdReady = true
	source := f.source(t, 1)
	joined := make(chan error, 1)
	go func() {
		_, err := f.join(t, "s1", "c1", source, "")
		joined <- err
	}()
	<-p.made
	if err := f.hub.Suspend(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; !errors.Is(err, livetv.ErrCoordination) {
		t.Fatalf("waiting start returned %v", err)
	}
	select {
	case call := <-f.ended:
		t.Fatalf("a session end would race the refused start: %+v", call)
	default:
	}
}

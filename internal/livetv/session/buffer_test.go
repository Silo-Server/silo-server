package session

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// agingPackager's renditions list media that began to come as they started, by
// the fixture's clock.
type agingPackager struct {
	livetvfake.Packager
	clock *clock
}

type agingRendition struct {
	*livetvfake.Rendition
	began time.Time
}

func (p *agingPackager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.Packager.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return agingRendition{r.(*livetvfake.Rendition), p.clock.Now()}, nil
}

func (r agingRendition) Playlist(ctx context.Context, epoch int64, window time.Duration) (livetv.Playlist, error) {
	out, err := r.Rendition.Playlist(ctx, epoch, window)
	out.WindowStart = r.began
	return out, err
}

func (f *fixture) startBuffered(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string, buffer time.Duration) livetv.Session {
	t.Helper()
	session, err := f.svc.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: channel, AttemptID: attempt,
		ReplaceSessionID: replace, InstallationID: installation, Buffer: buffer})
	if err != nil {
		t.Fatalf("start %s on %s: %v", attempt, channel, err)
	}
	return session
}

func (f *fixture) waitReady(t *testing.T, viewer livetv.Viewer, id string) livetv.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		session := f.read(t, viewer, id)
		if session.State == livetv.SessionReady {
			return session
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still %s", id, session.State)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polled as its player does
	}
}

// A viewer who asked for extra buffer waits for the channel to hold it, and the
// channel they come from plays on meanwhile. Somebody else on the same channel,
// with nothing extra, starts at once and is told another start position.
func TestAStartWaitsForItsViewersBuffer(t *testing.T) {
	f := newFixture(t)
	f.parts.Packager = &agingPackager{clock: f.clock}
	f.svc.cfg.StartAnswer, f.svc.cfg.Fill = 100*time.Millisecond, time.Minute

	before := f.mustPlay(t, alice, "c1", "a-1", "")
	session := f.startBuffered(t, alice, "c3", "a-2", before.ID, 5*time.Second)
	if session.State != livetv.SessionStarting || !f.hub.IsAttached(before.ID) {
		t.Fatalf("answered %s, the channel before is attached: %v", session.State, f.hub.IsAttached(before.ID))
	}
	if other := f.mustStart(t, bob, "c3", "b-1", ""); other.State != livetv.SessionReady || other.StartOffset != 0 {
		t.Errorf("a viewer without extra is answered %s, %v from live", other.State, other.StartOffset)
	}
	// Three segments of four seconds and five more, less the one it has.
	f.clock.Advance(13 * time.Second)
	// This channel's viewers may not rewind: 24 seconds less one segment.
	if got := f.waitReady(t, alice, session.ID); got.StartOffset != 17*time.Second {
		t.Errorf("starts %v from live, want 17s", got.StartOffset)
	}
}

// However much is asked for, a start waits only so long: then it begins with
// what there is.
func TestAStartDoesNotWaitLongForABuffer(t *testing.T) {
	f := newFixture(t)
	f.parts.Packager = &agingPackager{clock: f.clock}
	f.svc.cfg.Fill = 50 * time.Millisecond
	if session := f.startBuffered(t, alice, "c1", "a-1", "", livetv.MaxBuffer); session.State != livetv.SessionReady {
		t.Errorf("answered %s", session.State)
	}
}

// The distance an administrator set for a channel is every viewer's.
func TestAStartTakesTheChannelsFixedDelay(t *testing.T) {
	f := newFixture(t)
	f.svc.cfg.FixedDelay = func(_ context.Context, channelID string) (time.Duration, error) {
		if channelID != "c1" {
			t.Errorf("asked for %s", channelID)
		}
		return 20 * time.Second, nil
	}
	if session := f.mustStart(t, alice, "c1", "a-1", ""); session.StartOffset != 20*time.Second {
		t.Errorf("starts %v from live", session.StartOffset)
	}
}

// Players send totals. A beat that comes late says less and changes nothing.
func TestStallsAreKeptAsTheyGrow(t *testing.T) {
	f := newFixture(t)
	session := f.mustPlay(t, alice, "c1", "a-1", "")
	if session.Stalls != nil {
		t.Errorf("a player that said nothing has %+v", session.Stalls)
	}
	for _, said := range []livetv.Stalls{{Count: 1, Time: 5 * time.Second}, {Count: 3, Time: 12 * time.Second}, {Count: 2, Time: 9 * time.Second}} {
		if _, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{Stalls: &said}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{})
	if want := (livetv.Stalls{Count: 3, Time: 12 * time.Second}); err != nil || got.Stalls == nil || *got.Stalls != want {
		t.Errorf("kept %+v (%v), want %+v", got.Stalls, err, want)
	}
}

// deafRendition's playlists never come: a worker that does not answer.
type deafRendition struct{ *livetvfake.Rendition }

func (deafRendition) Playlist(ctx context.Context, _ int64, _ time.Duration) (livetv.Playlist, error) {
	<-ctx.Done()
	return livetv.Playlist{}, ctx.Err()
}

// The wait for a buffer ends when it is up, also while a worker is asked.
func TestTheWaitForABufferCountsItsReads(t *testing.T) {
	f := newFixture(t)
	f.svc.cfg.Fill = 100 * time.Millisecond
	began := time.Now()
	f.svc.fillBuffer(t.Context(), deafRendition{livetvfake.NewRendition("r1")}, livetv.Session{Delay: livetv.StartDelay{Extra: time.Second}})
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
}

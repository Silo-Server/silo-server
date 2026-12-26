package session

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// What an account's limits count: the pictures its players show, and the
// conversions made for them.

// A player that changes channel holds two sessions for as long as the new
// one takes to open, or until nobody came for it. It is one stream of its
// account all the same, for live TV and for library playback, which reads
// CountAccount: another member of the household is not refused meanwhile.
func TestAPlayerChangingChannelIsOneStream(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams = 2
	tablet := alice
	tablet.PlayerInstanceID = "tablet"
	shown := f.mustPlay(t, alice, "c3", "a-1", "")
	late, ready := f.lateStart(t, alice, "c1", "a-2", shown.ID)
	one := func(when string) {
		t.Helper()
		if streams, _, _ := f.store.CountAccount(t.Context(), alice.Scope.UserID); streams != 1 {
			t.Fatalf("%s one player counts as %d streams", when, streams)
		}
	}
	one("while the next channel opens")
	phone := f.mustPlay(t, alice2, "c3", "p-1", "")
	if _, err := f.start(t, tablet, "c3", "t-1", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("a third player with a limit of two: %v", err)
	}
	ready()
	if err := f.svc.Stop(t.Context(), alice2, phone.ID); err != nil {
		t.Fatal(err)
	}
	one("while nobody has come for the new channel")
	f.wantLive(t, "before the player comes", shown.ID, late.ID)
}

// A closed app tells the server nothing. Its stream and its conversion are
// its account's until its session expires, and free from then on, whether or
// not the reaper has passed since.
func TestAnExpiredSessionMakesRoomInItsAccount(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams, f.limits.MaxTranscodes = 1, 1
	f.mustPlay(t, alice, "t1", "a-1", "")
	f.clock.Advance(livetv.SessionExpiry - time.Second)
	if _, err := f.start(t, alice2, "t2", "p-1", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("a start before the session expired: %v", err)
	}
	f.clock.Advance(time.Second)
	f.mustPlay(t, alice2, "t2", "p-2", "")
}

// A conversion runs for as long as somebody watches, and an account pays for
// it: also when its viewer left and is back before the channel closed, and
// when a player starts the channel it shows, or had just started, again.
func TestAConversionThatGoesOnIsPaidFor(t *testing.T) {
	for name, again := range map[string]func(t *testing.T, f *fixture) livetv.Session{
		"back within the grace period": func(t *testing.T, f *fixture) livetv.Session {
			first := f.mustPlay(t, alice, "t1", "a-1", "")
			if err := f.svc.Stop(t.Context(), alice, first.ID); err != nil {
				t.Fatal(err)
			}
			return f.mustPlay(t, alice, "t1", "a-2", "")
		},
		"the channel it shows": func(t *testing.T, f *fixture) livetv.Session {
			first := f.mustPlay(t, alice, "t1", "a-1", "")
			return f.mustPlay(t, alice, "t1", "a-2", first.ID)
		},
		"one it never came for": func(t *testing.T, f *fixture) livetv.Session {
			_, ready := f.lateStart(t, alice, "t1", "a-1", "")
			ready()
			return f.mustPlay(t, alice, "t1", "a-2", "") // which it does not name either
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.limits.MaxTranscodes = 1
			playing := again(t, f)
			f.wantLive(t, "after the second start", playing.ID)
			if _, charged, _ := f.store.CountAccount(t.Context(), alice.Scope.UserID); charged != 1 || f.conversions() != 1 {
				t.Fatalf("%d conversions charged, %d running", charged, f.conversions())
			}
			if _, err := f.start(t, alice2, "t2", "p-1", ""); scopeOf(err) != livetv.LimitConversions {
				t.Fatalf("a second conversion with a limit of one: %v", err)
			}
		})
	}
}

// heldAdmission holds every start at its stream's admission.
type heldAdmission struct {
	livetv.AccountLimits
	until chan struct{}
}

func (h heldAdmission) AdmitStream(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	<-h.until
	return h.AccountLimits.AdmitStream(ctx, userID, live, remote)
}

// Until the player of a channel started again comes for the new session, both
// are charged for the same conversion, which is one.
func TestAChannelStartedAgainIsChargedOnce(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	shown := f.mustPlay(t, alice, "t1", "a-1", "")
	held := heldAdmission{f.svc.cfg.Limits, make(chan struct{})}
	f.svc.cfg.Limits, f.svc.cfg.StartAnswer = held, 30*time.Millisecond
	late := f.mustStart(t, alice, "t1", "a-2", shown.ID)
	close(held.until)
	f.eventually(t, "the late start to finish", func() bool { return f.svc.onItsWay(late.ID) == nil })
	if _, charged, _ := f.store.CountAccount(t.Context(), alice.Scope.UserID); charged != 1 {
		t.Fatalf("one conversion is charged %d times", charged)
	}
	f.wantLive(t, "before the player comes", shown.ID, late.ID)
}

// Nobody watches a channel in its grace period, so nobody pays for its
// conversion: an account that may not convert does not get it for free.
func TestAnAccountThatMayNotConvertJoinsNoLeftConversion(t *testing.T) {
	f := newFixture(t)
	first := f.mustPlay(t, bob, "t1", "b-1", "")
	if err := f.svc.Stop(t.Context(), bob, first.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.cfg.Limits = noConversion{f.svc.cfg.Limits}
	if _, err := f.start(t, alice, "t1", "a-1", ""); scopeOf(err) != livetv.LimitConversionOff {
		t.Fatalf("the start: %v", err)
	}
	f.eventually(t, "the conversion to end", func() bool { return f.conversions() == 0 })
}

// The account's lock can fail for a moment, a slow database say, when a
// conversion that others joined is to be charged. The start asks again
// rather than end the channel for them.
func TestAFailedLockDoesNotEndASharedStart(t *testing.T) {
	f := newFixture(t)
	var fails atomic.Int32
	gate := make(chan struct{})
	f.feeder.gateOf = map[string]chan struct{}{"t1": gate}
	f.svc.cfg.AcquireAccount = func(_ context.Context, user int, _ string) (int, int, func(), error) {
		if user == alice.Scope.UserID && fails.Add(-1) >= 0 {
			return 0, 0, nil, livetv.ErrCoordination
		}
		return 0, 0, func() {}, nil
	}
	starter := f.startAsync(alice, "t1", "a-1", "")
	f.eventually(t, "the starter's feed", func() bool { return f.owners.Usage().Claims == 1 })
	joiner := f.startAsync(bob, "t1", "b-1", "")
	f.eventually(t, "the joiner", func() bool { return len(f.hub.Attached()) == 2 })
	fails.Store(2)
	close(gate)
	started, joined := <-starter, <-joiner
	if started.err != nil || !started.session.ChargedTranscode || joined.err != nil {
		t.Fatalf("the starter: %+v, %v; who joined it: %v", started.session, started.err, joined.err)
	}
	f.wantLive(t, "after the lock was back", started.session.ID, joined.session.ID)

	// The same when a channel that plays needs converting.
	copying := f.mustPlay(t, alice, "c3", "a-2", started.session.ID)
	fails.Store(2)
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID}); err != nil || !f.read(t, alice, copying.ID).ChargedTranscode {
		t.Fatalf("a replan while the lock fails: %v", err)
	}
}

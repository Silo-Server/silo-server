package session

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// mustPlay starts a channel and plays it: its player's first heartbeat is
// what tells a session that began from one nobody came for.
func (f *fixture) mustPlay(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string) livetv.Session {
	t.Helper()
	session := f.mustStart(t, viewer, channel, attempt, replace)
	played, err := f.svc.Heartbeat(t.Context(), viewer, session.ID, livetv.Beat{})
	if err != nil {
		t.Fatal(err)
	}
	return played
}

// waitsAt has every feed wait, and starts answer quickly that they are
// starting; open lets the feeds go on.
func (f *fixture) waitsAt() (open func()) {
	gate := make(chan struct{})
	f.feeder.gate = gate
	f.svc.cfg.StartAnswer = 30 * time.Millisecond
	return sync.OnceFunc(func() { close(gate) })
}

func (f *fixture) read(t *testing.T, viewer livetv.Viewer, id string) livetv.Session {
	t.Helper()
	session, err := f.svc.Get(t.Context(), viewer, id)
	if err != nil {
		t.Fatalf("read of %s: %v", id, err)
	}
	return session
}

// A channel that is slow to open is answered as starting, and the session
// becomes ready by itself: its player reads it until then.
func TestASlowChannelIsAnsweredAsStarting(t *testing.T) {
	f := newFixture(t)
	open := f.waitsAt()
	began := time.Now()
	session := f.mustStart(t, alice, "c1", "a-1", "")
	if took := time.Since(began); session.State != livetv.SessionStarting || session.MasterPath.IsZero() || took > 2*time.Second {
		t.Fatalf("a slow channel was answered %+v after %v", session, took)
	}
	if again := f.mustStart(t, alice, "c1", "a-1", ""); again.ID != session.ID || again.State != livetv.SessionStarting {
		t.Fatalf("a repeat while it starts: %+v", again)
	}
	open()
	f.eventually(t, "the session ready", func() bool { return f.read(t, alice, session.ID).State == livetv.SessionReady })
	if live := f.held(t, 1); live != 1 || len(f.hub.Attached()) != 1 {
		t.Fatalf("%d sessions, attached %v", live, f.hub.Attached())
	}
}

// A read of a session that is starting can be held until it has started or was
// refused, for no longer than is asked. One of a session that runs is answered
// at once.
func TestAReadWaitsForASessionThatStarts(t *testing.T) {
	for name, refusal := range map[string]error{"started": nil, "refused": livetv.ErrUpstreamUnavailable} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			open := f.waitsAt()
			f.feeder.startErr = refusal
			session := f.mustStart(t, alice, "c1", "a-1", "")
			if got, err := f.svc.Settled(t.Context(), alice, session.ID, 20*time.Millisecond); err != nil || got.State != livetv.SessionStarting {
				t.Fatalf("held for no longer than asked: %+v, %v", got, err)
			}
			settled := make(chan livetv.Session, 1)
			go func() {
				got, err := f.svc.Settled(t.Context(), alice, session.ID, time.Minute)
				if err != nil {
					t.Error(err)
				}
				settled <- got
			}()
			f.eventually(t, "the read held", func() bool { return f.svc.onItsWay(session.ID).waiting.Load() == 1 })
			select {
			case got := <-settled:
				t.Fatalf("answered while it starts: %+v", got)
			default:
			}
			open()
			want := livetv.SessionReady
			if refusal != nil {
				want = livetv.SessionEnded
			}
			select {
			case got := <-settled:
				if got.State != want {
					t.Errorf("answered %q, want %q", got.State, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("not answered when it had started")
			}
			if _, err := f.svc.Settled(t.Context(), bob, session.ID, time.Minute); !errors.Is(err, livetv.ErrNotFound) {
				t.Errorf("another viewer's read: %v", err)
			}
		})
	}
}

// settling is a store in which a start comes to something just after it was read.
type settling struct {
	livetv.SessionStore
	settle func()
}

func (s settling) Get(ctx context.Context, id string) (livetv.Session, error) {
	session, err := s.SessionStore.Get(ctx, id)
	if session.State == livetv.SessionStarting {
		s.settle()
	}
	return session, err
}

// A read that finds a session starting, and then nothing to wait for, came as it had
// started: it answers that.
func TestAReadDoesNotMissTheStart(t *testing.T) {
	f := newFixture(t)
	open := f.waitsAt()
	session := f.mustStart(t, alice, "c1", "a-1", "")
	tune := f.svc.onItsWay(session.ID)
	f.svc.cfg.Store = settling{f.store, func() {
		open()
		<-tune.done
	}}
	if got, err := f.svc.Settled(t.Context(), alice, session.ID, time.Minute); err != nil || got.State != livetv.SessionReady {
		t.Errorf("answered %q, %v", got.State, err)
	}
}

// A start refused after it was answered as starting: the session says it
// ended and why, its profile is told, and a repeat gets the refusal itself.
func TestALateRefusalIsReadFromTheSession(t *testing.T) {
	for _, c := range []struct {
		err    error
		reason livetv.EndReason
	}{
		{livetv.ErrUpstreamUnavailable, livetv.EndUpstreamLost},
		{livetv.ErrUnsupportedSource, livetv.EndUnsupported},
		{livetv.ErrConversionTooSlow, livetv.EndIngestEnded},
		{&livetv.LimitError{Scope: livetv.LimitConversionOff}, livetv.EndUnsupported},
		{&livetv.LimitError{Scope: livetv.LimitSource}, livetv.EndIngestEnded},
	} {
		f := newFixture(t)
		open := f.waitsAt()
		f.feeder.startErr = c.err
		session := f.mustStart(t, alice, "c1", "a-1", "")
		open()
		f.eventually(t, "the session's end", func() bool { return f.read(t, alice, session.ID).State == livetv.SessionEnded })
		if got := f.read(t, alice, session.ID); got.EndReason != livetv.EndRefused || got.Refusal != livetv.RefusalOf(c.err) || got.Refusal.EndReason() != c.reason {
			t.Errorf("%v: ended %q, refusal %q shown as %q; want it shown as %q", c.err, got.EndReason, got.Refusal, got.Refusal.EndReason(), c.reason)
		}
		f.eventually(t, "the event", func() bool { return slices.Equal(f.events.all(), []string{session.ID + " " + string(c.reason)}) })
		if _, err := f.start(t, alice, "c1", "a-1", ""); livetv.RefusalOf(err) != livetv.RefusalOf(c.err) {
			t.Errorf("a repeat of the refused attempt: %v, want %v", err, c.err)
		}
	}
}

// A player's next start takes the place of its unfinished one at once: on a
// source of one stream, with an account of one stream, and whether the
// request of the first is still waiting, was answered or was given up.
func TestTheNextStartTakesThePlaceOfAnUnfinishedOne(t *testing.T) {
	for _, first := range []string{"waiting", "answered", "given up"} {
		t.Run(first, func(t *testing.T) {
			f := newFixture(t)
			f.limits.MaxStreams = 1
			f.svc.cfg.AbandonedExpiry = time.Hour
			stuck := make(chan struct{})
			defer close(stuck)
			f.feeder.gateOf = map[string]chan struct{}{"c1": stuck}
			var id string
			var pending <-chan result
			switch first {
			case "waiting":
				pending = f.startAsync(alice, "c1", "a-1", "")
				f.eventually(t, "the feed's claim", func() bool { return f.owners.Usage().Claims == 1 })
				held, _ := f.store.List(t.Context(), livetv.SessionFilter{UserID: 1})
				id = held[0].ID
			case "answered":
				f.svc.cfg.StartAnswer = 30 * time.Millisecond
				id = f.mustStart(t, alice, "c1", "a-1", "").ID
				f.svc.cfg.StartAnswer = livetv.StartAnswer
			case "given up":
				id = f.abandonStart(t, alice, "c1", "a-1")
			}
			next := f.mustStart(t, alice, "c2", "a-2", "")
			if next.State != livetv.SessionReady {
				t.Fatalf("the next channel: %+v", next)
			}
			if old := f.read(t, alice, id); old.EndReason != livetv.EndReplaced {
				t.Fatalf("the unfinished start ended as %q", old.EndReason)
			}
			if pending != nil {
				if r := <-pending; r.err != nil || r.session.EndReason != livetv.EndReplaced {
					t.Fatalf("its request was answered %+v, %v", r.session, r.err)
				}
			}
			if usage := f.owners.Usage(); usage.Claims != 1 || len(f.hub.Ingests()) != 1 {
				t.Fatalf("%d claims, %d ingests; want the next channel's alone", usage.Claims, len(f.hub.Ingests()))
			}
		})
	}
}

// A session that got ready and was never fetched from is one its player may
// not know of (the answer was lost): the player's next start frees it too.
// Another player's session of the same profile is left alone.
func TestANewStartFreesASessionItsPlayerNeverSaw(t *testing.T) {
	f := newFixture(t)
	phone := f.mustStart(t, alice2, "c3", "p-1", "")
	lost := f.mustStart(t, alice, "c1", "a-1", "")
	f.mustStart(t, alice, "c2", "a-2", "")
	if got := f.read(t, alice, lost.ID); got.EndReason != livetv.EndReplaced {
		t.Fatalf("the session its player never saw: %+v", got)
	}
	if got := f.read(t, alice, phone.ID); got.State != livetv.SessionReady {
		t.Fatalf("another player's session: %+v", got)
	}
}

// Trying the same slow channel again goes on with the connection the first
// try opened: the source is dialed once.
func TestTryingAStartingChannelAgainKeepsItsConnection(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams = 1
	open := f.waitsAt()
	first := f.mustStart(t, alice, "c1", "a-1", "")
	second := f.mustStart(t, alice, "c1", "a-2", "")
	if got := f.read(t, alice, first.ID); got.EndReason != livetv.EndReplaced {
		t.Fatalf("the first try: %+v", got)
	}
	open()
	f.eventually(t, "the second try ready", func() bool { return f.read(t, alice, second.ID).State == livetv.SessionReady })
	if feeds := f.feeder.feeds.Load(); feeds != 1 {
		t.Fatalf("the source was dialed %d times", feeds)
	}
}

// The channel a player shows is replaced by the start that gets ready, not
// by the unfinished one between: whichever of the two the request names.
func TestAnUnfinishedSwitchHandsOnWhatItReplaces(t *testing.T) {
	for _, names := range []string{"the channel shown", "the unfinished switch", "nothing"} {
		t.Run(names, func(t *testing.T) {
			f := newFixture(t)
			shown := f.mustPlay(t, alice, "c1", "a-1", "")
			stuck := make(chan struct{})
			defer close(stuck)
			f.feeder.gateOf = map[string]chan struct{}{"c3": stuck}
			f.svc.cfg.StartAnswer = 30 * time.Millisecond
			unfinished := f.mustStart(t, alice, "c3", "a-2", shown.ID)
			f.svc.cfg.StartAnswer = livetv.StartAnswer
			if !f.hub.IsAttached(shown.ID) {
				t.Fatal("the channel shown ended before the switch was ready")
			}
			replace := map[string]string{"the channel shown": shown.ID, "the unfinished switch": unfinished.ID}[names]
			next := f.mustStart(t, alice, "t1", "a-3", replace)
			if got := f.read(t, alice, shown.ID); got.EndReason != livetv.EndReplaced {
				t.Fatalf("the channel shown: %+v", got)
			}
			if attached := f.hub.Attached(); !slices.Equal(attached, []string{next.ID}) {
				t.Fatalf("attached %v, want only %s", attached, next.ID)
			}
		})
	}
}

// Stopping a session that is still starting frees its stream at once, and
// is no failure of the channel.
func TestStoppingAStartFreesItsStream(t *testing.T) {
	f := newFixture(t)
	open := f.waitsAt()
	defer open()
	session := f.mustStart(t, alice, "c1", "a-1", "")
	if err := f.svc.Stop(t.Context(), alice, session.ID); err != nil {
		t.Fatal(err)
	}
	f.eventually(t, "the claim given back", func() bool { return f.owners.Usage().Claims == 0 })
	if got := f.read(t, alice, session.ID); got.EndReason != livetv.EndStopped {
		t.Fatalf("a stopped start: %+v", got)
	}
	if told := f.events.all(); len(told) != 0 {
		t.Fatalf("its player was told of its own stop: %v", told)
	}
}

// When the player whose start began a transcode moves on, a viewer who
// waited for the same start is charged for it: it does not run unpaid.
func TestATranscodeIsChargedToWhoIsLeftWaiting(t *testing.T) {
	f := newFixture(t)
	gate := make(chan struct{})
	f.feeder.gateOf = map[string]chan struct{}{"t1": gate}
	starter := f.startAsync(alice, "t1", "a-1", "")
	f.eventually(t, "the starter's feed", func() bool { return f.owners.Usage().Claims == 1 })
	joiner := f.startAsync(bob, "t1", "b-1", "")
	f.eventually(t, "the joiner", func() bool { return len(f.hub.Attached()) == 2 })
	f.mustStart(t, alice, "c1", "a-2", "")
	<-starter
	close(gate)
	if r := <-joiner; r.err != nil || !r.session.ChargedTranscode {
		t.Fatalf("the viewer left waiting: %+v, %v", r.session, r.err)
	}
}

// slowAdmission holds the admission of one account's transcode, and answers
// it as refused says.
type slowAdmission struct {
	livetv.AccountLimits
	entered, release chan struct{}
	mayNot           map[int]bool
}

func (s slowAdmission) AdmitTranscode(_ context.Context, userID int, _, _ livetv.AccountCounts) error {
	if userID == alice.Scope.UserID {
		close(s.entered)
		<-s.release
	}
	if s.mayNot[userID] {
		return &livetv.LimitError{Scope: livetv.LimitConversionOff}
	}
	return nil
}

// A player whose account may not convert cannot leave a transcode running for
// those who joined by being gone when the refusal comes: one of them whose
// account may convert is charged, and with none the channel ends. When its
// account was admitted, they watch on, as when it leaves a moment later.
func TestAPlayerThatLeavesAsItIsChargedLeavesNoFreeTranscode(t *testing.T) {
	for _, bobMayNot := range []bool{false, true} {
		for _, aliceMayNot := range []bool{false, true} {
			t.Run(fmt.Sprintf("starter refused %t, joiner refused %t", aliceMayNot, bobMayNot), func(t *testing.T) {
				f := newFixture(t)
				f.hub.SetTranscodeAdmitter(f.svc.AdmitReplan)
				limits := slowAdmission{AccountLimits: f.svc.cfg.Limits, entered: make(chan struct{}), release: make(chan struct{}),
					mayNot: map[int]bool{alice.Scope.UserID: aliceMayNot, bob.Scope.UserID: bobMayNot}}
				f.svc.cfg.Limits = limits
				starter := f.startAsync(alice, "t1", "a-1", "")
				<-limits.entered
				joined := f.mustStart(t, bob, "t1", "b-1", "")
				held, _ := f.store.List(t.Context(), livetv.SessionFilter{UserID: alice.Scope.UserID})
				if err := f.svc.Stop(t.Context(), alice, held[0].ID); err != nil {
					t.Fatal(err)
				}
				close(limits.release)
				<-starter
				got := f.read(t, bob, joined.ID)
				state, charged, ingests := livetv.SessionReady, aliceMayNot, 1
				if aliceMayNot && bobMayNot {
					state, charged, ingests = livetv.SessionEnded, false, 0
				}
				if got.State != state || got.ChargedTranscode != charged || len(f.hub.Ingests()) != ingests {
					t.Fatalf("the viewer who is left: %s, charged %t, with %d ingests; want %s, %t, %d",
						got.State, got.ChargedTranscode, len(f.hub.Ingests()), state, charged, ingests)
				}
			})
		}
	}
}

// Once a channel is known to need converting, an account that may not
// convert is refused before its switch gives up the channel it watches,
// within one source, where the old channel is otherwise closed first.
func TestAKnownConversionIsRefusedBeforeTheOldChannelEnds(t *testing.T) {
	f := newFixture(t)
	seen := f.mustPlay(t, bob, "t1", "b-1", "")
	if err := errors.Join(f.svc.Stop(t.Context(), bob, seen.ID), f.hub.EndChannel(t.Context(), "t1")); err != nil {
		t.Fatal(err)
	}
	watching := f.mustPlay(t, alice, "c3", "a-1", "")
	f.svc.cfg.Limits = noConversion{f.svc.cfg.Limits}
	_, err := f.start(t, alice, "t1", "a-2", watching.ID)
	if scopeOf(err) != livetv.LimitConversionOff {
		t.Fatalf("a switch to a channel that needs converting: %v", err)
	}
	if _, err := f.svc.Heartbeat(t.Context(), alice, watching.ID, livetv.Beat{}); err != nil || !f.hub.IsAttached(watching.ID) {
		t.Fatalf("the channel watched before: %v", err)
	}
}

type noConversion struct{ livetv.AccountLimits }

func (noConversion) AdmitTranscode(context.Context, int, livetv.AccountCounts, livetv.AccountCounts) error {
	return &livetv.LimitError{Scope: livetv.LimitConversionOff}
}

// A session paused for longer than its rewind window holds a stream for
// nothing: it ends as expired, by the player's own heartbeat or, for one
// that only goes on fetching playlists, by the reaper. One without a window
// has half an hour. Resuming in time starts the count again.
func TestAPausedSessionEndsWithItsWindow(t *testing.T) {
	for _, c := range []struct {
		channel string
		limit   time.Duration
	}{{"c1", time.Hour}, {"c3", livetv.PausedExpiry}} {
		for _, reaped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reaped %t", c.channel, reaped), func(t *testing.T) {
				f := newFixture(t)
				session := f.mustPlay(t, alice, c.channel, "a-1", "")
				beat := func(paused bool) error {
					_, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{Paused: paused})
					return err
				}
				pass := func(d time.Duration, paused bool) {
					t.Helper()
					for ; d > 0; d -= livetv.HeartbeatInterval {
						f.clock.Advance(livetv.HeartbeatInterval)
						if err := beat(paused); err != nil {
							t.Fatalf("a heartbeat %v before the limit: %v", d, err)
						}
						if _, err := f.svc.Reap(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
				}
				pass(c.limit, true)
				if err := beat(false); err != nil {
					t.Fatalf("resuming at the limit: %v", err)
				}
				pass(c.limit+livetv.HeartbeatInterval, true)
				f.clock.Advance(livetv.HeartbeatInterval)
				if reaped {
					if n, err := f.svc.Reap(t.Context()); err != nil || n != 1 {
						t.Fatalf("reaped %d, %v", n, err)
					}
				} else if err := beat(true); !errors.Is(err, livetv.ErrSessionEnded) {
					t.Fatalf("a heartbeat past the limit: %v", err)
				}
				if got := f.read(t, alice, session.ID); got.EndReason != livetv.EndExpired || f.hub.IsAttached(session.ID) {
					t.Fatalf("a session paused past its window: %+v", got)
				}
			})
		}
	}
}

// Players that pick channels faster than they open leave nothing behind:
// while they do, no player has more than the one it shows and the one on
// its way. Once they stop what they know of, whatever a request that was
// given up still made ends by itself, and no session, ingest or claim is left.
func TestRapidSwitchingLeavesNothingBehind(t *testing.T) {
	f := newFixture(t)
	f.svc.cfg.StartAnswer = 2 * time.Millisecond
	f.svc.cfg.AbandonedExpiry = 100 * time.Millisecond
	f.feeder.delay = 5 * time.Millisecond
	channels := []string{"c1", "c2", "c3", "t1", "t2"}
	var wg sync.WaitGroup
	for player := range 6 {
		wg.Go(func() {
			viewer := livetv.Viewer{Scope: access.Scope{UserID: 1 + player%2, ProfileID: []string{"alice", "bob"}[player%2]},
				LoginSessionID: "login", PlayerInstanceID: fmt.Sprint("player-", player)}
			rng := rand.New(rand.NewPCG(uint64(player), 21))
			shown := ""
			for n := range 60 {
				replace := shown
				if rng.IntN(4) == 0 {
					replace = "" // An app that lost track of what it shows.
				}
				ctx, giveUp := context.WithTimeout(context.Background(), time.Duration(rng.IntN(4))*time.Millisecond)
				session, err := f.svc.Start(ctx, livetv.StartRequest{Viewer: viewer, ChannelID: channels[rng.IntN(len(channels))],
					AttemptID: fmt.Sprint("a-", n), ReplaceSessionID: replace, InstallationID: installation})
				giveUp()
				if err == nil && rng.IntN(3) == 0 {
					if played, err := f.svc.Heartbeat(context.Background(), viewer, session.ID, livetv.Beat{}); err == nil && played.State == livetv.SessionReady {
						shown = session.ID
					}
				}
				// The one it shows and the one on its way. A second try of
				// a channel holds the first try's place until it has its own.
				var held []livetv.Session
				for wait := 0; wait < 2000; wait++ {
					held, _ = f.store.List(context.Background(), livetv.SessionFilter{UserID: viewer.Scope.UserID, PlayerInstanceID: viewer.PlayerInstanceID})
					if len(held) <= 2 {
						break
					}
					time.Sleep(time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state.
				}
				if len(held) > 2 {
					for _, h := range held {
						t.Errorf("shown %.4s; holds %.4s on %s: %s, ready %t, seen %t, replaces %.4s", shown, h.ID, h.ChannelID, h.State, !h.ReadyAt.IsZero(), h.Seen, h.ReplacedSessionID)
					}
					return
				}
			}
			held, _ := f.store.List(context.Background(), livetv.SessionFilter{UserID: viewer.Scope.UserID, PlayerInstanceID: viewer.PlayerInstanceID})
			for _, session := range held {
				_ = f.svc.Stop(context.Background(), viewer, session.ID)
			}
		})
	}
	wg.Wait()
	f.eventually(t, "the starts nobody came for to end", func() bool {
		left, _ := f.store.List(t.Context(), livetv.SessionFilter{})
		return len(left) == 0
	})
	// The channels last watched are in their grace period, an hour here.
	for _, channel := range channels {
		if err := f.hub.EndChannel(t.Context(), channel); err != nil {
			t.Fatal(err)
		}
	}
	f.eventually(t, "every start to finish", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return len(f.svc.starting) == 0
	})
	usage := f.owners.Usage()
	left, _ := f.store.List(t.Context(), livetv.SessionFilter{})
	if usage.Claims != 0 || len(f.hub.Ingests()) != 0 || len(f.hub.Attached()) != 0 || len(left) != 0 {
		t.Fatalf("left behind: %+v, ingests %v, attached %v, sessions %d", usage, f.hub.Ingests(), f.hub.Attached(), len(left))
	}
	if open := f.feeder.open.Load(); open != 0 {
		t.Fatalf("%d connections still open", open)
	}
}

type stalledAccess struct{}

func (stalledAccess) LiveAccess(context.Context, access.Scope, string, time.Time) (livetv.LiveAccess, error) {
	return livetv.LiveAccess{}, fmt.Errorf("read the profile's access: %w", context.DeadlineExceeded)
}

// A start whose access check ran out of time reserved nothing: the player is
// told to ask again, not that the server failed.
func TestAStartThatReservedNothingIsAskedForAgain(t *testing.T) {
	f := newFixture(t)
	f.parts.Access = stalledAccess{}
	if _, err := f.start(t, alice, "c1", "a-1", ""); !errors.Is(err, livetv.ErrCoordination) {
		t.Fatalf("the start: %v", err)
	}
	f.wantLive(t, "after a start that reserved nothing")
}

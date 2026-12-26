package session

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
)

// lateStart starts a channel whose feed waits, for a request that is
// answered starting; ready lets the feed go on and waits for the session.
func (f *fixture) lateStart(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string) (late livetv.Session, ready func()) {
	t.Helper()
	gate, answer := make(chan struct{}), f.svc.cfg.StartAnswer
	f.feeder.gateOf = map[string]chan struct{}{channel: gate}
	f.svc.cfg.StartAnswer = 30 * time.Millisecond
	late = f.mustStart(t, viewer, channel, attempt, replace)
	f.svc.cfg.StartAnswer = answer
	return late, func() {
		t.Helper()
		close(gate)
		f.eventually(t, "the late start to finish", func() bool {
			f.svc.mu.Lock()
			defer f.svc.mu.Unlock()
			return f.svc.starting[late.ID] == nil
		})
	}
}

func (f *fixture) fetch(id string) error {
	f.parts.SessionStore, f.parts.Sessions = f.svc.cfg.Store, f.svc
	guard := delivery.Guard{Parts: f.parts, Now: f.clock.Now,
		LoginSessions: func(context.Context, string, int) (bool, error) { return true, nil }}
	_, err := guard.Authorize(context.Background(), id)
	return err
}

func (f *fixture) wantLive(t *testing.T, when string, want ...string) {
	t.Helper()
	held, _ := f.store.List(t.Context(), livetv.SessionFilter{})
	live := make([]string, 0, len(held))
	for _, session := range held {
		live = append(live, session.ID)
	}
	attached := f.hub.Attached()
	slices.Sort(want)
	slices.Sort(attached)
	if !slices.Equal(live, want) || !slices.Equal(attached, want) {
		t.Fatalf("%s: sessions %v, attached %v; want %v", when, live, attached, want)
	}
}

// An app that loses track of a session it played neither names nor stops it.
// Its next start ends it as replaced all the same, on a source or an account
// that has no other stream. Other players of the same profile, two tabs say,
// are not touched.
func TestAPlayerHasOnePicture(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams = 2
	tab := f.mustPlay(t, alice2, "c3", "p-1", "")
	forgotten := f.mustPlay(t, alice, "c1", "a-1", "")
	next := f.mustPlay(t, alice, "c2", "a-2", "")
	f.wantLive(t, "after a start that names nothing", tab.ID, next.ID)
	if got := f.read(t, alice, forgotten.ID); got.EndReason != livetv.EndReplaced {
		t.Fatalf("the session the app forgot ended as %q", got.EndReason)
	}
	// Naming one that is gone leaves nothing behind either.
	last := f.mustPlay(t, alice, "c1", "a-3", forgotten.ID)
	f.wantLive(t, "after a start that names an ended session", tab.ID, last.ID)
}

// While a start is on its way, and when it is refused, the player keeps the
// session it shows, whatever the start named, and nothing else.
func TestARefusedStartLeavesOnlyWhatThePlayerShows(t *testing.T) {
	for _, names := range []string{"the one shown", "an unfinished start", "one that got ready unheard", "nothing"} {
		t.Run(names, func(t *testing.T) {
			f := newFixture(t)
			f.svc.cfg.Limits = noConversion{f.svc.cfg.Limits}
			shown := f.mustPlay(t, alice, "c1", "a-1", "")
			replace := ""
			switch names {
			case "the one shown":
				replace = shown.ID
			case "an unfinished start":
				late, _ := f.lateStart(t, alice, "c3", "a-2", shown.ID)
				replace = late.ID
			case "one that got ready unheard":
				late, ready := f.lateStart(t, alice, "c3", "a-2", shown.ID)
				ready()
				replace = late.ID
			}
			if _, err := f.start(t, alice, "t1", "a-3", replace); scopeOf(err) != livetv.LimitConversionOff {
				t.Fatalf("the refused start: %v", err)
			}
			f.wantLive(t, "after the refusal", shown.ID)
		})
	}
}

// A start that gets ready after its viewer went back to the channel they were
// watching does not end that channel: it ends by itself, unheard. A player
// that does come for it, in whichever way, has moved on.
func TestALateStartWinsOnlyOnceItsPlayerComes(t *testing.T) {
	for name, comes := range map[string]func(f *fixture, id, shown string) error{
		"nobody":  nil,
		"a fetch": func(f *fixture, id, _ string) error { return f.fetch(id) },
		"a heartbeat": func(f *fixture, id, _ string) error {
			_, err := f.svc.Heartbeat(context.Background(), alice, id, livetv.Beat{})
			return err
		},
		"a repeat of the attempt": func(f *fixture, _, shown string) error {
			_, err := f.svc.Start(context.Background(), livetv.StartRequest{Viewer: alice, ChannelID: "c3", AttemptID: "a-2",
				ReplaceSessionID: shown, InstallationID: installation})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.svc.cfg.AbandonedExpiry = 200 * time.Millisecond
			shown := f.mustPlay(t, alice, "c1", "a-1", "")
			late, ready := f.lateStart(t, alice, "c3", "a-2", shown.ID)
			ready()
			if comes == nil {
				f.eventually(t, "the late start's end", func() bool { return f.read(t, alice, late.ID).State == livetv.SessionEnded })
				f.wantLive(t, "after the viewer went back", shown.ID)
				return
			}
			if err := comes(f, late.ID, shown.ID); err != nil {
				t.Fatal(err)
			}
			f.wantLive(t, "after the player came for the late start", late.ID)
			if got := f.read(t, alice, shown.ID); got.EndReason != livetv.EndReplaced {
				t.Fatalf("the channel it left ended as %q", got.EndReason)
			}
		})
	}
}

// A repeat of an earlier start, delayed on its way, does not take the place of
// the newer choice: it is told that it was replaced.
func TestARepeatOfAnOlderStartChangesNothing(t *testing.T) {
	f := newFixture(t)
	first := f.mustPlay(t, alice, "c1", "a-1", "")
	second := f.mustPlay(t, alice, "c3", "a-2", first.ID)
	again := f.mustStart(t, alice, "c1", "a-1", "")
	if again.ID != first.ID || again.EndReason != livetv.EndReplaced {
		t.Fatalf("the repeat: %+v", again)
	}
	f.wantLive(t, "after the repeat", second.ID)
}

// interrupted is the store, which once armed runs then a single time: right
// after a session with something to replace was touched, and before whoever
// touched it goes on.
type interrupted struct {
	*Store
	armed atomic.Bool
	then  func()
}

func (s *interrupted) Touch(ctx context.Context, id string, expiresAt time.Time, change func(*livetv.Session)) (livetv.Session, error) {
	session, err := s.Store.Touch(ctx, id, expiresAt, change)
	if err == nil && session.Replaces != "" && s.armed.CompareAndSwap(true, false) {
		s.then()
	}
	return session, err
}

// A start that a newer one of its player overtook has nothing left to take
// over: the channel on screen plays on until the newer one is ready. That
// holds up to the last step, however the older one's player came for it.
func TestAnOvertakenStartEndsNothing(t *testing.T) {
	for name, comes := range map[string]func(f *fixture, id string) error{
		"answered ready": nil,
		"a fetch":        func(f *fixture, id string) error { return f.fetch(id) },
		"a heartbeat": func(f *fixture, id string) error {
			_, err := f.svc.Heartbeat(context.Background(), alice, id, livetv.Beat{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			store := &interrupted{Store: f.store}
			f.svc.cfg.Store = store
			shown := f.mustPlay(t, alice, "c1", "a-1", "")
			var newer <-chan result
			opens := make(chan struct{})
			store.then = func() {
				newer = f.startAsync(alice, "t1", "a-3", shown.ID)
				f.eventually(t, "the newer start", func() bool {
					held, _ := f.store.List(context.Background(), livetv.SessionFilter{ChannelID: "t1"})
					older, _ := f.store.List(context.Background(), livetv.SessionFilter{ChannelID: "c3"})
					return len(held) == 1 && len(older) == 0 && f.hub.IsAttached(held[0].ID)
				})
			}
			if comes == nil {
				f.feeder.gateOf = map[string]chan struct{}{"t1": opens}
				store.armed.Store(true)
				_, _ = f.start(t, alice, "c3", "a-2", shown.ID)
			} else {
				late, ready := f.lateStart(t, alice, "c3", "a-2", shown.ID)
				ready()
				f.feeder.gateOf = map[string]chan struct{}{"t1": opens}
				store.armed.Store(true)
				_ = comes(f, late.ID)
			}
			if held := f.read(t, alice, shown.ID); held.State == livetv.SessionEnded || !f.hub.IsAttached(shown.ID) {
				t.Errorf("while the newer start opens, the channel on screen is %s (%s)", held.State, held.EndReason)
			}
			close(opens)
			if came := <-newer; came.err != nil {
				t.Fatal(came.err)
			} else if f.read(t, alice, shown.ID).State != livetv.SessionEnded {
				f.wantLive(t, "once the newer start is ready", came.session.ID)
			}
		})
	}
}

// A repeat of an attempt can come for its session while the first request,
// which was answered long ago, is finishing. The session is the player's
// then, with its whole expiry, and does not end as one that nobody came for.
func TestARepeatKeepsTheSessionItCameFor(t *testing.T) {
	f := newFixture(t)
	store := &interrupted{Store: f.store}
	f.svc.cfg.Store = store
	shown := f.mustPlay(t, alice, "c1", "a-1", "")
	var again livetv.Session
	store.then = func() {
		f.clock.Advance(time.Millisecond)
		again = f.mustStart(t, alice, "c3", "a-2", shown.ID)
	}
	late, ready := f.lateStart(t, alice, "c3", "a-2", shown.ID)
	f.svc.cfg.StartAnswer = 30 * time.Millisecond
	store.armed.Store(true)
	ready()
	held := f.read(t, alice, late.ID)
	if again.ID != late.ID || again.State != livetv.SessionReady || !held.ExpiresAt.Equal(again.ExpiresAt) {
		t.Fatalf("the repeat was answered %s until %v; the session now runs until %v", again.State, again.ExpiresAt, held.ExpiresAt)
	}
	f.wantLive(t, "after the repeat", late.ID)
}

package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// staleCreate hands a repeat the record as Create read it, and holds the
// repeat until the first request has returned.
type staleCreate struct {
	*Store
	captured chan livetv.Session
	hold     chan struct{}
}

func (s *staleCreate) Create(ctx context.Context, session livetv.Session) (livetv.Session, bool, error) {
	stored, created, err := s.Store.Create(ctx, session)
	if !created {
		s.captured <- stored
		if s.hold != nil {
			<-s.hold
		}
	}
	return stored, created, err
}

// TestARepeatThatLooksAfterTheFirstIsAnswered: a repeat whose first request
// was answered between the repeat's reservation and its look for the start
// in flight is answered what the record holds now, not what it held.
func TestARepeatThatLooksAfterTheFirstIsAnswered(t *testing.T) {
	f := newFixture(t)
	f.feeder.gate = make(chan struct{})
	f.feeder.startErr = livetv.ErrUpstreamDenied
	hold := make(chan struct{})
	captured := make(chan livetv.Session)
	f.svc.cfg.Store = &staleCreate{Store: f.store, hold: hold, captured: captured}
	first := f.startAsync(alice, "c3", "a-1", "")
	f.eventually(t, "the first reservation", f.reserved(t, 1, 1))
	again := f.startAsync(alice, "c3", "a-1", "")
	stale := <-captured
	close(f.feeder.gate)
	one := <-first
	close(hold)
	two := <-again
	if stale.State != livetv.SessionStarting || !errors.Is(one.err, livetv.ErrUpstreamDenied) || !errors.Is(two.err, livetv.ErrUpstreamDenied) {
		t.Fatalf("repeat captured %q, first returned %v, repeat returned %v", stale.State, one.err, two.err)
	}
}

// TestAnAbandonedStartEndsWithAMovingClock: with the clock moving as it
// does in production, an abandoned start's timer ends the session, takes it
// off the hub and tells its profile.
func TestAnAbandonedStartEndsWithAMovingClock(t *testing.T) {
	f := newFixture(t)
	f.store.now, f.svc.cfg.Now = time.Now, time.Now
	f.svc.cfg.AbandonedExpiry = 100 * time.Millisecond
	f.feeder.gate = make(chan struct{})
	id := f.abandonStart(t, alice, "c3", "a-1")
	close(f.feeder.gate)
	f.eventually(t, "the abandoned session's end", func() bool {
		return f.owners.Usage().Claims == 0 && slices.Contains(f.events.all(), id+" expired")
	})
}

// marks is a Playability with marked channels.
type marks map[string]bool

func (m marks) MarkUnplayable(context.Context, string, livetv.Unplayable) error { return nil }
func (m marks) Unplayable(_ context.Context, channelID string, _ time.Time) (livetv.Unplayable, bool, error) {
	return livetv.Unplayable{Reason: livetv.UnsupportedSource}, m[channelID], nil
}

// TestAChannelMarkedUnplayableIsNotJoined: a start of a channel the server
// found it cannot play answers so without holding a slot or dialing.
func TestAChannelMarkedUnplayableIsNotJoined(t *testing.T) {
	f := newFixture(t)
	f.parts.Playability = marks{"c3": true}
	if _, err := f.start(t, alice, "c3", "a-1", ""); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Fatalf("a marked channel: %v", err)
	}
	if live, _, _ := f.store.CountAccount(t.Context(), 1); live != 0 || len(f.hub.Ingests()) != 0 {
		t.Fatalf("a marked channel took %d reservations and %d ingests", live, len(f.hub.Ingests()))
	}
	f.mustStart(t, alice, "c1", "a-2", "")
}

// TestARefusedTranscodeStarterEndsItForItsJoiners: a starter refused at
// its account's transcode limit ends the transcode for a viewer of another
// account who joined it while it started; nothing runs uncharged.
func TestARefusedTranscodeStarterEndsItForItsJoiners(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	f.mustStart(t, alice, "t1", "a-1", "")
	f.feeder.gate = make(chan struct{})
	refused := f.startAsync(alice2, "t2", "phone-1", "")
	f.eventually(t, "the starter's reservation", f.reserved(t, 1, 2))
	joiner := f.startAsync(bob, "t2", "b-1", "")
	f.eventually(t, "the joiner's reservation", f.reserved(t, 2, 1))
	close(f.feeder.gate)
	if r := <-refused; scopeOf(r.err) != livetv.LimitConversions {
		t.Fatalf("the starter: %v", r.err)
	}
	r := <-joiner
	f.eventually(t, "the joiner's end", func() bool {
		session, err := f.store.Get(t.Context(), r.session.ID)
		return r.err != nil || (err == nil && session.State == livetv.SessionEnded)
	})
	f.eventually(t, "one transcode", func() bool { return len(f.hub.Ingests()) == 1 })
}

// projection records the scope it is asked with and answers by ceiling.
type projection struct {
	mu     sync.Mutex
	scopes []access.Scope
	ctxErr error
}

func (p *projection) LiveAccess(ctx context.Context, scope access.Scope, _ string, _ time.Time, _ time.Duration) (tv.LiveAccess, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scopes, p.ctxErr = append(p.scopes, scope), ctx.Err()
	if scope.MaxContentRating == "G" {
		return tv.LiveAccess{}, livetv.ErrNotFound
	}
	return tv.LiveAccess{SourceID: "s"}, nil
}

// TestAccessDecidesByTheProfilesLimitsNow: whatever scope a caller holds,
// access decides by the limits the profile has now, read again once they
// are older than the reuse time; a profile that is gone is not found; a
// read that fails is not a refusal; and a caller's canceled context does
// not fail the reads.
func TestAccessDecidesByTheProfilesLimitsNow(t *testing.T) {
	var mu sync.Mutex
	ceiling, failing, missing := "", false, false
	limits := NewProfileLimits(func(ctx context.Context, _ int, _ string) (access.MaturityLimits, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case ctx.Err() != nil:
			return access.MaturityLimits{}, ctx.Err()
		case missing:
			return access.MaturityLimits{}, access.ErrProfileNotFound
		case failing:
			return access.MaturityLimits{}, errors.New("store unreachable")
		}
		return access.MaturityLimits{MaxContentRating: ceiling}, nil
	})
	limits.fresh = 20 * time.Millisecond
	set := func(c string, fail, gone bool) {
		mu.Lock()
		ceiling, failing, missing = c, fail, gone
		mu.Unlock()
		time.Sleep(30 * time.Millisecond) //nolint:forbidigo // longer than the reuse time the test set.
	}
	p := &projection{}
	allowed := Access{Projection: p, Limits: limits}
	held := alice.Scope // as the session started: no limit
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := allowed.LiveAccess(canceled, held, "c1", time.Now()); err != nil || p.ctxErr != nil {
		t.Fatalf("a check with a canceled caller: %v, reads saw %v", err, p.ctxErr)
	}
	set("G", false, false)
	if _, err := allowed.LiveAccess(context.Background(), held, "c1", time.Now()); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("after the profile's ceiling became G: %v", err)
	}
	set("", true, false)
	if _, err := allowed.LiveAccess(context.Background(), held, "c1", time.Now()); err == nil || errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a read that failed: %v, want an error that is not a refusal", err)
	}
	set("", false, true)
	if _, err := allowed.LiveAccess(context.Background(), held, "c1", time.Now()); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a profile that is gone: %v", err)
	}
}

package delivery_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A stream that is read on keeps no session: a player that is gone must not hold
// its place in the source with a connection it forgot.
func TestRecheckExtendsNothing(t *testing.T) {
	w := newWorld(t)
	started, _ := w.start("channel-1", "a", viewer)
	before := w.ended(started.ID)
	w.clock.Advance(livetv.SessionExpiry / 2)
	checked, err := w.parts.FetchGuard.Recheck(t.Context(), started.ID)
	if err != nil || !checked.ExpiresAt.Equal(before.ExpiresAt) || checked.Seen != before.Seen {
		t.Fatalf("expires %v, was %v; seen %t; %v", checked.ExpiresAt, before.ExpiresAt, checked.Seen, err)
	}
	if fetched, err := w.parts.FetchGuard.Authorize(t.Context(), started.ID); err != nil || !fetched.ExpiresAt.After(before.ExpiresAt) {
		t.Fatalf("a request does extend it: %v, %v", fetched.ExpiresAt, err)
	}
	w.access.set(func(a *allowed) { a.refused = true })
	if _, err := w.parts.FetchGuard.Recheck(t.Context(), started.ID); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("access withdrawn: %v", err)
	}
	if got := w.ended(started.ID); got.EndReason != livetv.EndAccessChanged {
		t.Errorf("ended as %q", got.EndReason)
	}
}

// readerHub records how far back a stream may begin, and has none to give.
type readerHub struct {
	livetv.Hub
	most []time.Duration
}

func (h *readerHub) SessionReader(_ context.Context, _ string, _ livetv.StartDelay, most time.Duration) (livetv.RingReader, error) {
	h.most = append(h.most, most)
	return nil, livetv.ErrIngestEnded
}

// A player is given nothing older than its session may rewind to.
func TestADirectStreamKeepsToTheRewindWindow(t *testing.T) {
	w := newWorld(t)
	w.access.set(func(a *allowed) { a.timeshift = time.Hour })
	hub := &readerHub{Hub: w.parts.Hub}
	w.parts.Hub = hub
	started, _ := w.start("channel-1", "a", viewer)
	for _, window := range []time.Duration{45 * time.Second, 10 * time.Second, 0} {
		if _, err := w.parts.SessionStore.Touch(t.Context(), started.ID, time.Time{}, func(s *livetv.Session) { s.Direct, s.Timeshift = true, window }); err != nil {
			t.Fatal(err)
		}
		w.parts.Delivery.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, livetv.StreamPath(started.MasterPath).Reveal(), nil))
	}
	if want := []time.Duration{45 * time.Second, 20 * time.Second, 20 * time.Second}; !slices.Equal(hub.most, want) {
		t.Errorf("begins at most %v back, want %v", hub.most, want)
	}
}

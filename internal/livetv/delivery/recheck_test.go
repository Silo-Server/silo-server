package delivery_test

import (
	"errors"
	"testing"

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

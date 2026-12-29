package idgen

import (
	"errors"
	"testing"
	"time"
)

// After a host suspension the monotonic clock has not moved, but the wall
// clock has, and another process may have taken the machine ID.
func TestNextIDRefusesALeaseThatLapsedWhileSuspended(t *testing.T) {
	restoreActive(t)
	g, err := newGenerator(42)
	if err != nil {
		t.Fatal(err)
	}
	now := currentInstant()
	g.validUntil.Store(&instant{mono: now.mono + int64(time.Hour), wall: now.wall - 1})
	active.Store(g)
	if _, err := NextID(); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("NextID error = %v, want ErrLeaseExpired", err)
	}
}

func TestNextIDRefusesIDMintedAfterLeaseExpiry(t *testing.T) {
	g, err := newGenerator(42)
	if err != nil {
		t.Fatal(err)
	}
	deadline := currentInstant()
	g.validUntil.Store(&instant{mono: deadline.mono + int64(time.Hour), wall: deadline.wall + int64(time.Hour)})

	id, err := mintID(g, func() (int64, error) {
		g.validUntil.Store(&instant{})
		return 123, nil
	})
	if id != "" || !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("mintID after lease expiry = (%q, %v), want empty ID and ErrLeaseExpired", id, err)
	}
}

// restoreActive puts back the generator NextID used before the test.
func restoreActive(t *testing.T) {
	t.Helper()
	prev := active.Load()
	t.Cleanup(func() { active.Store(prev) })
}

package handlers

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestRecheckSocketAuthoritySkipsChecksTheLifetimeEnds: a socket's last
// recheck doesn't start when its lifetime ends before the check could finish.
// A check the deadline cuts short is counted as a PostgreSQL timeout, and a
// login-session socket's 5 minutes are exactly 20 of its 15-second checks
// (#5564). The socket still ends for its lifetime.
func TestRecheckSocketAuthoritySkipsChecksTheLifetimeEnds(t *testing.T) {
	const interval = 15 * time.Second
	for _, c := range []struct {
		name  string
		extra time.Duration
	}{
		{"the last tick at the deadline", 0},
		{"the last tick a second before it", time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(20*interval + c.extra)
				ctx, cancel := socketLifetime(t.Context(), deadline)
				defer cancel(nil)
				checks := 0
				recheckSocketAuthority(ctx, cancel, interval, func(checkCtx context.Context) error {
					checks++
					if left := time.Until(deadline); left < socketAuthorityCheckTimeout {
						t.Errorf("check %d started with %v of the lifetime left", checks, left)
					}
					return nil
				})
				<-ctx.Done()
				if checks != 19 {
					t.Errorf("checks = %d, want the 19 that end before the deadline", checks)
				}
				if cause := context.Cause(ctx); !errors.Is(cause, errSocketLifetimeEnded) {
					t.Errorf("socket ended with %v, want its lifetime", cause)
				}
			})
		})
	}
}

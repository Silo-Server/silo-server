package handlers

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"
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

// TestRecheckSocketAuthorityChecksLeaveTheRequestTrace: a socket's re-checks
// leave the upgrade request's trace, which otherwise gains a few database
// spans every interval for as long as the socket stays open (#6123). The
// check still ends with the socket.
func TestRecheckSocketAuthorityChecksLeaveTheRequestTrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		request := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    trace.TraceID{1},
			SpanID:     trace.SpanID{1},
			TraceFlags: trace.FlagsSampled,
		}))
		ctx, cancel := context.WithCancelCause(request)
		defer cancel(nil)
		errClosed := errors.New("socket closed")
		recheckSocketAuthority(ctx, cancel, time.Second, func(checkCtx context.Context) error {
			if sc := trace.SpanContextFromContext(checkCtx); sc.IsValid() {
				t.Errorf("check runs in the request's trace %s", sc.TraceID())
			}
			cancel(errClosed)
			if !errors.Is(context.Cause(checkCtx), errClosed) {
				t.Errorf("check context outlived the socket: cause %v", context.Cause(checkCtx))
			}
			return nil
		})
	})
}

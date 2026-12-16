package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Each cleanup step gets a fresh deadline of its own: the first one is not
// handed the context the HTTP drain used up, and a step that runs out of time
// does not shorten the next one's or stop it from running (#5094).
func TestShutdownCleanupStepsGetTheirOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		var ran []string
		var logged []error
		logErr := func(err error) { logged = append(logged, err) }
		live := func(name string) shutdownCleanupStep {
			return shutdownCleanupStep{logErr: logErr, run: func(ctx context.Context) error {
				ran = append(ran, name)
				deadline, ok := ctx.Deadline()
				if ctx.Err() != nil || !ok || !deadline.Equal(time.Now().Add(timeout)) {
					t.Errorf("%s got err=%v deadline=%v (set %v), want a live context due in %v",
						name, ctx.Err(), deadline, ok, timeout)
				}
				return nil
			}}
		}
		slow := shutdownCleanupStep{logErr: logErr, run: func(ctx context.Context) error {
			ran = append(ran, "slow")
			<-ctx.Done()
			return ctx.Err()
		}}

		runShutdownCleanupSteps(timeout, []shutdownCleanupStep{live("first"), slow, live("after")})

		if want := []string{"first", "slow", "after"}; !slices.Equal(ran, want) {
			t.Fatalf("ran %v, want %v", ran, want)
		}
		if len(logged) != 1 || !errors.Is(logged[0], context.DeadlineExceeded) {
			t.Fatalf("logged %v, want one deadline exceeded error from the slow step", logged)
		}
	})
}

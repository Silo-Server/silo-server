package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// fakeDrain is a node whose work ends when done is closed.
type fakeDrain struct {
	began chan struct{}
	done  chan struct{}
}

func newFakeDrain(timeout time.Duration) (*nodeDrain, *fakeDrain) {
	f := &fakeDrain{began: make(chan struct{}), done: make(chan struct{})}
	return &nodeDrain{
		timeout: timeout,
		begin:   func() { close(f.began) },
		wait: func(ctx context.Context) error {
			select {
			case <-f.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		activeJobs: func() int { return 1 },
	}, f
}

func runDrain(d *nodeDrain, sigCh chan os.Signal) <-chan struct{} {
	finished := make(chan struct{})
	go func() {
		d.run(sigCh)
		close(finished)
	}()
	return finished
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNodeDrainRunsUntilTheWorkEnds(t *testing.T) {
	d, node := newFakeDrain(time.Hour)
	finished := runDrain(d, make(chan os.Signal, 1))
	waitClosed(t, node.began, "the drain to begin")
	select {
	case <-finished:
		t.Fatal("drain returned with work left")
	default:
	}
	close(node.done)
	waitClosed(t, finished, "the drain to return once the work ended")
}

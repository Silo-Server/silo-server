package scanbench

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

// turnFile lets a run share a machine with other benchmarks without keeping
// them out while it only waits. Before each scan it creates path+".want" and
// waits until the program that owns the lock answers with path+".go". After
// the scan it removes ".want" and waits for ".go" to disappear.
type turnFile string

const turnPoll = 100 * time.Millisecond

func (t turnFile) take(ctx context.Context) error {
	if t == "" {
		return nil
	}
	if err := os.WriteFile(string(t)+".want", nil, 0o600); err != nil {
		return err
	}
	return t.waitFor(ctx, true)
}

// drop takes back a request that give has not ended, so that a run that stops
// early doesn't hold up the others.
func (t turnFile) drop() {
	if t != "" {
		_ = os.Remove(string(t) + ".want")
	}
}

func (t turnFile) give(ctx context.Context) error {
	if t == "" {
		return nil
	}
	if err := os.Remove(string(t) + ".want"); err != nil {
		return err
	}
	return t.waitFor(ctx, false)
}

func (t turnFile) waitFor(ctx context.Context, granted bool) error {
	for {
		_, err := os.Stat(string(t) + ".go")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if (err == nil) == granted {
			return nil
		}
		if err := sleepContext(ctx, turnPoll); err != nil {
			return err
		}
	}
}

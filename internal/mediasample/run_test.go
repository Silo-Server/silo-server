package mediasample

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

// fakeExec answers a run without starting a process.
func fakeExec(fn func(ctx context.Context, args []string, stdout, stderr io.Writer) error) ExecFunc {
	return func(ctx context.Context, _ string, args []string, _ io.Reader, stdout, stderr io.Writer) error {
		return fn(ctx, args, stdout, stderr)
	}
}

// blockUntilDone models an ffmpeg killed when its context ends.
func blockUntilDone(ctx context.Context, _ []string, _, _ io.Writer) error {
	<-ctx.Done()
	return errors.New("signal: killed")
}

func TestRunStopsWhenTheCallerCancels(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	runner := Runner{Workload: processmetrics.Analysis, Exec: fakeExec(func(ctx context.Context, args []string, stdout, stderr io.Writer) error {
		calls.Add(1)
		cancel()
		return blockUntilDone(ctx, args, stdout, stderr)
	})}
	req := validRequest()
	req.Attempts = []Attempt{{}, {}}

	_, err := runner.Run(ctx, req)
	var sampleErr *Error
	if !errors.As(err, &sampleErr) || sampleErr.Reason != ReasonCanceled {
		t.Fatalf("error %v, want canceled", err)
	}
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("error %v after %d calls, want context.Canceled after one", err, calls.Load())
	}
}

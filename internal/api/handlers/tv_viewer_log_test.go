package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// A read the client gave up on is not a server failure: it is logged at
// debug. A read that failed on its own is an error, also when the client
// left as well, when the server's own deadline ran out, and when something
// inside the server canceled it while the request still stood.
func TestATVReadTheClientCanceledIsNotAnError(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	gone, leave := context.WithCancel(context.Background())
	leave()
	expired, stop := context.WithTimeout(context.Background(), 0)
	defer stop()
	<-expired.Done()
	for _, c := range []struct {
		name  string
		ctx   context.Context //nolint:containedctx // each case is a request's context.
		err   error
		level string
	}{
		{"the client left", gone, fmt.Errorf("list programs: %w", context.Canceled), "level=DEBUG"},
		{"a failure as the client left", gone, errors.New("database unavailable"), "level=ERROR"},
		{"the server's deadline", expired, fmt.Errorf("list programs: %w", context.DeadlineExceeded), "level=ERROR"},
		{"canceled inside the server", context.Background(), fmt.Errorf("list programs: %w", context.Canceled), "level=ERROR"},
		{"a failure", context.Background(), errors.New("database unavailable"), "level=ERROR"},
	} {
		logs.Reset()
		_ = tvReadError(c.ctx, "on now", c.err)
		if got := logs.String(); !strings.Contains(got, c.level) {
			t.Errorf("%s logged %q; want %s", c.name, got, c.level)
		}
	}
}

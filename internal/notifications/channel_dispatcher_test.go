package notifications

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
)

// A retry sweep claims as soon as its queue signals a due attempt, long before
// its own fallback.
func TestRetrySweepClaimsOnItsSignal(t *testing.T) {
	due, claimed := make(chan struct{}, 1), make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go runRetrySweep(ctx, workpoll.Signal{C: due, Interval: time.Hour}, "test", slog.Default(),
		func(context.Context) bool { return true },
		func(context.Context, int) ([]DeliveryAttempt, error) { claimed <- struct{}{}; return nil, nil },
		1, func(context.Context, DeliveryAttempt) {})
	due <- struct{}{}
	select {
	case <-claimed:
	case <-time.After(30 * time.Second):
		t.Fatal("the sweep ignored its signal")
	}
}

package webhooksync

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A delivery gives up on an item another one never lets go of, on its own node
// or another, changes no watch state, and applies when it is sent again after
// the lock is free.
func TestWebhookDeliveryGivesUpOnHeldItemDB(t *testing.T) {
	f := newOrderFixture(t, 2)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	tries := &lockTries{tried: make(chan struct{})}
	svc := f.node(t, orderPool(t, 4, tries), nil)
	locks := svc.repo.itemLocks
	limit := locks.limit
	for i, holder := range []*Service{f.node(t, f.pool, nil), svc} {
		_, unlock, err := holder.repo.LockItemState(t.Context(), f.connectionID, "external-user", f.item(i))
		if err != nil {
			t.Fatal(err)
		}
		// The limit runs out once the lock has been tried and found held.
		locks.limit = func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			go func() { <-tries.tried; cancel() }()
			return ctx, cancel
		}
		if result, err := f.deliver(t.Context(), svc, f.mark(i, at, true)); !errors.Is(err, errItemLockBusy) || result.Outcome != OutcomeError {
			t.Errorf("delivery for held item %d: result %+v, err %v; want errItemLockBusy", i, result, err)
		}
		locks.limit = limit
		unlock()
		if result, err := f.deliver(t.Context(), svc, f.mark(i, at, true)); err != nil || result.Outcome != OutcomeApplied {
			t.Errorf("delivery for item %d after the lock was released: result %+v, err %v; want applied", i, result, err)
		}
		f.requireState(t, i, "watched", at)
	}
}

// A delivery that lost its lock session cannot save an older event over a
// newer one.
func TestItemStateKeepsNewerEventDB(t *testing.T) {
	f := newOrderFixture(t, 1)
	repo := f.node(t, f.pool, nil).repo
	newer := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{newer, newer.Add(-time.Minute)} {
		if err := repo.UpsertItemState(t.Context(), ItemState{ConnectionID: f.connectionID, ExternalUserID: "external-user", ExternalItemID: f.item(0), LastEventAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	f.requireState(t, 0, "none", newer)
}

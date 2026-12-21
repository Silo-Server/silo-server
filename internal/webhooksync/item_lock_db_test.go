package webhooksync

import (
	"errors"
	"testing"
	"time"
)

// A delivery gives up on an item another one never lets go of, changes
// no watch state, and applies when it is sent again after the lock is free.
func TestWebhookDeliveryGivesUpOnHeldItemDB(t *testing.T) {
	f := newOrderFixture(t, 2)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	holder := f.node(t, f.pool, nil)
	_, unlock, err := holder.repo.LockItemState(t.Context(), f.connectionID, "external-user", f.item(0))
	if err != nil {
		t.Fatal(err)
	}
	svc := f.node(t, orderPool(t, 4, nil), nil)
	svc.repo.itemLocks.wait = 500 * time.Millisecond

	if result, err := f.deliver(t.Context(), svc, f.mark(0, at, true)); !errors.Is(err, errItemLockBusy) || result.Outcome != OutcomeError {
		t.Errorf("delivery for a held item: result %+v, err %v; want errItemLockBusy", result, err)
	}
	if result, err := f.deliver(t.Context(), svc, f.mark(1, at, true)); err != nil || result.Outcome != OutcomeApplied {
		t.Errorf("delivery for another item: result %+v, err %v; want applied", result, err)
	}
	unlock()
	if result, err := f.deliver(t.Context(), svc, f.mark(0, at, true)); err != nil || result.Outcome != OutcomeApplied {
		t.Errorf("delivery after the lock was released: result %+v, err %v; want applied", result, err)
	}
	f.requireState(t, 0, "watched", at)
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

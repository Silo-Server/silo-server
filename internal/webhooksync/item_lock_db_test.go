package webhooksync

import (
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A delivery gives up on an item another one never lets go of, on its own node
// or another, changes no watch state, and applies when it is sent again after
// the lock is free.
func TestWebhookDeliveryGivesUpOnHeldItemDB(t *testing.T) {
	f := newOrderFixture(t, 2)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	for i, sameNode := range []bool{false, true} {
		// Eight connections leave the node a second slot, so a delivery tries
		// the lock its own node holds instead of queueing for a slot.
		tries := &lockTries{tried: make(chan struct{})}
		svc := f.node(t, orderPool(t, 8, tries), nil)
		locks := svc.repo.itemLocks
		limit := locks.limit
		holder := svc
		if !sameNode {
			holder = f.node(t, f.pool, nil)
		}
		_, unlock, err := holder.repo.LockItemState(t.Context(), f.connectionID, "external-user", f.item(i))
		if err != nil {
			t.Fatal(err)
		}
		// The limit runs out once the delivery has tried the lock and found it
		// held. The holder's own try, on the same node, does not count.
		*tries = lockTries{tried: make(chan struct{})}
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

// A new playback lets the next completion count as another watch, but only a
// start newer than the saved completion does: one that arrived before it and is
// handled after it belongs to the playback that completed.
func TestPlaybackStartReopensOnlyOlderCompletionDB(t *testing.T) {
	f := newOrderFixture(t, 2)
	for _, sql := range []string{
		`UPDATE webhook_sync_connections SET provider = 'plex' WHERE id = $1`,
		`UPDATE webhook_sync_profile_mappings SET external_user_id = '5' WHERE connection_id = $1`,
	} {
		if _, err := f.pool.Exec(t.Context(), sql, f.connectionID); err != nil {
			t.Fatal(err)
		}
	}
	svc := f.node(t, f.pool, nil)
	for i, tc := range []struct {
		name          string
		completed     time.Duration // relative to the start
		wantCompleted bool
	}{
		{"completed before the start", -time.Hour, false},
		{"completed after the start", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := ItemState{ConnectionID: f.connectionID, ExternalUserID: "5", ExternalItemID: f.item(i), LastEventAt: time.Now().Add(tc.completed), LastCompleted: true}
			if err := svc.repo.UpsertItemState(t.Context(), state); err != nil {
				t.Fatal(err)
			}
			var body strings.Builder
			form := multipart.NewWriter(&body)
			if err := form.WriteField("payload", fmt.Sprintf(`{"event":"media.play","Account":{"id":5},"Metadata":{"ratingKey":%q,"type":"movie"}}`, f.item(i))); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body.String()))
			req.Header.Set("Content-Type", form.FormDataContentType())
			if _, err := svc.ProcessWebhookBounded(t.Context(), f.suffix, req, 0); err != nil {
				t.Fatal(err)
			}
			got, err := svc.repo.getItemState(t.Context(), f.connectionID, "5", f.item(i))
			if err != nil {
				t.Fatal(err)
			}
			if got.LastCompleted != tc.wantCompleted {
				t.Errorf("completion still saved = %t, want %t", got.LastCompleted, tc.wantCompleted)
			}
		})
	}
}

package pgstore

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestPostgresProgressRewatchGuards(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	th := userstore.ProgressThresholds{WatchedPct: 90, MinResumePct: 5}
	newProfile := func(t *testing.T) userstore.UserStore {
		t.Helper()
		store := newStore(pool, seedTestUser(t, pool, "rewatch-guards"))
		if err := store.CreateProfile(ctx, userstore.Profile{ID: "p", Name: "Viewer"}); err != nil {
			t.Fatal(err)
		}
		return store
	}
	progress := func(t *testing.T, store userstore.UserStore, itemID string) *userstore.WatchProgress {
		t.Helper()
		wp, err := store.GetProgress(ctx, "p", itemID)
		if err != nil || wp == nil {
			t.Fatalf("GetProgress(%s) = %v, %v, want a row", itemID, wp, err)
		}
		return wp
	}
	continueWatching := func(t *testing.T, store userstore.UserStore) []string {
		t.Helper()
		entries, err := store.ListProgress(ctx, "p", "in_progress", 50, 0)
		if err != nil {
			t.Fatalf("ListProgress: %v", err)
		}
		ids := make([]string, 0, len(entries))
		for _, entry := range entries {
			ids = append(ids, entry.MediaItemID)
		}
		return ids
	}

	t.Run("zero position heartbeat does not disturb watched item", func(t *testing.T) {
		store := newProfile(t)
		if err := store.MarkWatched(ctx, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		// Opening a watched item and backing out reports position 0.
		if err := store.UpdateProgress(ctx, "p", "m", 0, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(zero): %v", err)
		}
		wp := progress(t, store, "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
		if ids := continueWatching(t, store); len(ids) != 0 {
			t.Fatalf("in_progress = %v, want empty", ids)
		}
	})

	t.Run("below min-resume heartbeat is discarded", func(t *testing.T) {
		store := newProfile(t)
		if err := store.MarkWatched(ctx, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		// 100/7200 = 1.4% < 5% floor: no write, no resume entry.
		if err := store.UpdateProgress(ctx, "p", "m", 100, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(below floor): %v", err)
		}
		wp := progress(t, store, "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("mark watched cancels rewatch resume point", func(t *testing.T) {
		store := newProfile(t)
		if err := store.MarkWatched(ctx, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		if err := store.UpdateProgress(ctx, "p", "m", 900, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(rewatch): %v", err)
		}
		if err := store.MarkWatched(ctx, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched(again): %v", err)
		}
		wp := progress(t, store, "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("mark progress batch clears stale resume points", func(t *testing.T) {
		store := newProfile(t)
		// In-progress row at 40%, then series-level mark played.
		if err := store.UpdateProgress(ctx, "p", "ep", 2880, 7200, th); err != nil {
			t.Fatalf("UpdateProgress: %v", err)
		}
		if err := store.MarkProgressBatch(ctx, "p", []string{"ep"}, time.Time{}); err != nil {
			t.Fatalf("MarkProgressBatch: %v", err)
		}
		wp := progress(t, store, "ep")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
		if ids := continueWatching(t, store); len(ids) != 0 {
			t.Fatalf("in_progress = %v, want empty", ids)
		}
	})

	t.Run("set progress if newer keeps the watched latch", func(t *testing.T) {
		store := newProfile(t)
		if err := store.MarkWatched(ctx, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		wrote, err := store.SetProgressIfNewer(ctx, "p", "m", 1800, 7200, false, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("SetProgressIfNewer: %v", err)
		}
		if !wrote {
			t.Fatalf("SetProgressIfNewer wrote = false, want true")
		}
		wp := progress(t, store, "m")
		if !wp.Completed || wp.PositionSeconds != 1800 {
			t.Fatalf("got completed=%v pos=%v, want true/1800 (latch + resume point)", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("stale mark batch does not zero a newer rewatch", func(t *testing.T) {
		store := newProfile(t)
		if err := store.MarkWatched(ctx, "p", "ep", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		if err := store.UpdateProgress(ctx, "p", "ep", 900, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(rewatch): %v", err)
		}
		// A delayed batch mark carrying an old timestamp must not clobber the
		// live rewatch resume point.
		if err := store.MarkProgressBatch(ctx, "p", []string{"ep"}, time.Now().UTC().Add(-time.Hour)); err != nil {
			t.Fatalf("MarkProgressBatch(stale): %v", err)
		}
		wp := progress(t, store, "ep")
		if !wp.Completed || wp.PositionSeconds != 900 {
			t.Fatalf("got completed=%v pos=%v, want true/900 (stale batch ignored)", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("set progress at completed normalizes position to zero", func(t *testing.T) {
		store := newProfile(t)
		// Import path (trakt/jellyfin) reporting a completed watch with a
		// raw end-of-file position.
		if err := store.SetProgressAt(ctx, "p", "m", 7200, 7200, true, time.Time{}); err != nil {
			t.Fatalf("SetProgressAt: %v", err)
		}
		wp := progress(t, store, "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})
}

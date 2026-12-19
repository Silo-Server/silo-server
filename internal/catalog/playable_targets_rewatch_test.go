package catalog

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestResolveGeneralPlayableTargetRewatchSQLite(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	udb, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatalf("open sqlite userdb: %v", err)
	}
	t.Cleanup(func() { _ = udb.Close() })

	db := udb.DB
	store := userdb.NewSQLiteUserStore(db)
	profileID := "p-main"
	sp1, ep1, ep2, ep3 := "ep-s00e01", "ep-s01e01", "ep-s01e02", "ep-s01e03"
	candidates := []string{ep1, ep2, ep3, sp1}
	s0, s1 := 0, 1
	seasons := map[string]*int{sp1: &s0, ep1: &s1, ep2: &s1, ep3: &s1}

	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	completeAt := func(id string, source userstore.WatchHistorySource, at time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			VALUES (?, ?, 0, 1800, 1, ?)
			ON CONFLICT(profile_id, media_item_id) DO UPDATE SET position_seconds = 0, completed = 1, updated_at = excluded.updated_at`,
			profileID, id, at.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("seed progress %s: %v", id, err)
		}
		if err := store.AddHistory(ctx, userstore.WatchHistoryEntry{
			ProfileID:       profileID,
			MediaItemID:     id,
			WatchedAt:       at.UTC().Format(time.RFC3339Nano),
			DurationSeconds: 1800,
			Completed:       true,
			Source:          source,
		}); err != nil {
			t.Fatalf("seed history %s: %v", id, err)
		}
	}

	// Complete all regular episodes; leave special S00E01 unwatched.
	completeAt(ep1, userstore.WatchHistorySourcePlayback, base)
	completeAt(ep2, userstore.WatchHistorySourcePlayback, base.Add(time.Hour))
	completeAt(ep3, userstore.WatchHistorySourcePlayback, base.Add(2*time.Hour))

	resolve := func(enableRewatching bool) string {
		t.Helper()
		progress, err := store.ListProgressByMediaItems(ctx, profileID, candidates)
		if err != nil {
			t.Fatalf("list progress: %v", err)
		}
		got, err := resolveGeneralPlayableTarget(ctx, store, profileID, candidates, seasons, progress, enableRewatching)
		if err != nil {
			t.Fatalf("resolveGeneralPlayableTarget: %v", err)
		}
		return got
	}

	// Before any rewatch: falls back to unwatched special S00E01.
	if got := resolve(true); got != sp1 {
		t.Fatalf("before rewatch: got %q, want unwatched special %q", got, sp1)
	}

	// Genuine playback rewatch of E1: EnableRewatching=false stays sp1, true advances to E2.
	rewatchAt := base.Add(24 * time.Hour)
	completeAt(ep1, userstore.WatchHistorySourcePlayback, rewatchAt)
	if got := resolve(false); got != sp1 {
		t.Fatalf("EnableRewatching=false: got %q, want %q", got, sp1)
	}
	if got := resolve(true); got != ep2 {
		t.Fatalf("EnableRewatching=true after E1 rewatch: got %q, want %q", got, ep2)
	}

	// ClearWatchedState on E1 followed by single manual mark must NOT trigger rewatch.
	if err := store.ClearWatchedState(ctx, profileID, []string{ep1}, rewatchAt.Add(time.Hour)); err != nil {
		t.Fatalf("clear watched state: %v", err)
	}
	completeAt(ep1, userstore.WatchHistorySourceManual, rewatchAt.Add(2*time.Hour))
	if got := resolve(true); got != sp1 {
		t.Fatalf("after unmark + manual mark: got %q, want %q", got, sp1)
	}
}

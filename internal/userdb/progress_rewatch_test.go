package userdb

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func rewatchGetProgress(t *testing.T, db *sql.DB, profileID, itemID string) *WatchProgress {
	t.Helper()
	wp, err := GetProgress(db, profileID, itemID)
	if err != nil {
		t.Fatalf("GetProgress: %v", err)
	}
	if wp == nil {
		t.Fatalf("GetProgress(%s) = nil, want row", itemID)
	}
	return wp
}

func rewatchInProgressIDs(t *testing.T, db *sql.DB, profileID string) []string {
	t.Helper()
	entries, err := ListProgress(db, profileID, "in_progress", 50, 0)
	if err != nil {
		t.Fatalf("ListProgress: %v", err)
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.MediaItemID)
	}
	return ids
}

func TestProgressRewatchGuards(t *testing.T) {
	th := userstore.ProgressThresholds{WatchedPct: 90, MinResumePct: 5}

	t.Run("zero position heartbeat does not disturb watched item", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		// Opening a watched item and backing out reports position 0.
		if err := UpdateProgress(db, "p", "m", 0, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(zero): %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
		if ids := rewatchInProgressIDs(t, db, "p"); len(ids) != 0 {
			t.Fatalf("in_progress = %v, want empty", ids)
		}
	})

	t.Run("below min-resume heartbeat is discarded", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		// 100/7200 = 1.4% < 5% floor: no write, no resume entry.
		if err := UpdateProgress(db, "p", "m", 100, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(below floor): %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("mark watched cancels rewatch resume point", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		if err := UpdateProgress(db, "p", "m", 900, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(rewatch): %v", err)
		}
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched(again): %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("mark progress batch clears stale resume points", func(t *testing.T) {
		db := newSchemaDB(t)
		// In-progress row at 40%, then series-level mark played.
		if err := UpdateProgress(db, "p", "ep", 2880, 7200, th); err != nil {
			t.Fatalf("UpdateProgress: %v", err)
		}
		if err := MarkProgressBatch(db, "p", []string{"ep"}, time.Time{}); err != nil {
			t.Fatalf("MarkProgressBatch: %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "ep")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
		if ids := rewatchInProgressIDs(t, db, "p"); len(ids) != 0 {
			t.Fatalf("in_progress = %v, want empty", ids)
		}
	})

	t.Run("playback stop mid-rewatch keeps the watched latch", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		// RecordPlaybackStop persists the final position via SetProgress with
		// completed=false (below the watched threshold). The latch must hold.
		if err := SetProgress(db, "p", "m", 2880, 7200, th); err != nil {
			t.Fatalf("SetProgress: %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 2880 {
			t.Fatalf("got completed=%v pos=%v, want true/2880 (latch + resume point)", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("set progress if newer keeps the watched latch", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "m", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		wrote, err := SetProgressIfNewer(db, "p", "m", 1800, 7200, false, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("SetProgressIfNewer: %v", err)
		}
		if !wrote {
			t.Fatalf("SetProgressIfNewer wrote = false, want true")
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 1800 {
			t.Fatalf("got completed=%v pos=%v, want true/1800 (latch + resume point)", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("stale mark batch does not zero a newer rewatch", func(t *testing.T) {
		db := newSchemaDB(t)
		if err := MarkWatched(db, "p", "ep", 7200); err != nil {
			t.Fatalf("MarkWatched: %v", err)
		}
		if err := UpdateProgress(db, "p", "ep", 900, 7200, th); err != nil {
			t.Fatalf("UpdateProgress(rewatch): %v", err)
		}
		// A delayed batch mark carrying an old timestamp must not clobber the
		// live rewatch resume point.
		if err := MarkProgressBatch(db, "p", []string{"ep"}, time.Now().UTC().Add(-time.Hour)); err != nil {
			t.Fatalf("MarkProgressBatch(stale): %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "ep")
		if !wp.Completed || wp.PositionSeconds != 900 {
			t.Fatalf("got completed=%v pos=%v, want true/900 (stale batch ignored)", wp.Completed, wp.PositionSeconds)
		}
	})

	t.Run("set progress at completed normalizes position to zero", func(t *testing.T) {
		db := newSchemaDB(t)
		// Import path (trakt/jellyfin) reporting a completed watch with a
		// raw end-of-file position.
		if err := SetProgressAt(db, "p", "m", 7200, 7200, true, time.Time{}); err != nil {
			t.Fatalf("SetProgressAt: %v", err)
		}
		wp := rewatchGetProgress(t, db, "p", "m")
		if !wp.Completed || wp.PositionSeconds != 0 {
			t.Fatalf("got completed=%v pos=%v, want true/0", wp.Completed, wp.PositionSeconds)
		}
	})
}

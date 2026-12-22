package userdb

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestSQLiteApplyWatchedBatch(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := InitSchema(db); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	store := NewSQLiteUserStore(db)
	ctx := context.Background()
	profileID := "profile-1"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Test"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := store.MarkWatchedBatch(ctx, profileID,
		[]userstore.MarkWatchedTarget{{MediaItemID: "movie-old", DurationSeconds: 3000}},
		[]userstore.WatchHistoryEntry{{ID: "h-old", ProfileID: profileID, MediaItemID: "movie-old", WatchedAt: t0.Format(time.RFC3339), DurationSeconds: 3000, Completed: true, Source: userstore.WatchHistorySourceManual}},
	); err != nil {
		t.Fatalf("seed movie-old: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	applied, err := store.ApplyWatchedBatch(ctx, profileID,
		[]userstore.MarkWatchedTarget{{MediaItemID: "movie-new", DurationSeconds: 4200, RecordRewatch: true}},
		[]userstore.WatchHistoryEntry{{ID: "h-new", ProfileID: profileID, MediaItemID: "movie-new", WatchedAt: now.Format(time.RFC3339), DurationSeconds: 4200, Completed: true, Source: userstore.WatchHistorySourceManual}},
		userstore.UnwatchIDs("movie-old"),
		now,
	)
	if err != nil {
		t.Fatalf("ApplyWatchedBatch: %v", err)
	}
	if len(applied.Entries) != 1 || applied.Entries[0].MediaItemID != "movie-new" {
		t.Fatalf("written = %+v, want [movie-new]", applied.Entries)
	}
	pNew, err := store.GetProgress(ctx, profileID, "movie-new")
	if err != nil || pNew == nil || !pNew.Completed {
		t.Fatalf("movie-new progress = %+v, err=%v", pNew, err)
	}
	pOld, err := store.GetProgress(ctx, profileID, "movie-old")
	if err != nil || pOld != nil {
		t.Fatalf("movie-old progress = %+v, err=%v; want nil", pOld, err)
	}
}

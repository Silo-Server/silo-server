package userdb

import (
	"testing"
	"time"
)

func TestMigrateWatchlistEntryVersion(t *testing.T) {
	db := newSingleConnSchemaDB(t)
	if _, err := db.Exec(`DROP TABLE watchlist;
 CREATE TABLE watchlist(profile_id TEXT, media_item_id TEXT, added_at TEXT, sort_index INTEGER, PRIMARY KEY(profile_id,media_item_id));
 INSERT INTO watchlist VALUES ('p','m','2026-01-01T00:00:00Z',7);
 PRAGMA user_version=38;`); err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := NewSQLiteUserStore(db)
	old, err := store.GetWatchlistEntry(ctx, "p", "m")
	if err != nil || old == nil || old.Version == "" || old.AddedAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("upgraded entry = %+v, %v", old, err)
	}
	if removed, err := store.RemoveObservedWatchlistEntry(ctx, "p", "m", old.Version); err != nil || !removed {
		t.Fatalf("remove legacy = %v, %v", removed, err)
	}
	if _, err := store.AddToWatchlistAt(ctx, "p", "m", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveObservedWatchlistEntry(ctx, "p", "m", old.Version); err != nil || removed {
		t.Fatalf("stale legacy remove = %v, %v", removed, err)
	}
}

package userdb

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestSQLiteUpdateNotInterestedBatch(t *testing.T) {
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
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "One"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	added, removed, err := store.UpdateNotInterestedBatch(ctx, "p1", []string{"m-1", "m-2"}, []string{"m-missing"}, now)
	if err != nil {
		t.Fatalf("UpdateNotInterestedBatch 1: %v", err)
	}
	if len(added) != 2 || len(removed) != 0 {
		t.Fatalf("added=%v removed=%v", added, removed)
	}

	added, removed, err = store.UpdateNotInterestedBatch(ctx, "p1", []string{"m-2", "m-3"}, []string{"m-1"}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("UpdateNotInterestedBatch 2: %v", err)
	}
	if len(added) != 1 || added[0] != "m-3" || len(removed) != 1 || removed[0] != "m-1" {
		t.Fatalf("added=%v removed=%v", added, removed)
	}
}

package pgstore

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestPostgresDeleteProfileRemovesItsLiveHistory: a household member's live
// TV history goes with them, as their watch history does, and another
// member's stays.
func TestPostgresDeleteProfileRemovesItsLiveHistory(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "livehistory-profile")
	store := newStore(pool, userID)
	for _, id := range []string{"keep", "gone"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatalf("CreateProfile %s: %v", id, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO tv_live_history (session_id, user_id, profile_id, channel_id, started_at, ended_at, outcome)
			VALUES ($1, $2, $3, 'c', now(), now(), 'watched')`, "livehistory-profile-"+id, userID, id); err != nil {
			t.Fatalf("seed history: %v", err)
		}
	}
	if _, err := store.DeleteProfile(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := pool.Query(ctx, `SELECT profile_id FROM tv_live_history WHERE user_id = $1 ORDER BY 1`, userID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		left = append(left, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != "keep" {
		t.Errorf("live history left %v, want only the kept profile's", left)
	}
}

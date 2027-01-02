package tv

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestDeletingAProfileRemovesItsTVStateDB pins profile isolation in the store:
// a deleted profile's favorites, hidden collections and grants go with it,
// and another profile of the same account keeps its own. It runs inside the
// caller's transaction, where the grant replacement uses a savepoint.
func TestDeletingAProfileRemovesItsTVStateDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	repo := NewRepository(pool).WithTx(tx)

	var userID int
	if err := tx.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`,
		fmt.Sprintf("tv-profile-state-%d", time.Now().UnixNano())).Scan(&userID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	const leaving, staying = "tv-leaving", "tv-staying"
	for _, profileID := range []string{leaving, staying} {
		if _, err := tx.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, profileID, userID); err != nil {
			t.Fatalf("seed profile %s: %v", profileID, err)
		}
	}
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Cartoons", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	collection, err := repo.CreateCollection(ctx, Collection{Name: "Kids", DefaultVisible: true})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID}); err != nil {
		t.Fatalf("fill collection: %v", err)
	}
	for _, profileID := range []string{leaving, staying} {
		if err := repo.AddFavorite(ctx, userID, profileID, channel.ID); err != nil {
			t.Fatalf("favorite for %s: %v", profileID, err)
		}
		if err := repo.HideCollection(ctx, userID, profileID, collection.ID); err != nil {
			t.Fatalf("hide for %s: %v", profileID, err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tv_access_targets (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $4), ($1, $3, 'collection', $4)`,
		userID, leaving, staying, collection.ID); err != nil {
		t.Fatalf("add the collection: %v", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, userID, leaving); err != nil {
		t.Fatalf("delete profile: %v", err)
	}

	for _, table := range []string{"tv_profile_favorites", "tv_profile_hidden_collections", "tv_access_targets"} {
		var owners []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(profile_id ORDER BY profile_id), '{}') FROM `+table+` WHERE user_id = $1`,
			userID).Scan(&owners); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		if !slices.Equal(owners, []string{staying}) {
			t.Errorf("%s rows after the delete belong to %v, want only %s", table, owners, staying)
		}
	}
}

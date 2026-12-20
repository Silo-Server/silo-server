package notifications

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestInterestTrackingStoreUpdateWatchlistBatchForgetsPromotionsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("wl-promo-batch-%d", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM watchlist_title_promotions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_watchlist WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})

	provider := pgstore.NewPostgresProvider(pool)
	wrappedProvider := WrapUserStoreProvider(provider, &System{pool: pool})
	store, err := wrappedProvider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	const profileID = "p-promo"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Promo"}); err != nil {
		t.Fatal(err)
	}

	itemRemoved := prefix + "-removed"
	itemKept := prefix + "-kept"
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := store.AddToWatchlistAt(ctx, profileID, itemRemoved, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddToWatchlistAt(ctx, profileID, itemKept, now); err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{itemRemoved, itemKept} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO watchlist_title_promotions (user_id, profile_id, media_item_id, title_added_at)
			VALUES ($1, $2, $3, $4)`,
			userID, profileID, item, now,
		); err != nil {
			t.Fatal(err)
		}
	}

	updater, ok := store.(userstore.WatchlistBatchUpdater)
	if !ok {
		t.Fatal("wrapped store does not implement WatchlistBatchUpdater")
	}
	added, removed, err := updater.UpdateWatchlistBatch(ctx, profileID, []string{prefix + "-added"}, []string{itemRemoved}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("UpdateWatchlistBatch: %v", err)
	}
	if len(added) != 1 || len(removed) != 1 || removed[0] != itemRemoved {
		t.Fatalf("added=%v removed=%v", added, removed)
	}

	var removedPromoCount, keptPromoCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM watchlist_title_promotions WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`, userID, profileID, itemRemoved).Scan(&removedPromoCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM watchlist_title_promotions WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`, userID, profileID, itemKept).Scan(&keptPromoCount); err != nil {
		t.Fatal(err)
	}
	if removedPromoCount != 0 {
		t.Fatalf("expected promotion record for removed item to be forgotten, found %d", removedPromoCount)
	}
	if keptPromoCount != 1 {
		t.Fatalf("expected promotion record for kept item to remain, found %d", keptPromoCount)
	}
}

package notifications

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A removal a watch provider reported forgets the promotion too, or the
// watchlist arrival notice would tell the profile about a title it dropped.
func TestInterestTrackingStoreSyncedRemovalForgetsPromotionDB(t *testing.T) {
	ctx := t.Context()
	pool := schemaDB(t, "watchlist_synced_")
	if _, err := pool.Exec(ctx, `
		CREATE TABLE user_watchlist (LIKE public.user_watchlist INCLUDING ALL);
		CREATE TABLE watchlist_title_promotions (LIKE public.watchlist_title_promotions INCLUDING ALL);
		INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
			VALUES (1, 'p', 'removed', now()), (1, 'p', 'kept', now());
		INSERT INTO watchlist_title_promotions (user_id, profile_id, media_item_id, title_added_at)
			SELECT user_id, profile_id, media_item_id, added_at FROM user_watchlist;`); err != nil {
		t.Fatal(err)
	}
	store, err := WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &System{pool: pool}).ForUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveSyncedWatchlistEntry(ctx, "p", "removed", uuid.NewString()); err != nil || !removed {
		t.Fatalf("RemoveSyncedWatchlistEntry = (%v, %v), want (true, nil)", removed, err)
	}
	rows, err := pool.Query(ctx, `SELECT media_item_id FROM watchlist_title_promotions`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("remaining promotions = %v, want the untouched one, err=%v", got, err)
	}
}

package notifications

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestInterestTrackingStoreUpdateWatchlistBatchForgetsPromotionsDB(t *testing.T) {
	ctx := t.Context()
	pool := schemaDB(t, "watchlist_batch_")
	// Reject the first cleanup. The second time, simulate another promotion
	// at commit, before control returns to the notification wrapper.
	if _, err := pool.Exec(ctx, `
		CREATE TABLE user_watchlist (LIKE public.user_watchlist INCLUDING ALL);
		CREATE TABLE watchlist_title_promotions (LIKE public.watchlist_title_promotions INCLUDING ALL);
		INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
			VALUES (1, 'p', 'removed', now()), (1, 'p', 'again', now()), (1, 'p', 'kept', now());
		INSERT INTO watchlist_title_promotions (user_id, profile_id, media_item_id, title_added_at)
			SELECT user_id, profile_id, media_item_id, added_at FROM user_watchlist;
		CREATE FUNCTION reject_cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'cleanup failed'; END $$;
		CREATE TRIGGER reject_cleanup BEFORE DELETE ON watchlist_title_promotions
			FOR EACH ROW EXECUTE FUNCTION reject_cleanup();
		CREATE FUNCTION promote_again() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at, promotion_source)
				VALUES (1, 'p', 'again', now(), 'title:42:2');
			INSERT INTO watchlist_title_promotions (user_id, profile_id, media_item_id, title_added_at)
				VALUES (1, 'p', 'again', now()) ON CONFLICT DO NOTHING;
			RETURN NULL;
		END $$;
		CREATE CONSTRAINT TRIGGER promote_again AFTER DELETE ON user_watchlist
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (OLD.media_item_id = 'again')
			EXECUTE FUNCTION promote_again();`); err != nil {
		t.Fatal(err)
	}
	provider := WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &System{pool: pool})
	store, err := provider.ForUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	update := store.(userstore.WatchlistBatchUpdater)
	remove := []string{"removed", "again"}
	if _, _, err := update.UpdateWatchlistBatch(ctx, "p", []string{"added"}, remove, time.Now()); err == nil {
		t.Error("batch succeeded despite a failed promotion cleanup")
	}
	if _, err := pool.Exec(ctx, `DROP TRIGGER reject_cleanup ON watchlist_title_promotions`); err != nil {
		t.Fatal(err)
	}
	added, removed, err := update.UpdateWatchlistBatch(ctx, "p", []string{"added"}, remove, time.Now())
	slices.Sort(removed)
	if err != nil || !slices.Equal(added, []string{"added"}) || !slices.Equal(removed, []string{"again", "removed"}) {
		t.Errorf("retry after failed cleanup: added=%v removed=%v err=%v", added, removed, err)
	}
	rows, err := pool.Query(ctx, `SELECT media_item_id FROM watchlist_title_promotions ORDER BY media_item_id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || !slices.Equal(got, []string{"again", "kept"}) {
		t.Fatalf("remaining promotions = %v, want the new and untouched promotions, err=%v", got, err)
	}
}

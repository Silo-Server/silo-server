package pgstore

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestPostgresItemUserFlagsMatchesPerTableReads checks the one-statement read
// against the reads it replaces, including rows a history hide covers and
// plays recorded after it. Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresItemUserFlagsMatchesPerTableReads(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "item-user-flags")
	store := newStore(pool, userID)
	const profile = "p1"
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	hiddenBefore := base.Add(30 * time.Minute)
	afterHide := base.Add(45 * time.Minute)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mustAdd := func(_ bool, err error) { t.Helper(); must(err) }
	mustAdd(store.AddFavorite(ctx, profile, "fav"))
	mustAdd(store.AddFavorite(ctx, "p2", "other-profile"))
	mustAdd(store.AddToWatchlist(ctx, profile, "watch"))
	mustAdd(store.MarkNotInterested(ctx, profile, "skip"))
	for _, p := range []struct {
		id        string
		completed bool
		at        time.Time
	}{
		{"progress-done", true, base},
		{"progress-partial", false, base},
		{"progress-hidden", true, base},
		{"progress-after-hide", true, afterHide},
		{"not-played-id", true, base},
		{"episode-only", true, base},
	} {
		must(store.SetProgressAt(ctx, profile, p.id, 50, 100, p.completed, p.at))
	}
	for _, h := range []struct {
		id        string
		completed bool
		at        time.Time
	}{
		{"history-done", true, base},
		{"history-incomplete", false, base},
		{"history-hidden", true, base},
		{"history-after-hide", true, afterHide},
	} {
		must(store.AddHistory(ctx, userstore.WatchHistoryEntry{
			ProfileID: profile, MediaItemID: h.id, WatchedAt: h.at.Format(time.RFC3339), Completed: h.completed,
		}))
	}
	// Rows written before a hide stay stored, as after an import or a write
	// racing the hide; reads must skip them.
	_, err := pool.Exec(ctx, `
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
		SELECT $1, $2, unnest($3::text[]), $4`,
		userID, profile, []string{"progress-hidden", "progress-after-hide", "history-hidden", "history-after-hide"}, hiddenBefore)
	must(err)

	ids := []string{
		"fav", "watch", "skip", "other-profile", "progress-done", "progress-partial", "progress-hidden",
		"progress-after-hide", "not-played-id", "history-done", "history-incomplete", "history-hidden",
		"history-after-hide", "missing",
	}
	playedIDs := []string{
		"fav", "progress-done", "progress-partial", "progress-hidden", "progress-after-hide", "history-done",
		"history-incomplete", "history-hidden", "history-after-hide", "missing", "episode-only",
	}
	got, ok, err := store.ItemUserFlags(ctx, profile, ids, playedIDs)
	if err != nil || !ok {
		t.Fatalf("ItemUserFlags: ok=%v err=%v", ok, err)
	}

	favorites, err := store.ListFavoritesByMediaItems(ctx, profile, ids)
	must(err)
	watchlist, err := store.ListWatchlistByMediaItems(ctx, profile, ids)
	must(err)
	notInterested, err := store.ListNotInterestedByMediaItems(ctx, profile, ids)
	must(err)
	progress, err := userstore.ListProgressWithCompletedHistory(ctx, store, profile, playedIDs)
	must(err)
	want := map[string]userstore.ItemUserFlags{
		"fav":                 {Favorite: true},
		"watch":               {InWatchlist: true},
		"skip":                {NotInterested: true},
		"progress-done":       {Played: true},
		"progress-after-hide": {Played: true},
		"history-done":        {Played: true},
		"history-after-hide":  {Played: true},
		"episode-only":        {Played: true},
	}
	for _, id := range append(append([]string{}, ids...), "episode-only") {
		perTable := userstore.ItemUserFlags{
			Favorite:      favorites[id],
			InWatchlist:   watchlist[id],
			NotInterested: notInterested[id],
			Played:        progress[id].Completed,
		}
		if got[id] != perTable || got[id] != want[id] {
			t.Errorf("%s: got %+v, per-table reads %+v, want %+v", id, got[id], perTable, want[id])
		}
	}
}

// The played branch probes each played ID's progress row. Pin that probe to
// the primary key. Served from the completed-history cursor index, whose
// leading updated_at cannot seek the item, each probe reads through the
// profile's completed history. Statements are cached, so the generic plan is
// the one to check. Shared dev's and a large synthetic sandbox's generic
// plans chose the cursor index for this probe; this fixture does too while
// the filter implies the index predicate: with production's extended
// statistics, many small profiles make one profile look small, and VACUUM
// makes the index-only scan look as cheap as it is.
func TestItemUserFlagsPlayedProbeUsesPrimaryKeyDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection keeps the temporary tables below in scope.
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE user_favorites (user_id integer, profile_id text, media_item_id text, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watchlist (user_id integer, profile_id text, media_item_id text, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_not_interested (user_id integer, profile_id text, media_item_id text, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean NOT NULL, updated_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE INDEX user_watch_progress_completed_cursor ON user_watch_progress (user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
		CREATE STATISTICS (dependencies, ndistinct) ON user_id, profile_id FROM user_watch_progress;
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text,
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watch_history (user_id integer, profile_id text, media_item_id text, completed boolean NOT NULL, watched_at timestamptz);
		CREATE INDEX ON user_watch_history (user_id, profile_id, media_item_id, watched_at) WHERE completed;
		INSERT INTO user_watch_progress SELECT 1, 'heavy', 'episode-' || n, 0, TRUE, now() - n * interval '1 minute' FROM generate_series(1, 2000) n;
		INSERT INTO user_watch_progress SELECT u, 'light-' || u, 'episode-' || n, 0, TRUE, now() FROM generate_series(2, 81) u, generate_series(1, 100) n;
		ANALYZE user_history_hidden_items; ANALYZE user_watch_history;
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `VACUUM ANALYZE user_watch_progress`); err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	results, err := conn.Conn().PgConn().Exec(t.Context(), "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+itemUserFlagsSQL).ReadAll()
	if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
		t.Fatalf("explain generic plan: %d results, err %v", len(results), err)
	}
	raw := results[0].Rows[0][0]
	var documents []struct {
		Plan rollupPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("plan documents = %d, err %v", len(documents), err)
	}
	indexes, _ := documents[0].Plan.progressReads()
	if len(indexes) == 0 || slices.ContainsFunc(indexes, func(index string) bool { return index != "user_watch_progress_pkey" }) {
		t.Fatalf("played probe reads progress through %v; want only user_watch_progress_pkey\n%s", indexes, raw)
	}
}

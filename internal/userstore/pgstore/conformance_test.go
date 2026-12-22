package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// TestPostgresMarkWatchedBatch runs the batch mark-watched conformance test
// (series/season mark-watched) against the Postgres backend. The per-user
// SQLite backend runs the same suite in internal/userdb, which is what keeps
// the two transactional implementations from drifting. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestPostgresMarkWatchedBatch(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	storetest.RunMarkWatchedBatch(t, func(t *testing.T) userstore.UserStore {
		userID := seedTestUser(t, pool, "conf-markwatched")
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM user_watch_history WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM user_history_hidden_items WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM user_watch_progress WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		})
		return newStore(pool, userID)
	})
}

// TestPostgresProgressHints runs the version hints sync conformance test
// against the Postgres backend; the SQLite backend runs it in internal/userdb.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresProgressHints(t *testing.T) {
	pool := testPool(t)
	storetest.RunProgressHints(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-progresshints"))
	})
}

// TestPostgresUnmarkKeepsHistory runs the mark-unwatched conformance test
// against the Postgres backend; the SQLite backend runs it in internal/userdb.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresUnmarkKeepsHistory(t *testing.T) {
	pool := testPool(t)
	newUnmarkStore := func(t *testing.T) userstore.UserStore {
		userID := seedTestUser(t, pool, "conf-unmark")
		t.Cleanup(func() {
			ctx := context.Background()
			for _, table := range []string{"user_watch_history", "user_history_hidden_items", "user_watch_progress", "user_favorites", "user_profiles"} {
				_, _ = pool.Exec(ctx, `DELETE FROM `+table+` WHERE user_id = $1`, userID)
			}
		})
		return newStore(pool, userID)
	}
	storetest.RunUnmarkKeepsHistory(t, newUnmarkStore)
	storetest.RunPlayFinishedAfterUnmark(t, newUnmarkStore)
}

// TestPostgresImportedCompletionAfterSameSecondPartial runs the same-second
// import conformance test against the Postgres backend; the SQLite backend
// runs it in internal/userdb. Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresImportedCompletionAfterSameSecondPartial(t *testing.T) {
	pool := testPool(t)
	storetest.RunImportedCompletionAfterSameSecondPartial(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-same-second-import"))
	})
}

// TestPostgresAtomicJellycompatProgress runs the leaf UserData edit conformance
// test against the Postgres backend; the SQLite backend runs it in
// internal/userdb. A trigger scoped to this test's user rejects position 321.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresAtomicJellycompatProgress(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "conf-jellyprogress")
	function := fmt.Sprintf("fail_jellycompat_progress_%d", userID)
	if _, err := pool.Exec(ctx, `CREATE FUNCTION `+function+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced progress failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT OR UPDATE ON user_watch_progress FOR EACH ROW WHEN (NEW.user_id = %d AND NEW.position_seconds = 321) EXECUTE FUNCTION %s()`, function, userID, function)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DROP TRIGGER IF EXISTS `+function+` ON user_watch_progress`)
		_, _ = pool.Exec(ctx, `DROP FUNCTION IF EXISTS `+function+`()`)
		for _, table := range []string{"user_watch_history", "user_history_hidden_items", "user_watch_progress", "user_profiles"} {
			_, _ = pool.Exec(ctx, `DELETE FROM `+table+` WHERE user_id = $1`, userID)
		}
	})
	storetest.RunAtomicJellycompatProgress(t, newStore(pool, userID))
}

// TestPostgresJellycompatPlayedByDate runs the play-date listing conformance
// test against the Postgres backend; the SQLite backend runs it in
// internal/userdb. Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresJellycompatPlayedByDate(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "conf-playedbydate")
	t.Cleanup(func() {
		for _, table := range []string{"user_watch_history", "user_history_hidden_items", "user_watch_progress", "user_profiles"} {
			_, _ = pool.Exec(ctx, `DELETE FROM `+table+` WHERE user_id = $1`, userID)
		}
	})
	storetest.RunJellycompatPlayedByDate(t, newStore(pool, userID))
}

// TestPostgresPersonalListPage runs the keyset favorites/watchlist paging
// and membership-change conformance tests against the Postgres backend.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresPersonalListPage(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	newListStore := func(t *testing.T) userstore.UserStore {
		userID := seedTestUser(t, pool, "conf-listpage")
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM user_favorites WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM user_watchlist WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
			_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		})
		return newStore(pool, userID)
	}
	storetest.RunPersonalListPage(t, newListStore)
	storetest.RunPersonalListMembership(t, newListStore)
	storetest.RunNotInterested(t, newListStore)
}

// TestPostgresCompletedHistoryPage runs the completed-history keyset walk
// against the Postgres backend, whose key must keep watched_at's sub-second
// precision. Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresCompletedHistoryPage(t *testing.T) {
	pool := testPool(t)
	storetest.RunCompletedHistoryPage(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-completedpage"))
	})
}

// TestPostgresHistoryWitnessPrefersCompleted runs the same-second witness
// tie against the Postgres backend, which compares plays by whole second.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresHistoryWitnessPrefersCompleted(t *testing.T) {
	pool := testPool(t)
	storetest.RunHistoryWitnessPrefersCompleted(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-witnesscompleted"))
	})
}

// TestPostgresProgressPage runs the progress keyset, completed-since and
// unpaged item listings against the Postgres backend. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestPostgresProgressPage(t *testing.T) {
	pool := testPool(t)
	storetest.RunProgressPage(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-progresspage"))
	})
}

// TestPostgresDeleteProfileRemovesProfileState runs the profile-deletion
// conformance test against the Postgres backend. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestPostgresDeleteProfileRemovesProfileState(t *testing.T) {
	pool := testPool(t)
	storetest.RunDeleteProfileRemovesProfileState(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-profiledelete"))
	}, true)
}

// profileTablesClearedElsewhere are the user tables with a profile_id that
// profileCascadeTables leaves out, with the step that clears them.
var profileTablesClearedElsewhere = map[string]string{
	"user_personal_collections": "DeleteProfile's own delete, which returns the collection IDs for artwork cleanup",
	"user_devices":              "the profile handler's device-library purge (downloads.Repository.PurgeProfileDevices)",
	"user_downloads":            "the profile handler's device-library purge (downloads.Repository.PurgeProfileDevices)",
}

// Every user-store table (user_*) keyed by (user_id, profile_id) is cleared
// when a profile is deleted: by profileCascadeTables, by a foreign key to
// user_profiles that cascades, or by a step named in
// profileTablesClearedElsewhere. A new table fails this test until it is given
// one of the three. Tables other packages own (ebook reading data, downloads,
// notifications and the like) are purged by those packages' own steps.
func TestPostgresDeleteProfileCoversEveryProfileTable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	rows, err := pool.Query(ctx, `
		SELECT c.table_name
		FROM   information_schema.columns c
		JOIN   information_schema.tables t USING (table_schema, table_name)
		WHERE  c.table_schema = 'public' AND t.table_type = 'BASE TABLE'
		  AND  c.table_name LIKE 'user\_%' AND c.column_name = 'profile_id'
		  AND  EXISTS (SELECT 1 FROM information_schema.columns u
		               WHERE u.table_schema = 'public' AND u.table_name = c.table_name AND u.column_name = 'user_id')
		  AND  NOT EXISTS (
		         SELECT 1 FROM pg_constraint fk
		         WHERE fk.contype = 'f' AND fk.confdeltype = 'c'
		           AND fk.conrelid = format('public.%I', c.table_name)::regclass
		           AND fk.confrelid = 'public.user_profiles'::regclass)
		ORDER  BY 1`)
	if err != nil {
		t.Fatalf("list profile tables: %v", err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("list profile tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatal("found no profile tables; the schema query is wrong")
	}
	for _, table := range tables {
		if slices.Contains(profileCascadeTables, table) {
			continue
		}
		if _, ok := profileTablesClearedElsewhere[table]; ok {
			continue
		}
		t.Errorf("%s has a profile_id but nothing removes its rows when the profile is deleted: add it to profileCascadeTables, or to profileTablesClearedElsewhere with the step that does", table)
	}
}

// Profiles saving section overrides for one scope at the same time each keep
// their own: every writer reads, merges and writes the whole value under one
// lock, so no write is lost.
func TestPostgresConcurrentSectionOverrideSaves(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "conf-overrides")
	store := newStore(pool, userID)

	const profiles = 8
	var wg sync.WaitGroup
	errs := make(chan error, profiles)
	for i := range profiles {
		wg.Go(func() {
			errs <- store.SaveSectionOverrides(ctx, fmt.Sprintf("p%d", i), "home", "", nil, []userstore.SectionOverride{{SectionID: "default-recently-added", Hidden: true}})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("SaveSectionOverrides: %v", err)
		}
	}
	for i := range profiles {
		got, err := store.ListSectionOverrides(ctx, fmt.Sprintf("p%d", i), "home", "")
		if err != nil || len(got) != 1 {
			t.Fatalf("profile p%d overrides = %d, %v; want its own one", i, len(got), err)
		}
	}

	// One profile saving two disjoint lists at once keeps both rows: each
	// save merges against what the other stored, under the same lock, not
	// against a read taken before it.
	var pair sync.WaitGroup
	pairErrs := make(chan error, 2)
	for _, id := range []string{"x", "y"} {
		pair.Go(func() {
			pairErrs <- store.SaveSectionOverrides(ctx, "pair", "home", "", []string{id}, []userstore.SectionOverride{{ID: id, SectionID: id, Hidden: true}})
		})
	}
	pair.Wait()
	close(pairErrs)
	for err := range pairErrs {
		if err != nil {
			t.Fatalf("scoped SaveSectionOverrides: %v", err)
		}
	}
	got, err := store.ListSectionOverrides(ctx, "pair", "home", "")
	if err != nil {
		t.Fatalf("ListSectionOverrides pair: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, o := range got {
		ids = append(ids, o.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"x", "y"}) {
		t.Fatalf("pair overrides = %v, want [x y]: a concurrent scoped save dropped the other's row", ids)
	}
}

// TestPostgresScopedSectionOverrideSave runs the scoped section-override save
// conformance test against the Postgres backend; the SQLite backend runs it in
// internal/userdb. Skips unless SILO_TEST_DATABASE_URL is set.
func TestPostgresScopedSectionOverrideSave(t *testing.T) {
	pool := testPool(t)
	var userID int
	storetest.RunScopedSectionOverrideSave(t, func(t *testing.T) userstore.UserStore {
		userID = seedTestUser(t, pool, "conf-scoped-overrides")
		return newStore(pool, userID)
	}, func(t *testing.T, _, scope, libraryID string, ids []string, createdAt, updatedAt string) {
		t.Helper()
		ctx := t.Context()
		key := sectionOverridesKey(scope, libraryID)
		var value string
		if err := pool.QueryRow(ctx, `SELECT value FROM user_settings WHERE user_id = $1 AND key = $2`, userID, key).Scan(&value); err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		var rows []userstore.SectionOverride
		if err := json.Unmarshal([]byte(value), &rows); err != nil {
			t.Fatalf("decode %s: %v", key, err)
		}
		for i := range rows {
			if slices.Contains(ids, rows[i].ID) {
				rows[i].CreatedAt, rows[i].UpdatedAt = createdAt, updatedAt
			}
		}
		data, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE user_settings SET value = $3 WHERE user_id = $1 AND key = $2`, userID, key, string(data)); err != nil {
			t.Fatalf("backdate %s: %v", key, err)
		}
	})
}

// Two profiles with legacy visibility rows on each other's collections can
// be deleted at the same time: each delete locks every collection it touches,
// in id order, before advancing any revision, so neither waits on the other
// in a cycle.
func TestPostgresConcurrentProfileDeletesWithCrossVisibility(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	for round := range 20 {
		userID := seedTestUser(t, pool, fmt.Sprintf("conf-crossdelete-%d", round))
		store := newStore(pool, userID)
		profiles := []string{"keep", "a", "b"}
		for _, id := range profiles {
			if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
				t.Fatalf("CreateProfile %s: %v", id, err)
			}
		}
		collections := map[string]string{}
		for _, id := range []string{"a", "b"} {
			c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: id, Name: "Picks of " + id})
			if err != nil {
				t.Fatalf("CreateCollection %s: %v", id, err)
			}
			collections[id] = c.ID
		}
		// Legacy allow-list rows: each profile listed on the other's collection.
		for viewer, owner := range map[string]string{"a": "b", "b": "a"} {
			if _, err := pool.Exec(ctx, `INSERT INTO user_personal_collection_profiles (user_id, collection_id, profile_id) VALUES ($1, $2, $3)`,
				userID, collections[owner], viewer); err != nil {
				t.Fatalf("seed visibility: %v", err)
			}
		}

		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, id := range []string{"a", "b"} {
			wg.Go(func() { _, err := newStore(pool, userID).DeleteProfile(ctx, id); errs <- err })
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: concurrent DeleteProfile: %v", round, err)
			}
		}
	}
}

// Deleting a profile and deleting another profile's collection that lists it
// can run at the same time: both lock the collection row before its
// revision row.
func TestPostgresConcurrentProfileAndCollectionDeletes(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	for round := range 20 {
		userID := seedTestUser(t, pool, fmt.Sprintf("conf-mixeddelete-%d", round))
		store := newStore(pool, userID)
		for _, id := range []string{"owner", "listed"} {
			if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
				t.Fatalf("CreateProfile %s: %v", id, err)
			}
		}
		c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "owner", Name: "Owner's picks"})
		if err != nil {
			t.Fatalf("CreateCollection: %v", err)
		}
		if err := store.AddCollectionItem(ctx, c.ID, "movie:pick", 0); err != nil {
			t.Fatalf("AddCollectionItem: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO user_personal_collection_profiles (user_id, collection_id, profile_id) VALUES ($1, $2, 'listed')`,
			userID, c.ID); err != nil {
			t.Fatalf("seed visibility: %v", err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Go(func() { _, err := newStore(pool, userID).DeleteProfile(ctx, "listed"); errs <- err })
		wg.Go(func() { errs <- newStore(pool, userID).DeleteCollection(ctx, c.ID) })
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: concurrent delete: %v", round, err)
			}
		}
	}
}

// Deleting a profile while it reorders its own collections cannot deadlock:
// both lock the collections in id order. The reorder may find the
// collections gone, which is not a deadlock.
func TestPostgresConcurrentProfileDeleteAndCollectionReorder(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	for round := range 20 {
		userID := seedTestUser(t, pool, fmt.Sprintf("conf-reorderdelete-%d", round))
		store := newStore(pool, userID)
		for _, id := range []string{"keep", "gone"} {
			if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
				t.Fatalf("CreateProfile %s: %v", id, err)
			}
		}
		var ids []string
		for i := range 6 {
			c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "gone", Name: fmt.Sprintf("List %d", i)})
			if err != nil {
				t.Fatalf("CreateCollection: %v", err)
			}
			ids = append([]string{c.ID}, ids...)
		}

		var wg sync.WaitGroup
		var deleteErr, reorderErr error
		wg.Go(func() { _, deleteErr = newStore(pool, userID).DeleteProfile(ctx, "gone") })
		wg.Go(func() { reorderErr = newStore(pool, userID).ReorderCollections(ctx, "gone", ids) })
		wg.Wait()
		if deleteErr != nil {
			t.Fatalf("round %d: DeleteProfile: %v", round, deleteErr)
		}
		var pgErr *pgconn.PgError
		if errors.As(reorderErr, &pgErr) && pgErr.Code == "40P01" {
			t.Fatalf("round %d: ReorderCollections deadlocked: %v", round, reorderErr)
		}
	}
}

// TestPostgresCollectionsHolding runs the "Also in" membership conformance
// test against the Postgres backend, then checks that another account's
// collection holding the same title is never reported. The SQLite backend
// runs the suite in internal/userdb.
func TestPostgresCollectionsHolding(t *testing.T) {
	pool := testPool(t)
	store := newStore(pool, seedTestUser(t, pool, "conf-holding"))
	storetest.RunCollectionsHolding(t, store)

	other := newStore(pool, seedTestUser(t, pool, "conf-holding-other"))
	c, err := other.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: "owner", Name: "Other account's", CollectionType: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.AddCollectionItem(t.Context(), c.ID, "title", 0); err != nil {
		t.Fatal(err)
	}
	got, err := store.CollectionsHolding(t.Context(), "title")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got, c.ID) {
		t.Fatalf("collections holding title = %v, includes another account's %s", got, c.ID)
	}
}

func TestPostgresExpiryOrder(t *testing.T) {
	pool := testPool(t)
	storetest.RunExpiryOrder(t, newStore(pool, seedTestUser(t, pool, "expiry-order")))
}

func TestPostgresStopOrder(t *testing.T) {
	pool := testPool(t)
	storetest.RunStopOrder(t, newStore(pool, seedTestUser(t, pool, "stop-order")))
}

func TestPostgresFilePosition(t *testing.T) {
	pool := testPool(t)
	storetest.RunFilePosition(t, newStore(pool, seedTestUser(t, pool, "file-position")))
}

func TestPostgresPlaybackReports(t *testing.T) {
	pool := testPool(t)
	storetest.RunPlaybackReports(t, newStore(pool, seedTestUser(t, pool, "playback-reports")), func(t *testing.T, item string, updatedAt time.Time) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `UPDATE user_watch_progress SET resume_at = NULL, resume_session_id = NULL, updated_at = $1 WHERE media_item_id = $2`, updatedAt, item); err != nil {
			t.Fatal(err)
		}
	})
}

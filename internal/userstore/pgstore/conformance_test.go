package pgstore

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// TestPostgresMarkWatchedBatch runs the batch mark-watched conformance test
// (series/season mark-watched) against the Postgres backend. Skips unless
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

// TestPostgresUnmarkKeepsHistory runs the mark-unwatched conformance test
// against the Postgres backend.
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
// import conformance test against the Postgres backend. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestPostgresImportedCompletionAfterSameSecondPartial(t *testing.T) {
	pool := testPool(t)
	storetest.RunImportedCompletionAfterSameSecondPartial(t, func(t *testing.T) userstore.UserStore {
		// Deleting the user cascades to every user-scoped table.
		return newStore(pool, seedTestUser(t, pool, "conf-same-second-import"))
	})
}

// TestPostgresAtomicJellycompatProgress runs the leaf UserData edit conformance
// test against the Postgres backend. A trigger scoped to this test's user
// rejects position 321. Skips unless SILO_TEST_DATABASE_URL is set.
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

func TestPostgresSettingsWriterSerialization(t *testing.T) {
	pool := testPool(t)
	storetest.RunSettingsWriterSerialization(t, func(t *testing.T) userstore.UserStore {
		return newStore(pool, seedTestUser(t, pool, "settings-writers"))
	})
}

func TestPostgresImportedHistoryConcurrent(t *testing.T) {
	pool := testPool(t)
	storetest.ImportedHistoryConcurrent(t, newStore(pool, seedTestUser(t, pool, "imported-history")))
}

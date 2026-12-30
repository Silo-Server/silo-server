package userdb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

func newConformanceStore(t *testing.T) userstore.UserStore {
	t.Helper()
	db, err := NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatalf("open user database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewSQLiteUserStore(db.DB)
}

// TestSQLiteUnmarkKeepsHistory runs the mark-unwatched conformance test
// against the SQLite backend; the Postgres backend runs it in
// internal/userstore/pgstore.
func TestSQLiteUnmarkKeepsHistory(t *testing.T) {
	storetest.RunUnmarkKeepsHistory(t, newConformanceStore)
	storetest.RunPlayFinishedAfterUnmark(t, newConformanceStore)
}

// TestSQLiteImportedCompletionAfterSameSecondPartial runs the same-second
// import conformance test against the SQLite backend; the Postgres backend
// runs it in internal/userstore/pgstore.
func TestSQLiteImportedCompletionAfterSameSecondPartial(t *testing.T) {
	storetest.RunImportedCompletionAfterSameSecondPartial(t, newConformanceStore)
}

func TestSQLiteDatedMarkWatchedBatchAtomic(t *testing.T) {
	storetest.RunDatedMarkWatchedBatch(t, newConformanceStore(t))
}

func TestSQLiteAtomicJellycompatProgressHistoryRollback(t *testing.T) {
	store, ok := newConformanceStore(t).(*SQLiteUserStore)
	if !ok {
		t.Fatal("SQLite fixture unavailable")
	}
	for _, operation := range []string{"INSERT", "UPDATE"} {
		if _, err := store.db.Exec("CREATE TRIGGER fail_progress_" + operation + " BEFORE " + operation + " ON watch_progress WHEN NEW.position_seconds = 321 BEGIN SELECT RAISE(ABORT, 'forced progress failure'); END"); err != nil {
			t.Fatal(err)
		}
	}
	storetest.RunAtomicJellycompatProgress(t, store)
}

// TestSQLiteProfilePINRevision runs the profile PIN revision conformance test
// against the per-user SQLite backend; the Postgres backend runs the same suite
// in internal/userstore/pgstore.
func TestSQLiteProfilePINRevision(t *testing.T) {
	storetest.RunProfilePINRevision(t, newConformanceStore)
}

func TestSQLiteProfileExcludedTags(t *testing.T) {
	storetest.RunProfileExcludedTags(t, newConformanceStore)
}

func TestSQLiteProfilePINRevisionTransactions(t *testing.T) {
	storetest.RunProfilePINRevisionTransactions(t, newConformanceStore)
}

func TestSQLiteDeleteProfileRemovesProfileState(t *testing.T) {
	storetest.RunDeleteProfileRemovesProfileState(t, newConformanceStore, false)
}

func TestSQLiteCollectionsHolding(t *testing.T) {
	storetest.RunCollectionsHolding(t, newConformanceStore(t))
}

// TestSQLiteScopedSectionOverrideSave runs the scoped section-override save
// conformance test against the SQLite backend; the Postgres backend runs it in
// internal/userstore/pgstore.
func TestSQLiteScopedSectionOverrideSave(t *testing.T) {
	var db *sql.DB
	storetest.RunScopedSectionOverrideSave(t, func(t *testing.T) userstore.UserStore {
		store, ok := newConformanceStore(t).(*SQLiteUserStore)
		if !ok {
			t.Fatal("SQLite fixture unavailable")
		}
		db = store.db
		return store
	}, func(t *testing.T, _, _, _ string, ids []string, createdAt, updatedAt string) {
		t.Helper()
		for _, id := range ids {
			if _, err := db.Exec(`UPDATE profile_section_overrides SET created_at = ?, updated_at = ? WHERE id = ?`, createdAt, updatedAt, id); err != nil {
				t.Fatalf("backdate %s: %v", id, err)
			}
		}
	})
}

func TestSQLiteExpiryOrder(t *testing.T) {
	storetest.RunExpiryOrder(t, newConformanceStore(t))
}

func TestSQLiteSectionPage(t *testing.T) {
	storetest.RunSectionPage(t, newConformanceStore)
}

// A damaged lock makes the page unreadable, and a reset still clears it.
func TestResetClearsAPageWithADamagedLock(t *testing.T) {
	store := newConformanceStore(t).(*SQLiteUserStore)
	if err := storetest.SaveSectionOverrides(t.Context(), store, "p", "home", "", nil, []userstore.SectionOverride{{ID: "o", SectionID: "row", Hidden: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE profile_section_overrides SET section_lock = '{'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadSectionPage(t.Context(), "p", "home", ""); err == nil {
		t.Fatal("the damaged page reads")
	}
	if _, err := store.ResetSectionOverrides(t.Context(), "p", "home", ""); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if page, err := store.ReadSectionPage(t.Context(), "p", "home", ""); err != nil || len(page.Overrides) != 0 {
		t.Errorf("after the reset: %+v, %v; want an empty page", page, err)
	}
}

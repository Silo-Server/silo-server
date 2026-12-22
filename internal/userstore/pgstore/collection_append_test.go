package pgstore

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// TestPostgresCollectionAppend runs the batch append conformance test; the
// SQLite backend runs it in internal/userdb. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestPostgresCollectionAppend(t *testing.T) {
	pool := testPool(t)
	userID := seedTestUser(t, pool, "conf-collection-append")
	// Collection revisions do not cascade from the user.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_revisions WHERE user_id = $1`, userID)
	})
	storetest.RunCollectionAppend(t, newStore(pool, userID))
}

// TestPostgresCollectionSortPreferenceList runs the sort preference list
// conformance test; the SQLite backend runs it in internal/userdb. Skips
// unless SILO_TEST_DATABASE_URL is set.
func TestPostgresCollectionSortPreferenceList(t *testing.T) {
	pool := testPool(t)
	// Deleting the user cascades to its profiles and preferences.
	storetest.RunCollectionSortPreferenceList(t, newStore(pool, seedTestUser(t, pool, "conf-collection-sorts")))
}

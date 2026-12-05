package pgstore

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// TestPostgresAdminSettingValuePages runs the filtered administrator settings
// page conformance test; the SQLite backend runs it in internal/userdb. Skips
// unless SILO_TEST_DATABASE_URL is set.
func TestPostgresAdminSettingValuePages(t *testing.T) {
	pool := testPool(t)
	// Deleting the user cascades to its profiles and setting values.
	storetest.RunAdminSettingValuePages(t, newStore(pool, seedTestUser(t, pool, "conf-admin-setting-pages")))
}

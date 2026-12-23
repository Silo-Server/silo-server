package bridgeimport

import (
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userdb"

	"github.com/Silo-Server/silo-server/internal/userdb/bridgeimport/testdata"
)

func TestImportSchemaRefusesUnclassifiedState(t *testing.T) {
	for name, statement := range map[string]string{
		"generated column": "ALTER TABLE favorites ADD COLUMN private_generated TEXT GENERATED ALWAYS AS (media_item_id) VIRTUAL",
		"extra column":     "ALTER TABLE favorites ADD COLUMN private_extra TEXT",
		"extra table":      "CREATE TABLE private_extra(value TEXT)",
		"missing table":    "DROP TABLE favorites",
		"legacy rows":      "INSERT INTO playback_sessions VALUES('s','p',1,'direct',0,0,'2026-01-01','2026-01-01')",
		"future version":   "PRAGMA user_version=23",
	} {
		t.Run(name, func(t *testing.T) {
			source, err := testdata.NewSource(filepath.Join(t.TempDir(), "7.db"), 7)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close() //nolint:errcheck
			assertSchema22(t, source)
			if _, err := source.DB.Exec(statement); err != nil {
				t.Fatal(err)
			}
			tx, err := source.DB.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback() //nolint:errcheck
			if err := validateSourceSchema(t.Context(), tx); err == nil {
				t.Fatal("unsupported source accepted")
			}
		})
	}
}

func assertSchema22(t *testing.T, source *userdb.UserDB) {
	t.Helper()
	tx, err := source.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := validateSourceSchema(t.Context(), tx); err != nil {
		t.Fatalf("baseline schema22 invalid: %v", err)
	}
}

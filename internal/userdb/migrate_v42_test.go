package userdb

import "testing"

// Overrides stored before v42 gain an empty lock, which reads as not yet
// compared with the server.
func TestMigrateToV42KeepsOlderOverridesUncompared(t *testing.T) {
	db := newSingleConnSchemaDB(t)
	if err := runMigrations(db); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO profiles (id, name, created_at, updated_at) VALUES ('p1', 'p1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO profile_section_overrides (id, profile_id, scope, section_id, title, created_at, updated_at)
			VALUES ('o1', 'p1', 'home', 'row', 'Mine', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`ALTER TABLE profile_section_overrides DROP COLUMN section_lock`,
		"PRAGMA user_version = 41",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := InitSchema(db); err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatal(err)
	}
	rows, err := ListSectionOverrides(t.Context(), db, "p1", "home", "")
	if err != nil || len(rows) != 1 || rows[0].Title != "Mine" || rows[0].Lock != nil {
		t.Fatalf("overrides after the upgrade = %+v, %v", rows, err)
	}
}

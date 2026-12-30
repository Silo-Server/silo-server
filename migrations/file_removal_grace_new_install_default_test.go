package migrations

import "testing"

// Only a server with no account and the seeded limit moves to seven days.
func TestFileRemovalGraceNewInstallDefaultPostgres(t *testing.T) {
	const migration = "20261228220847_file_removal_grace_new_install_default"
	for _, tc := range []struct {
		name       string
		stored     string
		hasAccount bool
		want       string
	}{
		{"new server", "24h", false, "7d"},
		{"server with an account", "24h", true, "24h"},
		{"changed value", "48h", false, "48h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, schema := adminMigrationFixture(t)
			migrationExec(t, tx, `CREATE TABLE server_settings (key text PRIMARY KEY, value text NOT NULL);
CREATE TABLE users (id bigint PRIMARY KEY);`)
			if _, err := tx.Exec(t.Context(), `INSERT INTO server_settings (key, value) VALUES ('scanner.file_removal_grace', $1)`, tc.stored); err != nil {
				t.Fatal(err)
			}
			if tc.hasAccount {
				migrationExec(t, tx, `INSERT INTO users (id) VALUES (1);`)
			}
			migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
			var got string
			if err := tx.QueryRow(t.Context(), `SELECT value FROM server_settings WHERE key = 'scanner.file_removal_grace'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("scanner.file_removal_grace = %q, want %q", got, tc.want)
			}
		})
	}
}

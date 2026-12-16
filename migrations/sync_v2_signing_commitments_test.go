package migrations

import "testing"

func TestSyncV2SigningCommitmentsPostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	const migration = "20261216130210_sync_v2_signing_commitments"
	migrationExec(t, tx, `
		CREATE TABLE auth_sessions (id int PRIMARY KEY, device_key_id int, revoked_at timestamptz);
		INSERT INTO auth_sessions (id, device_key_id) VALUES (1, 1), (2, NULL);`)
	for _, table := range []string{"auth_person_keys", "auth_device_keys"} {
		migrationExec(t, tx, `CREATE TABLE `+table+` (
			id int PRIMARY KEY, public_key bytea NOT NULL CHECK (octet_length(public_key) = 65),
			revoked_at timestamptz);
			INSERT INTO `+table+` (id, public_key) VALUES (1, repeat('a', 65)::bytea);`)
	}
	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
	down := adminMigrationSQL(t, migration, schema, true)
	for _, table := range []string{"auth_person_keys", "auth_device_keys"} {
		requireMigrationSQLState(t, tx, "UPDATE "+table+" SET revoked_at = NULL", "23514")
		migrationExec(t, tx, "INSERT INTO "+table+" (id, public_key) VALUES (2, repeat('b', 32)::bytea)")
		requireMigrationSQLState(t, tx, down, "23514")
		migrationExec(t, tx, "DELETE FROM "+table+" WHERE id = 2")
	}
	migrationExec(t, tx, down)
	var retired, preserved bool
	err := tx.QueryRow(t.Context(), `
		SELECT p.revoked_at IS NOT NULL AND d.revoked_at IS NOT NULL AND linked.revoked_at IS NOT NULL,
		       ordinary.revoked_at IS NULL
		FROM auth_person_keys p, auth_device_keys d, auth_sessions linked, auth_sessions ordinary
		WHERE linked.device_key_id = d.id AND ordinary.id = 2`).Scan(&retired, &preserved)
	if err != nil || !retired || !preserved {
		t.Fatalf("after rollback: v1 keys and session retired=%t, ordinary session preserved=%t, err=%v", retired, preserved, err)
	}
}

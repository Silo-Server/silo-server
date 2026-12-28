package migrations

import "testing"

func TestRequestSystemFollowsUpgradePostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE user_profiles (user_id integer, id text, PRIMARY KEY(user_id, id));
		CREATE TABLE request_system_records (id text PRIMARY KEY, phase text);
		CREATE TABLE request_system_archive (record_id text, kind text, follower_user_id integer, follower_profile_id text);
		INSERT INTO user_profiles VALUES (1, 'home'), (2, 'home');
		INSERT INTO request_system_records VALUES ('7', 'waiting'), ('8', 'working'), ('9', 'done'), ('10', 'ended');
		INSERT INTO request_system_archive VALUES
			('7', 'follow', 1, 'home'), ('8', 'follow', 2, 'home'),
			('9', 'follow', 1, 'home'), ('10', 'follow', 1, 'home'),
			(NULL, 'follow', 1, 'home'), ('7', 'follow', 3, 'home'),
			('7', 'event', NULL, NULL);`)
	migrationExec(t, tx, adminMigrationSQL(t, "20261228151148_add_request_system_follows", schema, false))
	check := func(want string) {
		t.Helper()
		var got string
		err := tx.QueryRow(t.Context(), `SELECT coalesce(string_agg(record_id || '/' || user_id || '/' || profile_id, ',' ORDER BY record_id), '')
			FROM request_system_follows`).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("subscriptions = %q, want %q: %v", got, want, err)
		}
	}
	check("7/1/home,8/2/home")
	migrationExec(t, tx, "DELETE FROM user_profiles WHERE user_id=1 AND id='home'")
	check("8/2/home")
	migrationExec(t, tx, "DELETE FROM request_system_records WHERE id='8'")
	check("")
}

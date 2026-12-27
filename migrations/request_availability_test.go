package migrations

import "testing"

// Older servers can leave proof of a catalog match even when a failed
// notification pass never stamped the request.
func TestRequestAvailabilityUpgradePostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE media_requests (id text PRIMARY KEY, status text, outcome text);
		CREATE TABLE media_request_events (request_id text, event_type text);
		CREATE TABLE media_request_targets (request_id text, status text, external_status text);
		CREATE TABLE notification_deliveries (type text, reason_flags jsonb);
		INSERT INTO media_requests
		SELECT id, 'completed', 'active' FROM unnest(ARRAY['event', 'target', 'delivery', 'import']) AS id;
		INSERT INTO media_request_events VALUES ('event', 'available_in_library'), ('import', 'status_completed');
		INSERT INTO media_request_targets VALUES ('target', 'completed', 'presence_confirmed'), ('import', 'completed', 'imported');
		INSERT INTO notification_deliveries VALUES ('request.fulfilled', '{"request_id":"delivery"}'),
			('request.approved', '{"request_id":"import"}');`)
	migrationExec(t, tx, adminMigrationSQL(t, "20261227195012_remember_request_availability", schema, false))
	for _, id := range []string{"event", "target", "delivery", "import"} {
		var available bool
		if err := tx.QueryRow(t.Context(), "SELECT was_available FROM media_requests WHERE id = $1", id).Scan(&available); err != nil {
			t.Fatal(err)
		}
		if want := id != "import"; available != want {
			t.Errorf("%s: was_available = %t, want %t", id, available, want)
		}
	}
}

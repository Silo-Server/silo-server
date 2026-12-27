package migrations

import "testing"

// Older servers can leave proof of a catalog match even when a failed
// notification pass never stamped the request.
func TestRequestAvailabilityUpgradePostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE media_requests (id text PRIMARY KEY, status text, outcome text,
			media_type text DEFAULT 'movie', seasons integer[] DEFAULT '{}');
		CREATE TABLE media_request_events (request_id text, event_type text);
		CREATE TABLE media_request_targets (request_id text, status text, external_status text,
			updated_at timestamptz DEFAULT now());
		CREATE TABLE goose_db_version (version_id bigint, is_applied boolean, tstamp timestamp);
		INSERT INTO goose_db_version VALUES (20261109104259, true, now() - interval '1 day');
		CREATE TABLE notification_deliveries (type text, reason_flags jsonb);
		INSERT INTO media_requests (id, status, outcome)
		SELECT id, 'completed', 'active' FROM unnest(ARRAY['event', 'marker', 'delivery', 'import']) AS id;
		INSERT INTO media_requests VALUES
			('seasons', 'completed', 'active', 'series', '{1,2}'),
			('old-seasons', 'completed', 'active', 'series', '{1,2}'),
			('whole', 'completed', 'active', 'series', '{}'),
			('pending', 'downloading', 'active', 'series', '{1}');
		INSERT INTO media_request_events VALUES ('event', 'available_in_library'), ('import', 'status_completed');
		INSERT INTO media_request_targets (request_id, status, external_status) VALUES
			('marker', 'completed', 'presence_confirmed'),
			('import', 'completed', 'imported'), ('seasons', 'completed', 'imported'),
			('whole', 'completed', 'imported'), ('pending', 'downloading', 'imported');
		INSERT INTO media_request_targets VALUES ('old-seasons', 'completed', 'imported', now() - interval '2 days');
		INSERT INTO notification_deliveries VALUES ('request.fulfilled', '{"request_id":"delivery"}'),
			('request.approved', '{"request_id":"import"}');`)
	migrationExec(t, tx, adminMigrationSQL(t, "20261227195012_remember_request_availability", schema, false))
	var byPresence bool
	if err := tx.QueryRow(t.Context(), "SELECT completed_by_presence FROM media_request_targets WHERE request_id = 'marker'").Scan(&byPresence); err != nil {
		t.Fatal(err)
	}
	if byPresence {
		t.Error("upgrade attributed ambiguous router text to Silo")
	}
	for id, want := range map[string]bool{
		"event": true, "delivery": true, "seasons": true,
		"marker": false, "import": false, "whole": false, "pending": false, "old-seasons": false,
	} {
		var available bool
		if err := tx.QueryRow(t.Context(), "SELECT was_available FROM media_requests WHERE id = $1", id).Scan(&available); err != nil {
			t.Fatal(err)
		}
		if available != want {
			t.Errorf("%s: was_available = %t, want %t", id, available, want)
		}
	}
}

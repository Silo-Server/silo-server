package migrations

import (
	"slices"
	"testing"
)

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
		SET LOCAL TIME ZONE 'America/New_York';
		INSERT INTO goose_db_version VALUES (20261109104259, true, '2026-11-15 17:00:00+00'::timestamptz);
		SET LOCAL TIME ZONE 'UTC';
		CREATE TABLE notification_deliveries (type text, reason_flags jsonb);
		INSERT INTO media_requests (id, status, outcome)
		SELECT id, 'completed', 'active' FROM unnest(ARRAY['event', 'marker', 'delivery', 'import']) AS id;
		INSERT INTO media_requests VALUES
			('seasons', 'completed', 'active', 'series', '{1,2}'),
			('old-seasons', 'completed', 'active', 'series', '{1,2}'),
			('before-install', 'completed', 'active', 'series', '{1}'),
			('partial', 'queued', 'failed', 'series', '{1}'),
			('whole', 'completed', 'active', 'series', '{}'),
			('pending', 'downloading', 'active', 'series', '{1}');
		INSERT INTO media_request_events VALUES ('event', 'available_in_library'), ('import', 'status_completed');
		INSERT INTO media_request_targets (request_id, status, external_status) VALUES
			('marker', 'completed', 'presence_confirmed'),
			('import', 'completed', 'imported'),
			('whole', 'completed', 'imported'), ('pending', 'downloading', 'imported');
		INSERT INTO media_request_targets VALUES
			('old-seasons', 'completed', 'imported', '2026-11-14 17:00:00+00'),
			('before-install', 'completed', 'imported', '2026-11-15 16:00:00+00'),
			('partial', 'completed', 'imported', '2026-11-16 17:00:00+00'),
			('partial', 'failed', 'error', '2026-11-16 17:00:00+00'),
			('seasons', 'completed', 'imported', '2026-11-16 17:00:00+00');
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
	var verified []string
	if err := tx.QueryRow(t.Context(), `SELECT array_agg(request_id ORDER BY request_id)
		FROM media_request_targets WHERE seasons_verified`).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(verified, []string{"partial", "seasons"}) {
		t.Errorf("verified season targets = %v, want only partial and seasons", verified)
	}
	for id, want := range map[string]bool{
		"event": true, "delivery": true, "seasons": true,
		"before-install": false, "partial": false,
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

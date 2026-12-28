package migrations

import "testing"

func TestManualRequestUpgradePostgres(t *testing.T) {
	const migration = "20261228144939_move_requests_to_manual_plugin"
	tx, schema := adminMigrationFixture(t)
	// Use the original record constraints, especially the one that prevents
	// starting a request before approval.
	migrationExec(t, tx, `
		CREATE TABLE users (id integer PRIMARY KEY);
		CREATE TABLE user_profiles (user_id integer REFERENCES users ON DELETE CASCADE, id text, is_primary boolean, PRIMARY KEY(user_id, id));
		CREATE TABLE plugin_installations (plugin_id text);
		CREATE TABLE request_permission_systems (plugin_id text, capability_id text, media_types text[], permissions jsonb,
			PRIMARY KEY(plugin_id, capability_id));
		INSERT INTO users VALUES (10), (20);
		INSERT INTO user_profiles VALUES (10, 'parent', true), (10, 'second', false), (20, 'other', true);`)
	for _, name := range []string{"139_media_requests", "20261221203446_add_request_system_records", "20261221214005_add_request_system_settings"} {
		migrationExec(t, tx, adminMigrationSQL(t, name, schema, false))
	}
	migrationExec(t, tx, `
		ALTER TABLE request_system_records ADD COLUMN title_facts jsonb;
		ALTER TABLE media_requests ADD COLUMN granted_app_key_id text DEFAULT '', ADD COLUMN seasons integer[] DEFAULT '{}',
			ADD COLUMN source text DEFAULT 'direct', ADD COLUMN submit_lease_until timestamptz, ADD COLUMN routing_facts jsonb DEFAULT '{}', ADD COLUMN outcome_reason text DEFAULT '';
		CREATE TABLE media_request_targets (request_id text, external_id text, status text DEFAULT 'queued');
		CREATE TABLE media_request_follows (request_id text, user_id int, profile_id text);
		INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id, requested_by_profile_id) VALUES
			('61', 'series', 1, 'Waiting', 'pending', 'active', 10, 'second'),
			('62', 'movie', 2, 'Sent', 'downloading', 'active', 10, 'parent'),
			('63', 'movie', 3, 'Done', 'completed', 'active', 10, ''),
			('64', 'movie', 4, 'Refused', 'pending', 'declined', 10, 'parent'),
			('65', 'movie', 5, 'Withdrawn', 'approved', 'cancelled', 10, 'parent'),
			('66', 'movie', 6, 'Gone', 'approved', 'active', 10, 'other'),
			('67', 'movie', 7, 'Failure', 'approved', 'failed', 10, 'parent');
		UPDATE media_requests SET source='watchlist' WHERE id IN ('61','62');
		UPDATE media_requests SET seasons='{2}', tvdb_id=12, imdb_id='tt111', granted_app_key_id='client' WHERE id='61';
		UPDATE media_requests SET created_at='2025-01-01' WHERE id='62';
		UPDATE media_requests SET outcome_reason='reason' WHERE id='64';
		UPDATE media_requests SET last_error='private details' WHERE id='67';
		INSERT INTO media_request_targets(request_id,external_id) VALUES ('62','45');
		INSERT INTO media_request_follows VALUES ('62',20,'other');
		INSERT INTO media_request_events (request_id,event_type,actor_user_id) VALUES ('62','approve',20);`)

	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
	for desc, check := range map[string]string{
		"manual default": `EXISTS (SELECT FROM request_system_settings WHERE plugin_id='silo.requests.manual'
			AND capability_id='requests' AND ready AND NOT share_requester_email AND revision=1)
			AND EXISTS (SELECT FROM request_permission_systems WHERE plugin_id='silo.requests.manual' AND permissions='[]')`,
		"pending request": `EXISTS (SELECT FROM request_system_records WHERE id='61' AND user_id=10 AND profile_id='second'
			AND unique_keys='{series:tmdb:1,watchlist:series:tmdb:1}' AND app_key_id='client' AND seasons='{2}' AND phase='waiting' AND approval='pending' AND started_at IS NULL
			AND title_keys='{series:imdb:tt111,series:tmdb:1,series:tvdb:12}' AND permissions='{request}'
			AND content->'actions' @> '[{"id":"approve"},{"id":"decline","needsInput":true},{"id":"cancel"}]')`,
		"only open requests hold keys": `(SELECT array_agg(unique_key ORDER BY unique_key) FROM request_system_keys) = '{movie:tmdb:2,series:tmdb:1,watchlist:series:tmdb:1}'`,
		"no external work": `(SELECT array_agg(id ORDER BY id) FROM request_system_records WHERE due_at IS NOT NULL) = '{61,62}'
			AND EXISTS (SELECT FROM request_system_records WHERE id='62' AND phase='working' AND approval='granted' AND data='' AND approved_permissions='{request}')`,
		"terminal history": `EXISTS (SELECT FROM request_system_records WHERE id='63' AND profile_id='parent' AND phase='done')
			AND EXISTS (SELECT FROM request_system_records WHERE id='64' AND approval='declined' AND phase='ended' AND reason='reason')
			AND EXISTS (SELECT FROM request_system_records WHERE id='65' AND phase='ended' AND label='Cancelled')
			AND EXISTS (SELECT FROM request_system_records WHERE id='67' AND phase='ended' AND label='Request failed' AND reason='')`,
		"deleted profile": `NOT EXISTS (SELECT FROM request_system_records WHERE id='66')
			AND EXISTS (SELECT FROM request_system_usage WHERE record_id='66' AND profile_id IS NULL)`,
		"limits": `(SELECT array_agg(record_id ORDER BY record_id) FROM request_system_usage) = '{61,62,63,65,66}'
			AND EXISTS (SELECT FROM request_system_usage WHERE record_id='62' AND used_at='2025-01-01')
			AND EXISTS (SELECT FROM request_system_usage WHERE record_id='65' AND withdrawn)`,
		"archive": `EXISTS (SELECT FROM request_system_archive WHERE request_id='62' AND kind='target' AND details->>'external_id'='45')
			AND EXISTS (SELECT FROM request_system_archive WHERE request_id='66' AND kind='request' AND details->>'title'='Gone')`,
	} {
		var ok bool
		if err := tx.QueryRow(t.Context(), "SELECT "+check).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: matched=%v, err=%v", desc, ok, err)
		}
	}
	migrationExec(t, tx, "CREATE TABLE request_system_library (title text)")
	migrationExec(t, tx, adminMigrationSQL(t, "20261228161557_request_record_history_and_series_metadata", schema, false))
	var preserved bool
	if err := tx.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM request_system_records WHERE content->>'origin'='watchlist')=2
		AND EXISTS (SELECT FROM request_system_records WHERE id='67' AND content @> '{"failed":true,"origin":"direct"}'::jsonb)
		AND EXISTS (SELECT FROM request_system_records WHERE id='65' AND content @> '{"failed":false}'::jsonb)
		AND NOT EXISTS (SELECT FROM request_system_keys WHERE unique_key LIKE 'watchlist:%')
		AND EXISTS (SELECT FROM request_system_records WHERE id='61' AND unique_keys='{series:tmdb:1}' AND content ? 'actions')`).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("request history after upgrade: %v, %v", preserved, err)
	}
	migrationExec(t, tx, "DELETE FROM users WHERE id=20")
	var follows, actors int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE kind='follow'), count(actor_user_id)
		FROM request_system_archive WHERE request_id='62'`).Scan(&follows, &actors); err != nil || follows != 0 || actors != 0 {
		t.Fatalf("deleted account left %d follows or %d actor IDs, err=%v", follows, actors, err)
	}
}

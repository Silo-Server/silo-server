package backup

import "testing"

// Restore the live link only when its target survived and the backup schema
// can represent it. An unlinked server that never needed a key still works.
func TestRestoreImportedRequestCredentialsDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var table secretTable
	for _, candidate := range secretTablesHandled(secretScrubbed) {
		if candidate.name == "request_integrations" {
			table = candidate
		}
	}
	if table.scrub == nil {
		t.Fatal("request integrations are not scrubbed")
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE plugin_runtime_configs AS SELECT 71::bigint AS id;
		CREATE TEMP TABLE request_integrations (LIKE public.request_integrations INCLUDING DEFAULTS);
		INSERT INTO request_integrations (id,name,enabled,api_key_ref,capability_id,imported_config_id)
		SELECT id,id,true,'backup','router',99 FROM unnest(ARRAY['linked','missing','legacy','deleted']) AS id`); err != nil {
		t.Fatal(err)
	}
	const live = `[
		{"id":"linked","imported_config_id":71,"api_key_ref":"","base_url":"https://live.example","plugin_config":{}},
		{"id":"missing","imported_config_id":72,"api_key_ref":"","base_url":"https://missing.example","plugin_config":{}},
		{"id":"legacy","imported_config_id":null,"api_key_ref":"","base_url":"https://legacy.example","plugin_config":{}}
	]`
	check := func(condition string, limited int) {
		t.Helper()
		var result CarriedCredentials
		if err := table.scrubInto(ctx, tx, live, &result); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT bool_and(api_key_ref = '' AND (`+condition+`)) FROM request_integrations`).Scan(&ok); err != nil || !ok || len(result.Limited) != limited {
			t.Fatalf("restored credentials safe = %v, disabled %d missing links, want %d: %v", ok, len(result.Limited), limited, err)
		}
	}
	check(`enabled = (id IN ('linked','legacy')) AND
		imported_config_id IS NOT DISTINCT FROM CASE WHEN id = 'linked' THEN 71 END`, 1)
	if _, err := tx.Exec(ctx, `ALTER TABLE request_integrations DROP COLUMN imported_config_id;
		UPDATE request_integrations SET enabled = true, api_key_ref = 'backup'`); err != nil {
		t.Fatal(err)
	}
	check(`enabled = (id = 'legacy')`, 2)
}

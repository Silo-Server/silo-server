package database

import (
	"testing"

	"github.com/Silo-Server/silo-server/migrations"
)

// A rejected release rollback must leave the current server's tables usable.
// Goose commits each Down independently, so a later refusal can otherwise
// strand the operator on a schema that neither release understands.
func TestRequestRollbackDatabase(t *testing.T) {
	ctx, pool := t.Context(), startupTestDatabase(t)
	if err := RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
		t.Fatal(err)
	}
	const beforePlans = 20261212211430
	const throughChoices = 20261214110518
	execSQL(t, pool, `
        INSERT INTO request_integrations (id,capability_id,name,plugin_id)
        VALUES ('movies','arr','Movies','example.arr');
        INSERT INTO request_routes(id,name,media_type,position,is_fallback,hd_integration_id)
        VALUES ('fallback-movie','Everything else','movie',1000,true,'movies');
        INSERT INTO users (username,role) VALUES ('admin','admin');
        INSERT INTO media_requests(id,media_type,tmdb_id,title,status,requested_by_user_id)
        SELECT 'movie','movie',500,'Movie','queued',id FROM users WHERE username='admin';`)
	for _, tc := range []struct{ name, save, clear string }{
		{"choices", `UPDATE request_integrations SET request_options='{"quality_profile":"requester"}'`, `UPDATE request_integrations SET request_options='{}'`},
		{"profiles", `UPDATE request_integrations SET profile_policies='{"movie:standard":{"allowed":["4"],"default":"4"}}'`, `UPDATE request_integrations SET profile_policies='{}'`},
		{"versions", `UPDATE request_settings SET version_policy='{"uhd":{"allowed":true}}'`, `UPDATE request_settings SET version_policy='{}'`},
		{"routes", `UPDATE request_routes SET actions='[{"slot":"standard","required":true,"integration_id":"movies","variant_id":"standard"}]'`, `UPDATE request_routes SET actions='[]'`},
		{"orders", `INSERT INTO media_request_targets(request_id,quality,operation_key,dispatch,job) VALUES ('movie','1080p','operation','uncertain','{}')`, `DELETE FROM media_request_targets WHERE request_id='movie'`},
	} {
		execSQL(t, pool, tc.save)
		if err := MigrateDownTo(ctx, pool, migrations.FS, "sql", beforePlans); err == nil {
			t.Fatalf("rollback discarded %s", tc.name)
		}
		if !tablePresent(t, pool, "media_request_titles") {
			t.Fatalf("refusing to discard %s removed the title schema", tc.name)
		}
		execSQL(t, pool, tc.clear)
	}

	// Stopping before the protected column is removed must still work.
	execSQL(t, pool, `UPDATE request_integrations SET request_options='{"quality_profile":"requester"}'`)
	if err := MigrateDownTo(ctx, pool, migrations.FS, "sql", throughChoices); err != nil {
		t.Fatal(err)
	}
	if tablePresent(t, pool, "media_request_titles") {
		t.Fatal("safe rollback left the title schema in place")
	}
	execSQL(t, pool, `UPDATE request_integrations SET request_options='{}'`)
	if err := MigrateDownTo(ctx, pool, migrations.FS, "sql", beforePlans); err != nil {
		t.Fatal(err)
	}
}

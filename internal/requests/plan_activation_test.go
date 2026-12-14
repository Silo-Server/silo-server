package requests

import (
	"errors"
	"testing"
)

func TestChangePlanActivationDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"plugin_installations", "plugin_capabilities", "request_routes", "request_settings"} {
		exec("CREATE TABLE " + table + " (LIKE public." + table + " INCLUDING ALL)")
	}
	exec(`ALTER TABLE request_routing ADD COLUMN IF NOT EXISTS plan_movies boolean NOT NULL DEFAULT false, ADD COLUMN IF NOT EXISTS plan_series boolean NOT NULL DEFAULT false;
 ALTER TABLE request_routes ADD COLUMN IF NOT EXISTS actions jsonb NOT NULL DEFAULT '[]';
 CREATE TRIGGER request_routing_revision BEFORE INSERT OR UPDATE ON request_routing FOR EACH ROW EXECUTE FUNCTION advance_request_editor_revision();
 INSERT INTO request_routing(mode) VALUES ('standard');
 INSERT INTO request_settings(id) VALUES (true);
 INSERT INTO plugin_installations(id,plugin_id,version,install_path) VALUES (1,'example.desk','1.0','desk');
 INSERT INTO plugin_capabilities(id,plugin_installation_id,capability_type,capability_id) VALUES (3,1,'request_router.v1','desk');
 INSERT INTO request_integrations(id,capability_id,installation_id,plugin_id,enabled,supported_media_types)
 VALUES ('desk','desk',1,'example.desk',true,ARRAY['movie'])`)
	state, err := repo.GetRoutingSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enable := func() (RoutingSettings, error) {
		return repo.ChangePlanActivation(ctx, MediaTypeMovie, true, state.Revision)
	}
	if _, err := enable(); err == nil {
		t.Fatal("enabled a legacy capability")
	}
	exec(`UPDATE plugin_capabilities SET metadata='{"request_router":{"api_key_optional":true,"base_url_optional":true,"fulfillment":{"revision":1}}}'`)
	active, err := enable()
	if err != nil || !active.PlanMovies || active.PlanSeries || active.Revision == state.Revision {
		t.Fatalf("activation: %+v %v", active, err)
	}
	if _, err := repo.ChangePlanActivation(ctx, MediaTypeMovie, false, state.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale pause: %v", err)
	}
	paused, err := repo.ChangePlanActivation(ctx, MediaTypeMovie, false, active.Revision)
	if err != nil || paused.PlanMovies {
		t.Fatalf("pause: %+v %v", paused, err)
	}

	state = paused
	exec(`UPDATE request_settings SET force_dual_quality=true`)
	if _, err := enable(); err == nil {
		t.Fatal("lost forced dual acquisition")
	}
	exec(`UPDATE request_settings SET force_dual_quality=false;
 UPDATE request_integrations SET plugin_config='{"supports_4k":true}'`)
	if _, err := enable(); err == nil {
		t.Fatal("lost an imported second order")
	}
	exec(`UPDATE request_routing SET mode='advanced';
 INSERT INTO request_routes(id,name,media_type,position,is_fallback,hd_integration_id,uhd_integration_id)
 VALUES('both','Both','movie',1,true,'desk','desk')`)
	state, err = repo.GetRoutingSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = enable(); err != nil {
		t.Fatalf("explicit dual route: %v", err)
	}

	exec(`UPDATE request_routes SET hd_integration_id=NULL,uhd_integration_id=NULL,actions='[{"slot":"default","required":true,"integration_id":"desk","variant_id":"ticket"}]'`)
	state, err = repo.GetRoutingSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.ChangePlanActivation(ctx, MediaTypeMovie, false, state.Revision); err == nil {
		t.Fatal("paused a route with no legacy representation")
	}
}

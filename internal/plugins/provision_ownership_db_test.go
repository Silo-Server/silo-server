package plugins

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestProvisionOwnershipGuardsDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	ctx := t.Context()
	cipher := instanceStateTestCipher(t)
	id := seedResidentQueryInstallation(t, pool, false)
	inst := NewInstallationStore(pool, cipher)
	config := NewRuntimeConfigStore(pool, cipher)

	saveOwnership := func(ownership ProvisionOwnership) {
		t.Helper()
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := lockPluginInstallation(ctx, tx, id); err != nil {
				return err
			}
			return PutProvisionOwnership(ctx, tx, id, ownership)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	current := func() *RuntimeConfig {
		t.Helper()
		rows, err := config.ListGlobalConfigs(ctx, id)
		if err != nil || len(rows) != 1 {
			t.Fatalf("read %d config rows, error %v", len(rows), err)
		}
		return rows[0]
	}
	requireManaged := func(err error, field string) {
		t.Helper()
		managed, ok := errors.AsType[*ManagedByEnvironmentError](err)
		if !ok || managed.Field != field {
			t.Fatalf("got %v, want managed error for %s", err, field)
		}
	}

	if err := config.PutGlobalConfig(ctx, id, "app", map[string]any{"secret": "saved", "scopes": "original", "old": "removed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'auth_provider.v1', 'identity', '{"auth_modes":["oauth2"]}')`, id); err != nil {
		t.Fatal(err)
	}

	binding := AuthBinding{InstallationID: id, CapabilityID: "identity", Enabled: true}
	if err := config.UpsertAuthBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	saveOwnership(ProvisionOwnership{Managed: true, VersionPin: "0",
		ConfigFields:  map[string][]string{"app": {"absent", "secret"}, "seed": {"token"}},
		BindingFields: map[string][]string{"identity": {"enabled"}},
	})
	if err := config.PutGlobalConfig(ctx, id, "app", map[string]any{"secret": "stale", "absent": "stale", "scopes": "runtime"}); err != nil {
		t.Fatal(err)
	}
	stored := current()
	if !SameConfig(stored.Value, map[string]any{"secret": "saved", "scopes": "runtime"}) {
		t.Fatal("runtime update did not preserve managed values and replace unowned fields")
	}
	if err := config.PutGlobalConfig(ctx, id, "app", map[string]any{"scopes": "runtime"}); err != nil {
		t.Fatal(err)
	}
	if !current().UpdatedAt.Equal(stored.UpdatedAt) {
		t.Fatal("identical runtime update rewrote the row")
	}
	_, err := config.CompareAndSwapGlobalConfig(ctx, id, "seed", map[string]any{"token": "legacy seed"}, nil)
	requireManaged(err, "config.seed.token")
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return putConfigInTx(ctx, tx, config, id, "app", map[string]any{"secret": "backup"})
	})
	requireManaged(err, "config.app.secret")
	_, err = config.CompareAndSwapGlobalConfig(ctx, id, "app", map[string]any{"secret": "replace"}, &stored.UpdatedAt)
	requireManaged(err, "config.app.secret")
	_, err = config.compareAndSwapGlobalConfig(ctx, id, "app", stored.Value, &stored.UpdatedAt, nil, map[string]struct{}{"absent": {}}, nil)
	requireManaged(err, "config.app.absent")
	saved, err := config.CompareAndSwapGlobalConfig(ctx, id, "app", map[string]any{"secret": "saved", "scopes": "admin"}, &stored.UpdatedAt)
	if err != nil || !saved {
		t.Fatalf("adjacent admin write saved %v, error %v", saved, err)
	}

	binding.DisplayOrder = 2
	if err := config.UpsertAuthBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	binding.Enabled = false
	requireManaged(config.UpsertAuthBinding(ctx, binding), "auth_binding.enabled")
	requireManaged(inst.Delete(ctx, id), "installation")
	requireManaged(inst.Update(ctx, id, UpdateInstallationInput{AvailableVersion: new("1")}), "version")
	requireManaged(inst.Update(ctx, id, UpdateInstallationInput{UpdatePolicy: new("auto")}), "update_policy")

	saveOwnership(ProvisionOwnership{})
	binding.Enabled = false
	if err := config.UpsertAuthBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	if err := inst.Update(ctx, id, UpdateInstallationInput{UpdatePolicy: new("auto")}); err != nil {
		t.Fatal(err)
	}
}

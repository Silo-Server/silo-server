package nodepool

import (
	"errors"
	"slices"
	"testing"
)

// A declaration writes its fields and replaces env_managed with exactly
// their names; recording ownership alone moves neither the admin revision nor
// the pool generation; an administrator update that changes a declared field
// is refused while one that restates it succeeds; a declared URL another
// transcode node has is refused; and a proxy with no row registers itself.
func TestNodeDeclarationsLockFieldsDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	accept := func(int64) error { return nil }
	node := createNodeKeyTestNode(t, store, repo, NodeTypeTranscode, nodeKeyTestURL("declare"))
	versions := func() (revision, generation int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT admin_revision, (SELECT generation FROM stream_node_pool_generation WHERE singleton) FROM stream_nodes WHERE id = $1`, node.ID).Scan(&revision, &generation); err != nil {
			t.Fatal(err)
		}
		return revision, generation
	}

	group, jobs, accel := "rack-a", 0, "videotoolbox"
	declared, _, err := store.Declare(ctx, node.ID, UpdateNodeInput{Group: &group, MaxJobs: &jobs, HWAccelOverride: &accel})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(declared.EnvManaged, []string{FieldGroup, FieldMaxJobs, FieldHWAccelOverride}) ||
		declared.Group == nil || *declared.Group != group || declared.MaxJobs != nil || *declared.HWAccelOverride != accel {
		t.Fatalf("declared row: env_managed %v, group %v, max_jobs %v", declared.EnvManaged, declared.Group, declared.MaxJobs)
	}

	// Restating a declared value, in the spelling a full-form save sends,
	// goes through; changing one is refused and changes nothing.
	restated, zero := "rack-a", 0
	if _, _, err := store.Update(ctx, node.ID, UpdateNodeInput{Group: &restated, MaxJobs: &zero, HWAccelOverride: &accel}, accept); err != nil {
		t.Fatalf("restating declared values: %v", err)
	}
	other, name := "rack-b", "renamed"
	_, _, err = store.Update(ctx, node.ID, UpdateNodeInput{Group: &other, Name: &name}, accept)
	if locked, ok := errors.AsType[*EnvManagedFieldsError](err); !ok || !slices.Equal(locked.Fields, []string{FieldGroup}) {
		t.Fatalf("changing a declared field: %v, want it refused for group", err)
	}
	if row, _ := repo.GetByID(ctx, node.ID); row.Name == name || *row.Group != group {
		t.Fatal("a refused update left part of its change behind")
	}

	// Dropping a variable unlocks its field, and changing ownership alone
	// is not a configuration change.
	revision, generation := versions()
	undeclared, _, err := store.Declare(ctx, node.ID, UpdateNodeInput{Group: &group, HWAccelOverride: &accel})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(undeclared.EnvManaged, []string{FieldGroup, FieldHWAccelOverride}) {
		t.Fatalf("env_managed %v after max_jobs was dropped", undeclared.EnvManaged)
	}
	if r, g := versions(); r != revision || g != generation {
		t.Fatal("recording which fields a node declares moved the revision or the generation")
	}
	// The running node's periodic re-send of an unchanged declaration is
	// cheap: no revision, no pool generation, the same locks.
	again, _, err := store.Declare(ctx, node.ID, UpdateNodeInput{Group: &group, HWAccelOverride: &accel})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(again.EnvManaged, undeclared.EnvManaged) {
		t.Fatalf("re-sent declaration: env_managed %v", again.EnvManaged)
	}
	if r, g := versions(); r != revision || g != generation {
		t.Fatal("an unchanged declaration moved the revision or the generation")
	}
	limit := 4
	if _, _, err := store.Update(ctx, node.ID, UpdateNodeInput{MaxJobs: &limit}, accept); err != nil {
		t.Fatalf("an undeclared field stays editable: %v", err)
	}

	taken := createNodeKeyTestNode(t, store, repo, NodeTypeTranscode, nodeKeyTestURL("declare-taken"))
	spelled := taken.URL + ":80/"
	if _, _, err := store.Declare(ctx, node.ID, UpdateNodeInput{URL: &spelled}); !errors.Is(err, ErrTranscodeNodeURLTaken) {
		t.Fatalf("declaring another node's URL: %v, want ErrTranscodeNodeURLTaken", err)
	}
}

// A node's key must not take a proxy's address under another spelling.
func TestNodeCannotDeclareAProxysURLDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	node := createNodeKeyTestNode(t, store, repo, NodeTypeTranscode, nodeKeyTestURL("declare-beside-proxy"))
	proxy := createNodeKeyTestNode(t, store, repo, NodeTypeProxy, nodeKeyTestURL("declare-proxy"))
	shadow := proxy.URL + "/"
	if _, _, err := store.Declare(ctx, node.ID, UpdateNodeInput{URL: &shadow}); !errors.Is(err, ErrTranscodeNodeURLTaken) {
		t.Fatalf("declaring a proxy's URL: %v, want ErrTranscodeNodeURLTaken", err)
	}
}

// A proxy's declaration over its key (Declare, the signed route) never sets
// public_url: whatever it declares, malformed included, the row keeps the
// administrator's address, no lock is recorded for any field, the other
// fields apply, and the administrator can still change it.
func TestSignedProxyDeclarationIgnoresPublicURLDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	accept := func(int64) error { return nil }
	proxy := createNodeKeyTestNode(t, store, repo, NodeTypeProxy, nodeKeyTestURL("signed-proxy"))
	adminURL := "https://edge.example.com"
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PublicURL: &adminURL}, accept); err != nil {
		t.Fatal(err)
	}

	bandwidth := 50_000
	for _, declared := range []string{"https://elsewhere.example.net", "not a url", ""} {
		node, _, err := store.Declare(ctx, proxy.ID, UpdateNodeInput{PublicURL: &declared, MaxBandwidthKbps: &bandwidth})
		if err != nil {
			t.Fatalf("declaring public_url %q: %v", declared, err)
		}
		if node.PublicURL == nil || *node.PublicURL != adminURL || node.MaxBandwidthKbps == nil || *node.MaxBandwidthKbps != bandwidth ||
			len(node.EnvManaged) != 0 {
			t.Fatalf("declaring public_url %q: public_url %v, max_bandwidth_kbps %v, env_managed %v",
				declared, node.PublicURL, node.MaxBandwidthKbps, node.EnvManaged)
		}
	}
	moved := "https://edge-2.example.com"
	if node, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PublicURL: &moved}, accept); err != nil || *node.PublicURL != moved {
		t.Fatalf("an administrator moving the proxy: %v", err)
	}
	if row, _ := repo.GetByID(ctx, proxy.ID); row.PublicURL == nil || *row.PublicURL != moved {
		t.Fatalf("row public_url %v after the administrator's update", row.PublicURL)
	}
}

// A proxy row can hold locks from before proxies worked from their keys,
// when a proxy declared straight to the database. The proxy's first signed
// declaration releases them, whatever it declares, without taking the locked
// value from the key: the administrator can change the field again, and no
// manual step is needed on upgrade.
func TestSignedDeclarationClearsDatabaseOriginLockDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	accept := func(int64) error { return nil }
	proxy := createNodeKeyTestNode(t, store, repo, NodeTypeProxy, nodeKeyTestURL("locked-proxy"))
	envURL := "https://edge.example.com"
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PublicURL: &envURL}, accept); err != nil {
		t.Fatal(err)
	}
	lock := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE stream_nodes SET env_managed = $2 WHERE id = $1`, proxy.ID, []string{FieldPublicURL, FieldGroup}); err != nil {
			t.Fatal(err)
		}
	}
	moved := "https://edge-2.example.com"
	lock()
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PublicURL: &moved}, accept); !errors.Is(err, ErrEnvManagedField) {
		t.Fatalf("an administrator changing a locked public_url: %v, want ErrEnvManagedField", err)
	}

	bandwidth, elsewhere := 50_000, "https://elsewhere.example.net"
	for _, input := range []UpdateNodeInput{
		{},
		{MaxBandwidthKbps: &bandwidth},
		{PublicURL: &elsewhere, MaxBandwidthKbps: &bandwidth},
	} {
		lock()
		node, _, err := store.Declare(ctx, proxy.ID, input)
		if err != nil {
			t.Fatal(err)
		}
		if *node.PublicURL != envURL || len(node.EnvManaged) != 0 {
			t.Fatalf("signed declaration %v: public_url %v, env_managed %v; want the row's address and no lock", input.SetFields(), *node.PublicURL, node.EnvManaged)
		}
		if row, err := repo.GetByID(ctx, proxy.ID); err != nil || len(row.EnvManaged) != 0 {
			t.Fatalf("stored env_managed %v, %v", row.EnvManaged, err)
		}
	}
	if node, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PublicURL: &moved}, accept); err != nil || *node.PublicURL != moved {
		t.Fatalf("an administrator after the lock was released: %v", err)
	}
}

// A proxy's key cannot move its row into another group or raise its caps,
// and cannot lock the administrator out of any field: a signed declaration
// drops group, lowers a cap but never raises one (0 is unlimited), and
// records no lock, so the administrator's later changes to all of them
// succeed.
func TestSignedProxyDeclarationCannotMoveGroupOrRaiseCapsDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	accept := func(int64) error { return nil }
	proxy := createNodeKeyTestNode(t, store, repo, NodeTypeProxy, nodeKeyTestURL("signed-group"))
	group, jobs, bandwidth := "rack-a", 4, 10_000
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{Group: &group, MaxJobs: &jobs, MaxBandwidthKbps: &bandwidth}, accept); err != nil {
		t.Fatal(err)
	}

	victim, more, unlimited, less := "rack-b", 8, 0, 5_000
	for _, input := range []UpdateNodeInput{
		{Group: &victim, MaxJobs: &more, MaxBandwidthKbps: &unlimited},
		{Group: new("not a group \x00"), MaxJobs: &more},
	} {
		node, _, err := store.Declare(ctx, proxy.ID, input)
		if err != nil {
			t.Fatal(err)
		}
		if node.Group == nil || *node.Group != group || *node.MaxJobs != jobs || *node.MaxBandwidthKbps != bandwidth || len(node.EnvManaged) != 0 {
			t.Fatalf("raising declaration: group %v, max_jobs %v, max_bandwidth_kbps %v, env_managed %v",
				node.Group, node.MaxJobs, node.MaxBandwidthKbps, node.EnvManaged)
		}
	}
	node, _, err := store.Declare(ctx, proxy.ID, UpdateNodeInput{MaxBandwidthKbps: &less, MaxJobs: &jobs})
	if err != nil || *node.MaxBandwidthKbps != less || *node.MaxJobs != jobs || len(node.EnvManaged) != 0 {
		t.Fatalf("lowering declaration: %+v, %v", node, err)
	}
	negative := -1
	if _, _, err := store.Declare(ctx, proxy.ID, UpdateNodeInput{MaxJobs: &negative}); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("a negative cap: %v, want ErrInvalidNodeInput", err)
	}

	// The administrator is never refused what the key declared.
	other, admin := "rack-c", 20
	if node, _, err = store.Update(ctx, proxy.ID, UpdateNodeInput{Group: &other, MaxJobs: &admin, MaxBandwidthKbps: &admin}, accept); err != nil ||
		*node.Group != other || *node.MaxBandwidthKbps != admin {
		t.Fatalf("administrator after signed declarations: %+v, %v", node, err)
	}
}

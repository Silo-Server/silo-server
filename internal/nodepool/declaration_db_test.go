package nodepool

import (
	"errors"
	"slices"
	"testing"
)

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
// administrator's address, public_url is not locked, the other fields apply
// (a cap the row took is locked), and the administrator can still change it.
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
			!slices.Equal(node.EnvManaged, []string{FieldMaxBandwidthKbps}) {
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

// A proxy's key cannot move its row into another group or raise its caps: a
// signed declaration drops group and lowers a cap but never raises one (0 is
// unlimited). A cap the row took is locked as a transcode node's fields are,
// so the administrator's raise is refused rather than undone by the proxy's
// next declaration a minute later; once the proxy stops declaring it, the
// administrator's change goes through. A cap the row did not take, and the
// group, are never locked.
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
	lowered := UpdateNodeInput{MaxBandwidthKbps: &less, MaxJobs: &jobs}
	node, _, err := store.Declare(ctx, proxy.ID, lowered)
	if err != nil || *node.MaxBandwidthKbps != less || *node.MaxJobs != jobs ||
		!slices.Equal(node.EnvManaged, []string{FieldMaxJobs, FieldMaxBandwidthKbps}) {
		t.Fatalf("lowering declaration: %+v, %v", node, err)
	}
	negative := -1
	if _, _, err := store.Declare(ctx, proxy.ID, UpdateNodeInput{MaxJobs: &negative}); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("a negative cap: %v, want ErrInvalidNodeInput", err)
	}

	// The administrator's raise of a cap the proxy declares is refused, not
	// saved and then undone by the next declaration; the group is not locked.
	other, admin := "rack-c", 20
	if _, _, err = store.Update(ctx, proxy.ID, UpdateNodeInput{MaxBandwidthKbps: &admin}, accept); !errors.Is(err, ErrEnvManagedField) {
		t.Fatalf("an administrator raising a declared cap: %v, want ErrEnvManagedField", err)
	}
	if node, _, err = store.Update(ctx, proxy.ID, UpdateNodeInput{Group: &other}, accept); err != nil || *node.Group != other {
		t.Fatalf("an administrator moving the group: %+v, %v", node, err)
	}
	if node, _, err = store.Declare(ctx, proxy.ID, lowered); err != nil || *node.MaxBandwidthKbps != less {
		t.Fatalf("the next declaration: %+v, %v", node, err)
	}

	// Once the proxy no longer declares its caps, they are the administrator's.
	if _, _, err = store.Declare(ctx, proxy.ID, UpdateNodeInput{}); err != nil {
		t.Fatal(err)
	}
	if node, _, err = store.Update(ctx, proxy.ID, UpdateNodeInput{MaxJobs: &admin, MaxBandwidthKbps: &admin}, accept); err != nil ||
		*node.MaxJobs != admin || *node.MaxBandwidthKbps != admin {
		t.Fatalf("administrator after the proxy stopped declaring: %+v, %v", node, err)
	}
}

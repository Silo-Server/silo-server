package nodepool

import (
	"context"
	"errors"
	"testing"
	"time"
)

func cleanupPairing(t *testing.T, s *PairingStore, repo *Repository, id string) {
	t.Cleanup(func() {
		ctx := context.Background()
		if p, err := s.Get(ctx, id); err == nil && p.NodeID != nil {
			_ = repo.Delete(ctx, *p.NodeID)
		}
		_, _ = s.pool.Exec(ctx, `DELETE FROM node_pairings WHERE id = $1`, id)
	})
}

// A pairing is the credential that adds a node with a key: one install claims
// it, a retry from that install gets the same node back, another install is
// refused, wrong secrets close it, and a pairing that closed while its Mac was
// being checked never enables the node.
func TestPairingRedeemAndConfirmDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	store, repo := NewPairingStore(pool, testDataCipher(t)), NewRepository(pool)
	now := time.Now()

	p, secret, err := store.Mint(ctx, MintPairingInput{CoreURL: "http://192.0.2.10:8090", Name: "pairing test",
		BinarySHA256: "ab"}, now)
	if err != nil {
		t.Fatal(err)
	}
	cleanupPairing(t, store, repo, p.ID)

	first, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-a", Port: 8100}, now)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	node, err := repo.GetByID(ctx, first.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Enabled || !IsPlaceholderURL(node.URL) || node.SourceAccess != SourceAccessCore || node.HWAccelOverride == nil || *node.HWAccelOverride != "videotoolbox" {
		t.Fatalf("redeemed node = enabled %v url %q source %q accel %v; want disabled, placeholder, core, videotoolbox",
			node.Enabled, node.URL, node.SourceAccess, node.HWAccelOverride)
	}

	retry, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-a", Port: 8101}, now)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retry.NodeID != first.NodeID || retry.NodeKey == first.NodeKey {
		t.Fatalf("retry gave node %d (key rotated %v), want node %d with a new key", retry.NodeID, retry.NodeKey != first.NodeKey, first.NodeID)
	}
	if _, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-b", Port: 8100}, now); !errors.Is(err, ErrPairingClaimed) {
		t.Fatalf("another install's redeem = %v, want ErrPairingClaimed", err)
	}
	// Still on its placeholder: neither the check nor an administrator enables it.
	if err := store.ConfirmAndEnable(ctx, p.ID, first.NodeID, VerifiedNode{}, now); !errors.Is(err, ErrPairingRedeemedAgain) {
		t.Fatalf("confirm on the placeholder URL = %v, want ErrPairingRedeemedAgain", err)
	}
	if _, err := repo.Update(ctx, first.NodeID, UpdateNodeInput{Enabled: new(true)}); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("enabling a node on its placeholder = %v, want ErrInvalidNodeInput", err)
	}

	if removed, err := store.Revoke(ctx, p.ID, now); err != nil || !removed {
		t.Fatalf("revoke = %v, %v; want its disabled node deleted", removed, err)
	}
	if err := store.ConfirmAndEnable(ctx, p.ID, first.NodeID, VerifiedNode{}, now); !errors.Is(err, ErrPairingClosed) {
		t.Fatalf("confirm after revoke = %v, want ErrPairingClosed", err)
	}
	if node, _ := repo.GetByID(ctx, first.NodeID); node != nil {
		t.Fatal("revoking a pairing left the node it created")
	}

	// Wrong secrets close a redeemed pairing after pairingMaxBadAttempts and
	// delete the node it created.
	q, qSecret, err := store.Mint(ctx, MintPairingInput{CoreURL: "http://192.0.2.10:8090", Name: "pairing test", BinarySHA256: "ab"}, now)
	if err != nil {
		t.Fatal(err)
	}
	cleanupPairing(t, store, repo, q.ID)
	qNode, err := store.Redeem(ctx, RedeemInput{ID: q.ID, Secret: qSecret, InstallID: "install-c", Port: 8100}, now)
	if err != nil {
		t.Fatal(err)
	}
	for i := range pairingMaxBadAttempts {
		_, err := store.Redeem(ctx, RedeemInput{ID: q.ID, Secret: "wrong", InstallID: "install-c", Port: 8100}, now)
		if !errors.Is(err, ErrPairingSecret) || PairingRevokedNode(err) != (i == pairingMaxBadAttempts-1) {
			t.Fatalf("bad attempt %d = %v, want ErrPairingSecret, revoking on the last", i+1, err)
		}
	}
	if got, _ := store.Get(ctx, q.ID); got == nil || got.State(now) != PairingRevoked {
		t.Fatalf("after %d wrong secrets the pairing is not revoked", pairingMaxBadAttempts)
	}
	if node, _ := repo.GetByID(ctx, qNode.NodeID); node != nil {
		t.Fatal("the wrong secrets that revoked a pairing left the node it created")
	}
}

// The address commit is refused when the node's key or address changed after
// the check, and a confirmation enables the node only at the URL its check
// reached: a check that raced either change proved nothing about the node the
// server would now send media work to.
func TestCommitAddressFencedDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	store, repo, admin := NewPairingStore(pool, testDataCipher(t)), NewRepository(pool), NewAdminConfigurationStore(pool)
	now := time.Now()
	p, secret, err := store.Mint(ctx, MintPairingInput{CoreURL: "http://192.0.2.10:8090", Name: "pairing test", BinarySHA256: "ab"}, now)
	if err != nil {
		t.Fatal(err)
	}
	cleanupPairing(t, store, repo, p.ID)
	redeem := func() int {
		t.Helper()
		redeemed, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-a", Port: 8100}, now)
		if err != nil {
			t.Fatal(err)
		}
		return redeemed.NodeID
	}
	nodeID := redeem()
	observe := func() (seen NodeAddress, keyCiphertext string) {
		t.Helper()
		mode, nodeURL, envManaged, err := store.NodeAddressMode(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		_, keyCiphertext, err = store.NodeCheckKey(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		return NodeAddress{Mode: mode, URL: nodeURL, EnvManagedURL: envManaged}, keyCiphertext
	}

	seen, staleKey := observe()
	redeem() // rotates the key
	checked := nodeKeyTestURL("paired")
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: nodeID, URL: checked, KeyCiphertext: staleKey, Seen: seen}, now); !errors.Is(err, ErrNodeKeyChanged) {
		t.Fatalf("commit with a stale key = %v, want ErrNodeKeyChanged", err)
	}
	seen, key := observe()
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: nodeID, URL: checked, KeyCiphertext: key, Seen: seen}, now); err != nil {
		t.Fatal(err)
	}

	// An administrator sets the URL while another check is in flight.
	seen, _ = observe()
	if err := repo.UpdateHealth(ctx, nodeID, checked, true, 0, 0, nil, nil); err != nil {
		t.Fatal(err)
	}
	noGuard := func(int64) error { return nil }
	sameURL := checked + "/"
	if node, _, err := admin.Update(ctx, nodeID, UpdateNodeInput{URL: &sameURL}, noGuard); err != nil || node.LastHealthCheck == nil {
		t.Fatalf("after an update that keeps the worker the node is %+v (%v), want its health check time kept", node, err)
	}
	if _, _, err := admin.Update(ctx, nodeID, UpdateNodeInput{URL: &checked}, noGuard); err != nil {
		t.Fatal(err)
	}
	adminURL := nodeKeyTestURL("paired-admin")
	// The old worker's job count must not pass for a report from the new one,
	// and the node stays in rotation until its first check.
	if node, _, err := admin.Update(ctx, nodeID, UpdateNodeInput{URL: &adminURL}, noGuard); err != nil || node.LastHealthCheck != nil || !node.Healthy {
		t.Fatalf("after the URL changed the node is %+v (%v), want it healthy with no health check time", node, err)
	}
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: nodeID, URL: nodeKeyTestURL("paired-late"), KeyCiphertext: key, Seen: seen}, now); !errors.Is(err, ErrNodeAddressChanged) {
		t.Fatalf("commit after the URL changed during the check = %v, want ErrNodeAddressChanged", err)
	}
	if err := store.ConfirmAndEnable(ctx, p.ID, nodeID, VerifiedNode{URL: checked, KeyCiphertext: key}, now); !errors.Is(err, ErrNodeAddressChanged) {
		t.Fatalf("confirm after the URL changed = %v, want ErrNodeAddressChanged", err)
	}
	if node, err := repo.GetByID(ctx, nodeID); err != nil || node.Enabled || node.URL != adminURL {
		t.Fatalf("after the refusals the node is %+v (%v), want disabled at the administrator's URL", node, err)
	}
	if err := store.ConfirmAndEnable(ctx, p.ID, nodeID, VerifiedNode{URL: adminURL, KeyCiphertext: key}, now); err != nil {
		t.Fatalf("confirm at the administrator's URL: %v", err)
	}
}

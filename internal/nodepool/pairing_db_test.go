package nodepool

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
// the check, and takes no URL another row already has. The server's own move
// and a URL the node declares keep an automatic node automatic; an
// administrator's URL pins it, so the address follow can't undo it, and a
// confirmation enables the node only at the URL its check reached.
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
	redeemed, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-a", Port: 8100}, now)
	if err != nil {
		t.Fatal(err)
	}
	address := func() NodeAddress {
		t.Helper()
		mode, nodeURL, envManaged, err := store.NodeAddressMode(ctx, redeemed.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		return NodeAddress{Mode: mode, URL: nodeURL, EnvManagedURL: envManaged}
	}
	seen := address()
	_, fence, err := store.NodeCheckKey(ctx, redeemed.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Redeem(ctx, RedeemInput{ID: p.ID, Secret: secret, InstallID: "install-a", Port: 8100}, now); err != nil {
		t.Fatal(err) // rotates the key
	}
	target := nodeKeyTestURL("paired")
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: redeemed.NodeID, URL: target, KeyCiphertext: fence, Seen: seen}, now); !errors.Is(err, ErrNodeKeyChanged) {
		t.Fatalf("commit with a stale key = %v, want ErrNodeKeyChanged", err)
	}
	holder := createNodeKeyTestNode(t, admin, repo, NodeTypeProxy, target)
	_, fence, _ = store.NodeCheckKey(ctx, redeemed.NodeID)
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: redeemed.NodeID, URL: holder.URL + "/", KeyCiphertext: fence, Seen: seen}, now); !errors.Is(err, ErrTranscodeNodeURLTaken) {
		t.Fatalf("commit onto a proxy's URL = %v, want ErrTranscodeNodeURLTaken", err)
	}

	checked := nodeKeyTestURL("paired-free")
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: redeemed.NodeID, URL: checked, KeyCiphertext: fence, Seen: seen}, now); err != nil {
		t.Fatal(err)
	}
	if got := address(); got.Mode != AddressModeAutomatic {
		t.Fatalf("after the server's move the address mode is %q, want %q", got.Mode, AddressModeAutomatic)
	}

	// The node declares a URL while a check is in flight: the declaration
	// leaves it automatic, and the check's commit no longer goes through.
	seen = address()
	declared := nodeKeyTestURL("paired-declared")
	if _, _, err := admin.Declare(ctx, redeemed.NodeID, UpdateNodeInput{URL: &declared}); err != nil {
		t.Fatal(err)
	}
	if got := address(); got != (NodeAddress{Mode: AddressModeAutomatic, URL: declared, EnvManagedURL: true}) {
		t.Fatalf("after the node's declaration the address is %+v, want automatic at %s", got, declared)
	}
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: redeemed.NodeID, URL: nodeKeyTestURL("paired-late"), KeyCiphertext: fence, Seen: seen}, now); !errors.Is(err, ErrNodeAddressChanged) {
		t.Fatalf("commit after the URL changed during the check = %v, want ErrNodeAddressChanged", err)
	}
	if _, _, err := admin.Declare(ctx, redeemed.NodeID, UpdateNodeInput{}); err != nil {
		t.Fatal(err) // the variable is removed: the URL is the administrator's again
	}
	// The node declares the URL it already has: only its management changes,
	// and a check in flight still doesn't commit over it.
	seen = address()
	if _, _, err := admin.Declare(ctx, redeemed.NodeID, UpdateNodeInput{URL: &seen.URL}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitAddress(ctx, AddressCommit{NodeID: redeemed.NodeID, URL: nodeKeyTestURL("paired-late2"), KeyCiphertext: fence, Seen: seen}, now); !errors.Is(err, ErrNodeAddressChanged) {
		t.Fatalf("commit after the URL became environment-managed = %v, want ErrNodeAddressChanged", err)
	}
	if _, _, err := admin.Declare(ctx, redeemed.NodeID, UpdateNodeInput{}); err != nil {
		t.Fatal(err)
	}

	adminURL := nodeKeyTestURL("paired-admin")
	if _, _, err := admin.Update(ctx, redeemed.NodeID, UpdateNodeInput{URL: &adminURL}, func(int64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := address(); got.Mode != AddressModePinned {
		t.Fatalf("after an administrator's URL the address mode is %q, want %q", got.Mode, AddressModePinned)
	}

	// The confirmation of the URL the check reached doesn't enable the node
	// at the administrator's URL nobody checked; one that reached that URL
	// does.
	if err := store.ConfirmAndEnable(ctx, p.ID, redeemed.NodeID, VerifiedNode{URL: checked, KeyCiphertext: fence}, now); !errors.Is(err, ErrNodeAddressChanged) {
		t.Fatalf("confirm after the URL changed = %v, want ErrNodeAddressChanged", err)
	}
	if node, err := repo.GetByID(ctx, redeemed.NodeID); err != nil || node.Enabled {
		t.Fatalf("a refused confirmation enabled the node (%v)", err)
	}
	if err := store.ConfirmAndEnable(ctx, p.ID, redeemed.NodeID, VerifiedNode{URL: adminURL, KeyCiphertext: fence}, now); err != nil {
		t.Fatalf("confirm at the administrator's URL: %v", err)
	}
	if node, err := repo.GetByID(ctx, redeemed.NodeID); err != nil || !node.Enabled {
		t.Fatalf("a confirmation at the node's URL left it disabled (%v)", err)
	}

	// Revoking a confirmed pairing changes nothing, also on a pool with one
	// connection, which the revoke itself holds.
	if removed, err := revokeOnOneConnection(t, p.ID, now); err != nil || removed {
		t.Fatalf("revoking a confirmed pairing = %v, %v; want nothing removed and no error", removed, err)
	}
}

// revokeOnOneConnection revokes pairing id through a pool of one connection,
// giving up after 10 seconds where the revoke waits for a second one.
func revokeOnOneConnection(t *testing.T, id string, now time.Time) (bool, error) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return NewPairingStore(pool, testDataCipher(t)).Revoke(ctx, id, now)
}

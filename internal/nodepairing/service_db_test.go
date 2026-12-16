package nodepairing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// staleKeys is a key registry that has not reloaded since a rotation.
type staleKeys struct{ key string }

func (k staleKeys) NodeKey(int) (string, error) { return k.key, nil }
func (staleKeys) Refresh(context.Context) error { return nil }

// An address check proves the key the commit is fenced on: after a rotation,
// a Mac still holding the old key cannot take the address, even while the
// key registry still holds that old key; the Mac holding the new one can.
func TestMoveToProvesTheKeyItCommitsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New([]byte("node-pairing-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	store, repo := nodepool.NewPairingStore(pool, cipher), nodepool.NewRepository(pool)
	now := time.Now()
	p, pairingSecret, err := store.Mint(ctx, nodepool.MintPairingInput{CoreURL: "http://192.0.2.10:8090", Name: "pairing test",
		BinarySHA256: "ab"}, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if got, err := store.Get(ctx, p.ID); err == nil && got.NodeID != nil {
			_ = repo.Delete(ctx, *got.NodeID)
		}
		_, _ = pool.Exec(ctx, `DELETE FROM node_pairings WHERE id = $1`, p.ID)
	})
	redeem := nodepool.RedeemInput{ID: p.ID, Secret: pairingSecret, InstallID: "install-a", Port: 8100}
	old, err := store.Redeem(ctx, redeem, now)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.Redeem(ctx, redeem, now) // rotates the key
	if err != nil {
		t.Fatal(err)
	}

	var answering atomic.Value
	answering.Store(old.NodeKey)
	mac := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proof, _ := nodeauth.IdentifyProof(answering.Load().(string), r.URL.Query().Get("c"), old.NodeID)
		_ = json.NewEncoder(w).Encode(map[string]any{"node_id": old.NodeID, "proof": proof})
	}))
	t.Cleanup(mac.Close)

	s := New(Options{Store: store, Checker: nodepool.NewAddressChecker(), Keys: staleKeys{key: old.NodeKey}})
	mode, placeholder, _, err := store.NodeAddressMode(ctx, old.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	seen := nodepool.NodeAddress{Mode: mode, URL: placeholder}
	if _, err := s.moveTo(ctx, old.NodeID, mac.URL, false, seen); !errors.Is(err, nodepool.ErrAddressNotThisNode) {
		t.Fatalf("move proved by the rotated-out key = %v, want ErrAddressNotThisNode", err)
	}
	if node, err := repo.GetByID(ctx, old.NodeID); err != nil || node.URL == mac.URL {
		t.Fatalf("node after the refused move = %v, %v; want it still on its placeholder", node, err)
	}

	answering.Store(current.NodeKey)
	if _, err := s.moveTo(ctx, old.NodeID, mac.URL, false, seen); err != nil {
		t.Fatalf("move proved by the current key = %v", err)
	}
	if node, err := repo.GetByID(ctx, old.NodeID); err != nil || node.URL != mac.URL {
		t.Fatalf("node after the move = %v, %v; want URL %s", node, err, mac.URL)
	}
}

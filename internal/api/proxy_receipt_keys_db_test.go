package api

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The playback handler the router builds checks a connection receipt a
// key-only proxy signed with its own key against that key in the node key
// registry: it is accepted for its account and device, a receipt under
// another key is refused, and without the registry every proxy-signed receipt
// is refused.
func TestPlaybackHandlerChecksProxyReceiptsWithTheKeyRegistryDB(t *testing.T) {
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
	repo := nodepool.NewRepository(pool)
	cipher, err := secret.New([]byte("proxy-wiring-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := repo.Create(ctx, nodepool.CreateNodeInput{Name: "receipt-proxy", Type: nodepool.NodeTypeProxy,
		URL: "http://receipt-proxy-" + strconv.FormatInt(time.Now().UnixNano(), 36)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), node.ID) })
	key, err := repo.IssueNodeKey(ctx, cipher, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	registry := nodepool.NewKeyRegistry(repo, cipher)
	if err := registry.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	const user, device = 7101, "tv-1"
	request := clientip.SetContext(apimw.SetClaims(context.Background(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "203.0.113.7")
	receipt := func(signingKey string) string {
		signed, err := streamtoken.SignNodeReceipt(streamtoken.Claims{
			PlayMethod: streamtoken.PlayMethodConnectionReceipt, UserID: user, DeviceID: device,
			Host: streamtoken.NodeReceiptKeyID(node.ID), ConnectionClass: streamtoken.ConnectionClassRegular,
		}, time.Minute, node.ID, signingKey)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	otherKey, err := nodepool.GenerateNodeKey(node.ID)
	if err != nil {
		t.Fatal(err)
	}
	report := func(deps Dependencies, signed string) error {
		h := handlers.NewPlaybackHandler(playback.NewSessionManager(0, 0))
		h.JWTSecret = deliveryTestSecret
		deps.wirePlaybackNodeAuth(h)
		return h.ReportPlaybackProbe(request, device, connectionstore.ProbeResult{Kbps: 20000, Bytes: 1 << 20, DurationMS: 400}, signed)
	}
	if err := report(Dependencies{NodeKeyRegistry: registry}, receipt(key)); err != nil {
		t.Fatalf("the proxy's own receipt was refused: %v", err)
	}
	if err := report(Dependencies{NodeKeyRegistry: registry}, receipt(otherKey)); !errors.Is(err, handlers.ErrProbeReceiptInvalid) {
		t.Fatalf("a receipt under another key = %v, want ErrProbeReceiptInvalid", err)
	}
	if err := report(Dependencies{}, receipt(key)); !errors.Is(err, handlers.ErrProbeReceiptInvalid) {
		t.Fatalf("without the key registry = %v, want ErrProbeReceiptInvalid", err)
	}
}

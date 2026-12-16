package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// A proxy's admin routes take a request signed with the proxy's own key, over
// the real credential registry, and never one signed with a transcode node's
// key. Every API server and proxy holds each transcode node's key, so a proxy
// that resolved a transcode node's row as its own (a shared URL, or the
// default name) must not accept that key as its own.
func TestProxyAdminAuthRefusesATranscodeRowsKeyDB(t *testing.T) {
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
	cipher, err := secret.New([]byte("proxy-admin-auth-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	create := func(nodeType string) *nodepool.Node {
		t.Helper()
		node, err := repo.Create(ctx, nodepool.CreateNodeInput{Name: "admin-auth-" + nodeType, Type: nodeType, URL: "http://admin-auth-" + nodeType + "-" + suffix})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), node.ID) })
		if _, err := repo.IssueNodeKey(ctx, cipher, node.ID); err != nil {
			t.Fatal(err)
		}
		return node
	}
	transcode, proxyNode := create(nodepool.NodeTypeTranscode), create(nodepool.NodeTypeProxy)
	registry := nodepool.NewKeyRegistry(repo, cipher)
	if err := registry.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	keys := registry.Keyring(func() string { return "the-shared-secret" })

	// boundTo is the verifier of a proxy that resolved row id as its own.
	boundTo := func(id int) adminAuth {
		return adminAuth{
			sharedSecret: func() string { return "the-shared-secret" },
			nodeRowID:    func() (int, bool) { return id, true },
			ownKeys:      registry,
		}
	}
	signedFor := func(node *nodepool.Node) *http.Request {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/admin/force-reload", nil)
		if err := nodeauth.SignWith(r, node.SignTarget(), node.URL, keys); err != nil {
			t.Fatal(err)
		}
		return r
	}

	if err := boundTo(proxyNode.ID).VerifyAdmin(signedFor(proxyNode)); err != nil {
		t.Fatalf("a proxy refused a request signed with its own key: %v", err)
	}
	if err := boundTo(transcode.ID).VerifyAdmin(signedFor(transcode)); err == nil {
		t.Fatal("a proxy bound to a transcode node's row accepted a request signed with that node's key")
	}
	if err := boundTo(proxyNode.ID).VerifyAdmin(signedFor(transcode)); err == nil {
		t.Fatal("a proxy accepted a request signed with a transcode node's key")
	}
}

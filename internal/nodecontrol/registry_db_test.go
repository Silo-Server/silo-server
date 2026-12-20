package nodecontrol

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// RequireNode over the real credential registry, as the API router mounts it:
// a disabled transcode node keeps its access, and a proxy row without a key,
// a transcode node without a key and a deleted node are refused. Once the
// proxy is issued a key it is admitted, and RequireNodeType keeps it and the
// transcode node to the routes for their own kind.
func TestRequireNodeWithTheCredentialRegistryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := t.Context()
	repo := nodepool.NewRepository(pool)
	cipher, err := secret.New([]byte("node-control-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	create := func(label, nodeType string) *nodepool.Node {
		t.Helper()
		node, err := repo.Create(ctx, nodepool.CreateNodeInput{Name: "control-" + label, Type: nodeType, URL: "http://control-" + label + "-" + suffix})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), node.ID) })
		return node
	}
	issue := func(node *nodepool.Node) string {
		t.Helper()
		key, err := repo.IssueNodeKey(ctx, cipher, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	disabled := create("disabled", nodepool.NodeTypeTranscode)
	disabledKey := issue(disabled)
	off := false
	if _, err := repo.Update(ctx, disabled.ID, nodepool.UpdateNodeInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	proxy := create("proxy", nodepool.NodeTypeProxy)
	keyless := create("keyless", nodepool.NodeTypeTranscode)
	deleted := create("deleted", nodepool.NodeTypeTranscode)
	deletedKey := issue(deleted)

	registry := nodepool.NewKeyRegistry(repo, cipher)
	if err := registry.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	if err := registry.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	handler := RequireNode(registry)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := NodeID(r.Context()); !ok {
			t.Error("no node id in the context")
		}
	}))
	serve := func(id int, key string) int {
		r := httptest.NewRequest(http.MethodGet, PathConfig, nil)
		nodeauthtest.SignFromNode(t, r, id, key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if got := serve(disabled.ID, disabledKey); got != http.StatusOK {
		t.Fatalf("disabled transcode node: %d, want 200", got)
	}
	for name, got := range map[string]int{
		"proxy row":      serve(proxy.ID, disabledKey),
		"keyless node":   serve(keyless.ID, disabledKey),
		"deleted node":   serve(deleted.ID, deletedKey),
		"wrong node key": serve(disabled.ID, deletedKey),
	} {
		if got != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, got)
		}
	}

	proxyKey := issue(proxy)
	if err := registry.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := serve(proxy.ID, proxyKey); got != http.StatusOK {
		t.Fatalf("proxy with a key: %d, want 200", got)
	}
	if got := serve(proxy.ID, disabledKey); got != http.StatusUnauthorized {
		t.Fatalf("proxy row signed with a transcode node's key: %d, want 401", got)
	}
	guarded := func(nodeType string, id int, key string) int {
		r := httptest.NewRequest(http.MethodGet, PathConfig, nil)
		nodeauthtest.SignFromNode(t, r, id, key)
		w := httptest.NewRecorder()
		RequireNode(registry)(RequireNodeType(registry, nodeType)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))).ServeHTTP(w, r)
		return w.Code
	}
	for name, tc := range map[string]struct{ got, want int }{
		"proxy on a transcode route":     {guarded(nodepool.NodeTypeTranscode, proxy.ID, proxyKey), http.StatusForbidden},
		"transcode on a proxy route":     {guarded(nodepool.NodeTypeProxy, disabled.ID, disabledKey), http.StatusForbidden},
		"proxy on a proxy route":         {guarded(nodepool.NodeTypeProxy, proxy.ID, proxyKey), http.StatusOK},
		"transcode on a transcode route": {guarded(nodepool.NodeTypeTranscode, disabled.ID, disabledKey), http.StatusOK},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %d, want %d", name, tc.got, tc.want)
		}
	}
}

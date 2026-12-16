package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

// A proxy's first key makes every API server sign for it with that key alone,
// and nothing takes a key off a row, so a running proxy whose build cannot
// verify with its own key is refused one. A proxy that says it can, and one
// that is not running yet, take a key; a transcode node is not asked.
func TestIssueAdminNodeKeyRefusesAProxyThatCannotVerifyWithIt(t *testing.T) {
	health := func(body string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()

	for _, tc := range []struct {
		name string
		node nodepool.Node
		want error
	}{
		{"older proxy build", nodepool.Node{Type: nodepool.NodeTypeProxy, URL: health(`{"status":"ok"}`)}, nodepool.ErrProxyKeyUnsupported},
		{"proxy that verifies with its key", nodepool.Node{Type: nodepool.NodeTypeProxy, URL: health(`{"status":"ok","node_key_auth":true}`)}, nil},
		{"proxy not running", nodepool.Node{Type: nodepool.NodeTypeProxy, URL: stopped.URL}, nil},
		{"transcode node", nodepool.Node{Type: nodepool.NodeTypeTranscode, URL: health(`{"status":"ok"}`)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.node.ID = 7
			handler := NewNodeHandler(&stubNodeRepository{node: &tc.node}, nil, nil, nil, nil, nil, nil)
			issued := 0
			handler.SetNodeKeyIssuance(func(context.Context, int) (string, error) {
				issued++
				return "the-key", nil
			})
			key, err := handler.IssueAdminNodeKey(t.Context(), 7)
			if !errors.Is(err, tc.want) || (tc.want == nil && (err != nil || key != "the-key" || issued != 1)) || (tc.want != nil && issued != 0) {
				t.Fatalf("IssueAdminNodeKey = %q, %v after %d issues; want error %v", key, err, issued, tc.want)
			}
		})
	}
}

// noProxyKey is a proxy's key source that holds no key yet.
type noProxyKey struct{}

func (noProxyKey) LoadedProxyKey(int) string { return "" }
func (noProxyKey) ReloadProxyKey(int) string { return "" }

// A current proxy that has not found its own row cannot look its key up, so
// it would refuse every call signed with a key issued to that row. Its health
// answer does not claim otherwise, and the issue route refuses it like an
// older build; once the proxy knows its row it is issued the key. This runs
// the real proxy listener, so the two sides cannot drift apart.
func TestIssueAdminNodeKeyRefusesAProxyThatHasNotFoundItsRow(t *testing.T) {
	watcher := nodeconfig.NewWatcher(nil, nil, nil, nodeconfig.BootstrapOverrides{})
	watcher.SetConfigForTest(&config.Config{})
	server := proxy.NewServer(watcher, nil)
	server.SetOwnNodeKeys(noProxyKey{})
	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)

	node := nodepool.Node{ID: 7, Type: nodepool.NodeTypeProxy, URL: listener.URL}
	handler := NewNodeHandler(&stubNodeRepository{node: &node}, nil, nil, nil, nil, nil, nil)
	issued := 0
	handler.SetNodeKeyIssuance(func(context.Context, int) (string, error) {
		issued++
		return "the-key", nil
	})

	if _, err := handler.IssueAdminNodeKey(t.Context(), 7); !errors.Is(err, nodepool.ErrProxyKeyUnsupported) || issued != 0 {
		t.Fatalf("a proxy that does not know its row: IssueAdminNodeKey = %v after %d issues; want it refused", err, issued)
	}
	watcher.PinNodeRow(7, listener.URL)
	if key, err := handler.IssueAdminNodeKey(t.Context(), 7); err != nil || key != "the-key" {
		t.Fatalf("the same proxy once it knows its row: IssueAdminNodeKey = %q, %v; want the key", key, err)
	}
}

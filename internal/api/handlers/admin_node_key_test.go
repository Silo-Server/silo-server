package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodepool"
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

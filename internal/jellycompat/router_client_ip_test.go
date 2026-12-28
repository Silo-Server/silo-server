package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// This listener validates the ingress token before it resolves the client, so
// a network access provider's viewers keep their own addresses when the
// trusted proxies leave out loopback.
func TestCompatRouterResolvesProviderClients(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	tokens := netaccess.NewRegistry()
	token, err := tokens.Issue(1, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	var client string
	router := NewRouter(Dependencies{Config: cfg, ClientIPResolver: clientip.NewResolver(nil), IngressTokens: tokens})
	router.Get("/zzclient", func(_ http.ResponseWriter, r *http.Request) { client = clientip.FromContext(r.Context()) })

	req := httptest.NewRequest(http.MethodGet, "/zzclient", nil)
	req.RemoteAddr = "127.0.0.1:4242"
	req.Header.Set("X-Forwarded-For", "100.64.0.9")
	req.Header.Set(netaccess.IngressTokenHeader, token)
	router.ServeHTTP(httptest.NewRecorder(), req)
	if client != "100.64.0.9" {
		t.Fatalf("client = %q, want the provider's viewer", client)
	}
}

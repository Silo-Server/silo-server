package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

type absMountFunc func(chi.Router)

func (f absMountFunc) Mount(r chi.Router) { f(r) }

// This listener validates the ingress token before it resolves the client, so
// a network access provider's viewers keep their own addresses when the
// trusted proxies leave out loopback.
func TestAudiobookshelfListenerResolvesProviderClients(t *testing.T) {
	tokens := netaccess.NewRegistry()
	token, err := tokens.Issue(1, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	var client string
	server := newAudiobookshelfListener("", absMountFunc(func(r chi.Router) {
		r.Get("/", func(_ http.ResponseWriter, r *http.Request) { client = clientip.FromContext(r.Context()) })
	}), nil, clientip.NewResolver(nil), tokens)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:4242"
	req.Header.Set("X-Forwarded-For", "100.64.0.9")
	req.Header.Set(netaccess.IngressTokenHeader, token)
	server.Handler.ServeHTTP(httptest.NewRecorder(), req)
	if client != "100.64.0.9" {
		t.Fatalf("client = %q, want the provider's viewer", client)
	}
}

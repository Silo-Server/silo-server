package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// With loopback left out of the trusted proxies, a network access provider's
// ingress token still makes its forwarded address and scheme count. Another
// process on loopback gets no such trust, token header or not.
func TestProviderForwardingSurvivesNarrowedTrustedProxies(t *testing.T) {
	broker := netaccess.NewBroker()
	token, err := broker.Issue(1, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := clientip.ParseCIDRs("172.16.0.0/12")
	if err != nil {
		t.Fatal(err)
	}
	var client, scheme string
	router := chi.NewRouter()
	useBaseMiddleware(router, Dependencies{ClientIPResolver: clientip.NewResolver(trusted), NetworkAccess: broker})
	router.Get("/", func(_ http.ResponseWriter, r *http.Request) {
		client, scheme = clientip.FromContext(r.Context()), clientip.RequestScheme(r)
	})
	for _, tc := range []struct {
		name, token    string
		status         int
		client, scheme string
	}{
		{"provider", token, http.StatusOK, "100.64.0.9", "https"},
		{"no token", "", http.StatusOK, "127.0.0.1", "http"},
		{"forged token", "forged", http.StatusForbidden, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, scheme = "", ""
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "127.0.0.1:4242"
			req.Header.Set("X-Forwarded-For", "100.64.0.9")
			req.Header.Set("X-Forwarded-Proto", "https")
			if tc.token != "" {
				req.Header.Set(netaccess.IngressTokenHeader, tc.token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status || client != tc.client || scheme != tc.scheme {
				t.Fatalf("got %d, client %q, scheme %q; want %d, %q, %q", rec.Code, client, scheme, tc.status, tc.client, tc.scheme)
			}
		})
	}
}

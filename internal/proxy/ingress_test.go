package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
)

func serveProxy(t *testing.T, server *Server, method, path, secret string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	if secret != "" {
		nodeauthtest.Sign(t, request, secret)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// No provider plugin runs beside a proxy, so the listener refuses any
// request carrying an ingress token and serves one without it.
func TestProxyListenerRefusesIngressTokens(t *testing.T) {
	server := newDownloadProxyServer(t, "secret")

	forged := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	forged.Header.Set(netaccess.IngressTokenHeader, "any-token")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, forged)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("ingress token: %d %s", recorder.Code, recorder.Body)
	}

	plain := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, plain)
	if recorder.Code != http.StatusOK {
		t.Fatalf("no ingress token: %d %s", recorder.Code, recorder.Body)
	}
}

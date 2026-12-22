package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopePatchWatchlist(t *testing.T) {
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/watchlist", nil)
	if !apiKeyScopesAllow([]string{auth.ScopeWatchWrite}, req) {
		t.Fatal("expected watch:write scope to allow PATCH /api/v2/watchlist")
	}
	for _, scope := range []string{auth.ScopeWatchRead, auth.ScopeCatalogRead, auth.ScopeRequests} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scope %q to deny PATCH /api/v2/watchlist", scope)
		}
	}
}

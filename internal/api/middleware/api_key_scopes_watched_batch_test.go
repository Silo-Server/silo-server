package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopePatchWatched(t *testing.T) {
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/watched", nil)
	if !apiKeyScopesAllow([]string{auth.ScopeWatchWrite}, req) {
		t.Fatal("expected watch:write scope to allow PATCH /api/v2/watched")
	}
	for _, scope := range []string{auth.ScopeWatchRead, auth.ScopeCatalogRead, auth.ScopeNotifications, auth.ScopeAdminMonitorRead} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scope %q to deny PATCH /api/v2/watched", scope)
		}
	}
}

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeDeniesPatchAllowedTitles(t *testing.T) {
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/profiles/p-child/allowed-titles", nil)
	for _, scope := range []string{
		auth.ScopeCatalogRead,
		auth.ScopeWatchRead,
		auth.ScopeWatchWrite,
		auth.ScopeNotifications,
		auth.ScopeAdminUsers,
	} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scoped API key %q to be denied PATCH /api/v2/profiles/{id}/allowed-titles", scope)
		}
	}
}

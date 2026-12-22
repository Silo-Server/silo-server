package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeDeniesPatchAdminCustomTags(t *testing.T) {
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/admin/items/custom-tags", nil)
	for _, scope := range []string{
		auth.ScopeAdminMonitorRead,
		auth.ScopeAdminCatalogPaths,
		auth.ScopeAdminOverlays,
		auth.ScopeAdminUsers,
		auth.ScopeCatalogRead,
		auth.ScopeWatchWrite,
	} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scoped API key %q to be denied PATCH /api/v2/admin/items/custom-tags", scope)
		}
	}
}

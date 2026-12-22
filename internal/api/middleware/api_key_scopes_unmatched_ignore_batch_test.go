package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeDeniesPatchUnmatchedItemsIgnore(t *testing.T) {
	req := httptest.NewRequest(http.MethodPatch, "/api/v2/libraries/unmatched-items/ignore", nil)
	for _, scope := range []string{
		auth.ScopeAdminMonitorRead,
		auth.ScopeAdminCatalogPaths,
		auth.ScopeAdminOverlays,
		auth.ScopeLibrariesRead,
		auth.ScopeWatchWrite,
	} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scoped API key %q to be denied PATCH /api/v2/libraries/unmatched-items/ignore", scope)
		}
	}
}

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeAdminCatalogLookup(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/catalog/items/lookup", nil)
	if !apiKeyScopesAllow([]string{auth.ScopeAdminMonitorRead}, req) {
		t.Fatal("admin:monitor:read should allow POST /api/v2/admin/catalog/items/lookup")
	}
	if !apiKeyScopesAllow([]string{auth.ScopeAdminCatalogPaths}, req) {
		t.Fatal("admin:catalog:paths should allow POST /api/v2/admin/catalog/items/lookup")
	}
	if apiKeyScopesAllow([]string{auth.ScopeCatalogRead}, req) {
		t.Fatal("catalog:read must not allow admin catalog lookup")
	}
}

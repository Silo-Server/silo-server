package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeCatalogItemsBatch(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v2/catalog/items/batch", nil)
	if !apiKeyScopesAllow([]string{auth.ScopeCatalogRead}, req) {
		t.Fatal("catalog:read should allow POST /api/v2/catalog/items/batch")
	}
	if apiKeyScopesAllow([]string{auth.ScopeWatchRead}, req) {
		t.Fatal("watch:read must not allow POST /api/v2/catalog/items/batch")
	}
	if apiKeyScopesAllow([]string{auth.ScopeWatchWrite}, req) {
		t.Fatal("watch:write must not allow POST /api/v2/catalog/items/batch")
	}
}

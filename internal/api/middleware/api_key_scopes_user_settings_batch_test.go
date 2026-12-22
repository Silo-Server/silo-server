package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopeDeniesBatchUserSettings(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "/api/v2/settings/values/batch", nil)
	for _, scope := range []string{
		auth.ScopeCatalogRead,
		auth.ScopeWatchRead,
		auth.ScopeWatchWrite,
		auth.ScopeNotifications,
		auth.ScopeRequests,
		auth.ScopeAdminMonitorRead,
		auth.ScopeAdminUsers,
	} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scoped API key %q to be denied PUT /api/v2/settings/values/batch", scope)
		}
	}
}

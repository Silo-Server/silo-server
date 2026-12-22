package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestAPIKeyScopePostNotificationsReadBatch(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v2/notifications/read", nil)
	if !apiKeyScopesAllow([]string{auth.ScopeNotifications}, req) {
		t.Fatal("expected notifications scope to allow POST /api/v2/notifications/read")
	}
	for _, scope := range []string{auth.ScopeWatchRead, auth.ScopeWatchWrite, auth.ScopeCatalogRead, auth.ScopeRequests} {
		if apiKeyScopesAllow([]string{scope}, req) {
			t.Fatalf("expected scope %q to deny POST /api/v2/notifications/read", scope)
		}
	}
}

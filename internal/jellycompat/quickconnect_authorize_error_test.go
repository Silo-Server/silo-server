package jellycompat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// A session refused for how it was opened (an origin this build doesn't
// know, say) is a refusal, not a server error.
func TestWriteAuthorizeErrorSessionNotAllowed(t *testing.T) {
	rec := httptest.NewRecorder()
	writeAuthorizeError(rec, fmt.Errorf("approving: %w", auth.ErrSessionNotAllowed))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}

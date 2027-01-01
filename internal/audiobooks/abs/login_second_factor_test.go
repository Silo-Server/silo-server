package abs

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// An account with two-step sign-in is told so: the error also matches "local
// password sign-in is off", which would send the person to the wrong place.
func TestLoginNamesTwoStepSignIn(t *testing.T) {
	r, h, _, _ := newLoginRateLimitTestRouter(t)
	h.deps.CredValidator = refusingValidator{err: auth.ErrSecondFactorUnsupported}
	rec := sendABSAuthRequest(r, http.MethodPost, "/login", `{"username":"a","password":"b"}`, "192.0.2.1:1", "", "")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "two-step sign-in") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

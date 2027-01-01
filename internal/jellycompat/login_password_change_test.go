package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// Sign-in policy refusals from external sign-in reach a Jellyfin client as a
// failed sign-in that names the reason; a provider that cannot answer is a
// 503, not a credentials failure.
func TestLoginErrorMapsExternalSignInRefusals(t *testing.T) {
	if status, code, message := mapLoginError(mapAuthError(auth.ErrProviderUnavailable)); status != http.StatusServiceUnavailable ||
		code != "ServiceUnavailable" || message == "" {
		t.Fatalf("provider unavailable = %d %q %q", status, code, message)
	}
	for _, err := range []error{auth.ErrLocalLoginDisabled, auth.ErrNotPermitted, auth.ErrEmailInUse,
		auth.ErrIdentityLinkedElsewhere, auth.ErrProviderPasswordExpired} {
		status, code, message := mapLoginError(mapAuthError(err))
		if status != http.StatusUnauthorized || code != "InvalidUsernameOrPassword" || message != err.Error() {
			t.Fatalf("%v = %d %q %q", err, status, code, message)
		}
	}
	// Two-step sign-in names the way in this client has, not "password
	// sign-in is off", which the error matches too.
	if status, _, message := mapLoginError(mapAuthError(auth.ErrSecondFactorUnsupported)); status != http.StatusUnauthorized ||
		!strings.Contains(message, "Quick Connect") {
		t.Fatalf("two-step sign-in = %d %q", status, message)
	}
	for _, err := range []error{&auth.FreshSecondFactorRequiredError{}, auth.ErrSecondFactorSessionRequired} {
		rec := httptest.NewRecorder()
		if writeAuthorizeError(rec, err); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "two-step sign-in") {
			t.Fatalf("approving Quick Connect = %d %s", rec.Code, rec.Body)
		}
	}
	if status, _, message := mapLoginError(mapAuthError(auth.ErrInvalidCredentials)); status != http.StatusUnauthorized ||
		message != invalidCredentialsMessage {
		t.Fatalf("invalid credentials = %d %q", status, message)
	}
}

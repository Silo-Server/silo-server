package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// errPolicyEvalTimeout is the error the viewer resolver returns when the scope
// policy runs out of its evaluation budget.
var errPolicyEvalTimeout = fmt.Errorf("resolve viewer scope policy: %w",
	fmt.Errorf("%w: %w after 100ms: %w", policy.ErrPolicyEvalFailed, policy.ErrPolicyEvalTimeout, context.DeadlineExceeded))

type recordingResolver struct{ got *access.ResolveInput }

func (s recordingResolver) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	*s.got = in
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, ProfileVerified: true}, nil
}

// An administrator viewing as an account opens its PIN-locked profiles
// without the PIN, as an API key does; the account holder's own session still
// has to prove it. The resolver then marks the scope PINVerificationSkipped,
// which household management refuses.
func TestViewerAccessSkipsProfilePINOnlyForExemptCredentials(t *testing.T) {
	admin := 1
	for name, tc := range map[string]struct {
		claims   auth.Claims
		wantSkip bool
	}{
		"own login session": {auth.Claims{UserID: 2, SessionID: "s", TokenType: auth.TokenTypeAccess}, false},
		"view-as session":   {auth.Claims{UserID: 2, SessionID: "s", TokenType: auth.TokenTypeAccess, ImpersonatorUserID: &admin}, true},
		"API key":           {auth.Claims{UserID: 2, TokenType: auth.TokenTypeAPIKey}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var got access.ResolveInput
			r := httptest.NewRequest(http.MethodGet, "/x", nil)
			r.Header.Set("X-Profile-Id", "locked")
			r = r.WithContext(SetClaims(r.Context(), &tc.claims))
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			NewViewerAccessMiddleware(recordingResolver{got: &got}).RequireViewerAccess(next).ServeHTTP(httptest.NewRecorder(), r)
			if got.ProfileID != "locked" || got.SkipPINVerification != tc.wantSkip {
				t.Fatalf("resolve input %+v, want profile locked with SkipPINVerification=%v", got, tc.wantSkip)
			}
		})
	}
}

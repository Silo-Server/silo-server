package auth

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// EnrollForTest signs user in with password and turns two-step sign-in on
// from that session. It serves the tests in auth_test, which import packages
// that import this one.
func EnrollForTest(t *testing.T, svc *Service, user *models.User, password string) {
	t.Helper()
	cipher, err := secret.New([]byte("second-factor-test-secret-0123456789ab"))
	if err != nil {
		t.Fatal(err)
	}
	factors := NewSecondFactors(svc, cipher)
	factors.enrollment = true
	svc.SetSecondFactors(factors)
	pair, _, err := svc.LoginWithSecondFactor(t.Context(), "", user.Username, password, "browser", "")
	if err != nil {
		t.Fatal(err)
	}
	claims := &Claims{UserID: user.ID, Role: user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	setup, err := factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	app := authenticator{env: &secondFactorEnv{now: time.Now()}, secret: setup.Secret}
	if _, err := factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)}); err != nil {
		t.Fatal(err)
	}
}

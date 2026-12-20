package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

func TestDeviceDecisionRevokedSessionResponse(t *testing.T) {
	t.Parallel()

	err := deviceDecisionError(auth.ErrSessionRevoked)
	if !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatal("device decision lost the revoked-session cause")
	}
	rec := httptest.NewRecorder()
	writeAPIError(rec, err)
	var body struct {
		Error string `json:"error"`
	}
	if rec.Code != http.StatusUnauthorized || json.NewDecoder(rec.Body).Decode(&body) != nil || body.Error != "unauthorized" {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
}

// A setup code's session gets its own code; every other origin keeps
// forbidden. Both keep the cause, so errors.Is(err, ErrSessionNotAllowed)
// still holds.
func TestDeviceDecisionSetupCodeSessionCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		code string
	}{
		{auth.ErrSetupCodeSessionNotAllowed, SetupCodeSessionNotAllowedCode},
		{auth.ErrSessionNotAllowed, "forbidden"},
	} {
		got := deviceDecisionError(tc.err)
		if got.Status != http.StatusForbidden || got.Code != tc.code || !errors.Is(got, auth.ErrSessionNotAllowed) {
			t.Errorf("%v: %d %q", tc.err, got.Status, got.Code)
		}
	}
}

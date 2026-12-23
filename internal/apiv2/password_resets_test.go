package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/passwordreset"
)

type fakePasswordResets struct {
	// policy is the server's password policy; the zero value is the default.
	policy    auth.PasswordPolicy
	caps      passwordreset.Capabilities
	issued    *passwordreset.IssueInput
	completed int
	// Self-service reset: whether it is on and deliverable, and the logins
	// requested so far.
	selfEnabled, selfConfigured bool
	requested                   []string
}

func fixturePasswordResets() *fakePasswordResets {
	return &fakePasswordResets{caps: passwordreset.Capabilities{Link: true, Email: true}, selfEnabled: true, selfConfigured: true}
}

func (f *fakePasswordResets) PasswordResetSelfService(context.Context) (bool, bool, error) {
	return f.selfEnabled, f.selfConfigured, nil
}

func (f *fakePasswordResets) RequestPasswordReset(_ context.Context, login string) error {
	switch {
	case !f.selfConfigured:
		return passwordreset.ErrSelfServiceNotConfigured
	case !f.selfEnabled:
		return passwordreset.ErrSelfServiceDisabled
	}
	f.requested = append(f.requested, login)
	return nil
}

func (f *fakePasswordResets) PasswordResetCapabilities(context.Context) passwordreset.Capabilities {
	return f.caps
}

func (f *fakePasswordResets) IssuePasswordReset(_ context.Context, in passwordreset.IssueInput) (*passwordreset.IssueResult, error) {
	f.issued = &in
	result := &passwordreset.IssueResult{ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}
	if in.Delivery == passwordreset.DeliveryLink {
		result.URL = "https://server.example.invalid/reset-password#synthetic-token"
		return result, nil
	}
	result.EmailSent = true
	return result, nil
}

func (f *fakePasswordResets) LookupPasswordReset(_ context.Context, token string) (*passwordreset.LookupResult, error) {
	if token != "live" && token != "sign-in-required" {
		return nil, passwordreset.ErrNotFound
	}
	return &passwordreset.LookupResult{Username: "reset-user", ServerName: "Server", ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
}

func (f *fakePasswordResets) CompletePasswordReset(_ context.Context, token, password, _, _ string) (handlers.PasswordResetCompletionView, error) {
	if token != "live" && token != "sign-in-required" {
		return handlers.PasswordResetCompletionView{}, passwordreset.ErrNotFound
	}
	if err := f.policy.Check(password); err != nil {
		return handlers.PasswordResetCompletionView{}, err
	}
	f.completed++
	view := handlers.PasswordResetCompletionView{Username: "reset-user"}
	if token == "sign-in-required" {
		return view, passwordreset.ErrSessionStart
	}
	view.Tokens = &handlers.TokenPairView{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresIn: 3600, User: handlers.UserView{ID: 3, Username: "reset-user", Role: models.RoleUser, CreatedAt: fixtureAccountCreatedAt}}
	return view, nil
}

func passwordResetTestHandler(f *fakePasswordResets) http.Handler {
	d := requestDeps(fixtureRequests())
	d.PasswordResets = f
	return NewHandler(d)
}

func TestRequestPasswordResetAnswersAlike(t *testing.T) {
	f := fixturePasswordResets()
	h := passwordResetTestHandler(f)
	path := Prefix + "/password-resets"

	// Whatever the login names, the answer is the same empty 202; the service
	// decides in the background whether anything is sent.
	for _, login := range []string{"alice", "nobody@example.test"} {
		r := do(t, h, http.MethodPost, path, `{"login":"`+login+`"}`, nil)
		if r.Code != http.StatusAccepted || strings.TrimSpace(r.Body.String()) != "" {
			t.Fatal(login, r.Code, r.Body.String())
		}
	}
	if len(f.requested) != 2 || f.requested[0] != "alice" || f.requested[1] != "nobody@example.test" {
		t.Fatalf("requested %q", f.requested)
	}
	requireProblem(t, do(t, h, http.MethodPost, path, `{"login":""}`, nil), TypeValidationFailed)

	f.selfEnabled = false
	requireProblem(t, do(t, h, http.MethodPost, path, `{"login":"alice"}`, nil), TypeCapabilityDisabled)
	f.selfConfigured = false
	requireProblem(t, do(t, h, http.MethodPost, path, `{"login":"alice"}`, nil), TypeCapabilityNotConfigured)
	if len(f.requested) != 2 {
		t.Fatalf("refused requests reached the service: %q", f.requested)
	}
}

func TestTemporaryPasswordSessionIsConfined(t *testing.T) {
	h := NewHandler(pilotDeps(nil, nil))
	restricted := bearer(temporaryPasswordToken)
	r := do(t, h, http.MethodGet, Prefix+"/profiles", "", restricted)
	requireProblem(t, r, TypePasswordChangeRequired)
	if r.Code != http.StatusForbidden {
		t.Fatal(r.Code)
	}
	if me := do(t, h, http.MethodGet, Prefix+"/account/me", "", restricted); me.Code != http.StatusOK {
		t.Fatal(me.Code, me.Body.String())
	}
}

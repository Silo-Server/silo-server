package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// approvalRefusal answers every device approval with err, as the device
// service does for a session that may not approve.
type approvalRefusal struct {
	fakeDevices
	err error
}

func (f approvalRefusal) ApproveDeviceLogin(context.Context, auth.DeviceLoginLookupInput, int) (handlers.DeviceLoginDecision, error) {
	return handlers.DeviceLoginDecision{}, f.err
}

func (f approvalRefusal) ApproveDeviceHandoff(context.Context, auth.DeviceLoginLookupInput, int, string) (handlers.DeviceLoginDecision, error) {
	return handlers.DeviceLoginDecision{}, f.err
}

// A session a setup code opened is refused with its own problem type, so an
// app can say "sign in another way"; every other refusal keeps
// permission_denied: another origin's, and a handoff with no verified
// profile.
func TestSetupCodeSessionRefusalsHaveTheirOwnType(t *testing.T) {
	setupCode := &handlers.APIError{Status: http.StatusForbidden, Code: handlers.SetupCodeSessionNotAllowedCode, Message: handlers.SetupCodeSessionNotAllowedDetail}
	deviceLogin := &handlers.APIError{Status: http.StatusForbidden, Code: "forbidden", Message: handlers.SessionNotAllowedDetail}
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	for _, tc := range []struct {
		name string
		err  error
		want ProblemType
	}{
		{"a setup code's session", setupCode, TypeSetupCodeSessionNotAllowed},
		{"a device sign-in's session", deviceLogin, TypePermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := pilotDeps(nil, nil)
			deps.Devices = approvalRefusal{fakeDevices: fixtureDevices(), err: tc.err}
			h := newTestHandler(t, deps)
			requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/approve", `{"token":"br-pending"}`, bearer(memberToken)), tc.want)
			requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/approve-handoff", `{"token":"br-remote"}`, owner), tc.want)
		})
	}
	// No verified profile for the handoff, as the device service refuses it
	// (handlers.AuthHandler.ApproveDeviceHandoff): still permission_denied.
	noProfile := &handlers.APIError{Status: http.StatusForbidden, Code: "profile_required", Message: "An active verified profile is required"}
	deps := pilotDeps(nil, nil)
	deps.Devices = approvalRefusal{fakeDevices: fixtureDevices(), err: noProfile}
	requireProblem(t, do(t, newTestHandler(t, deps), http.MethodPost, "/api/v2/auth/device/approve-handoff", `{"token":"br-remote"}`, owner), TypePermissionDenied)

	// Credentials: creating an API key.
	for _, tc := range []struct {
		name string
		err  error
		want ProblemType
	}{
		{"a setup code's session", auth.ErrSetupCodeSessionNotAllowed, TypeSetupCodeSessionNotAllowed},
		{"another app's or a demo session", auth.ErrSessionNotAllowed, TypePermissionDenied},
	} {
		t.Run("API key, "+tc.name, func(t *testing.T) {
			deps := appKeyDeps(&fakeAppKeys{enabled: true, credentialErr: tc.err})
			deps.PersonalAPIKeys = handlers.NewAPIKeyHandler(&scopeCatalogStore{})
			requireProblem(t, do(t, NewHandler(deps), http.MethodPost, Prefix+"/api-keys", `{"label":"Tool"}`, with(bearer(adminToken), "X-Profile-Id", "p-primary")), tc.want)
		})
	}

	// App keys: issuing a code.
	keys := &fakeAppKeys{enabled: true, existingOnly: true, appCodeErr: auth.ErrSetupCodeSessionNotAllowed}
	requireProblem(t, do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken)), TypeSetupCodeSessionNotAllowed)
}

package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// busyAvatarLockMessage is what the avatar service says when another write on
// the same account holds its lock.
const busyAvatarLockMessage = "The server is busy; try again in a moment"

// busyAvatarLock is the error the avatar service returns in that case.
func busyAvatarLock() *handlers.APIError {
	return &handlers.APIError{Status: http.StatusServiceUnavailable, Code: "service_unavailable", Message: busyAvatarLockMessage, RetryAfter: 30}
}

// busyProfiles answers every avatar-lock route with the busy error.
type busyProfiles struct{ *fakeProfiles }

func (busyProfiles) UploadAvatar(context.Context, handlers.ProfileAvatarUpload) (handlers.ProfileView, error) {
	return handlers.ProfileView{}, busyAvatarLock()
}

func (busyProfiles) DeleteAvatar(context.Context, handlers.ProfileAvatarDeleteCommand) (handlers.ProfileView, error) {
	return handlers.ProfileView{}, busyAvatarLock()
}

func (busyProfiles) UpdateProfile(context.Context, handlers.ProfileUpdateCommand) (handlers.ProfileView, error) {
	return handlers.ProfileView{}, busyAvatarLock()
}

func (busyProfiles) DeleteProfile(context.Context, handlers.ProfileDeleteCommand) error {
	return busyAvatarLock()
}

// busyAccounts answers the account delete with the busy error.
type busyAccounts struct{ *fakeAdminAccounts }

func (busyAccounts) DeleteAdminAccount(context.Context, int, int64, int64) error {
	return busyAvatarLock()
}

// A busy avatar lock is a retryable 503 on every route that takes it: the
// native and admin avatar uploads and clears, a profile update that sets the
// avatar, profile deletes, and the account delete.
func TestAvatarLockBusyAnswersRetryAfter(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = busyAccounts{fixtureAdminAccounts()}
	deps.Profiles = busyProfiles{&fakeProfiles{view: fixtureProfileView(), avatarStore: true}}
	h := NewHandler(deps)

	form, formType := avatarForm("image/png", "png-bytes")
	member := bearer(memberToken)
	for _, tc := range []struct {
		name, method, path, body string
		headers                  map[string]string
	}{
		{"uploadProfileAvatar", http.MethodPut, "/api/v2/profiles/p-owner/avatar", form, with(member, "Content-Type", formType)},
		{"uploadAdminUserProfileAvatar", http.MethodPut, adminProfilesBase + "/p-owner/avatar", form, with(actingRequestAdmin, "Content-Type", formType)},
		{"deleteProfileAvatar", http.MethodDelete, "/api/v2/profiles/p-owner/avatar", "", member},
		{"deleteAdminUserProfileAvatar", http.MethodDelete, adminProfilesBase + "/p-owner/avatar", "", actingRequestAdmin},
		{"updateProfile", http.MethodPatch, "/api/v2/profiles/p-owner", `{"avatar":"preset:farm-cow"}`, member},
		{"updateAdminUserProfile", http.MethodPatch, adminProfilesBase + "/p-owner", `{"avatar":"preset:farm-cow"}`, actingRequestAdmin},
		{"deleteProfile", http.MethodDelete, "/api/v2/profiles/p-owner", "", member},
		{"deleteAdminUserProfile", http.MethodDelete, adminProfilesBase + "/p-owner", "", actingRequestAdmin},
		{"deleteAdminUser", http.MethodDelete, Prefix + "/admin/users/7", "", with(actingRequestAdmin, "If-Match", "*")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, tc.method, tc.path, tc.body, tc.headers)
			problem := requireProblem(t, rec, TypeDependencyUnavailable)
			if got := rec.Header().Get("Retry-After"); got != "30" {
				t.Errorf("Retry-After = %q, want 30", got)
			}
			if problem.Detail != busyAvatarLockMessage {
				t.Errorf("detail = %q, want %q", problem.Detail, busyAvatarLockMessage)
			}
		})
	}
}

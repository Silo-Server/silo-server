package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminAccounts struct {
	snapshot           handlers.AdminAccountView
	create             auth.CreateAccountInput
	update             models.UpdateUserInput
	writes             int
	allowImpersonation bool
	err                error
	transferredTo      int
	transferErr        error
}

func fixtureAdminAccounts() *fakeAdminAccounts {
	return &fakeAdminAccounts{snapshot: handlers.AdminAccountView{User: handlers.AdminUserView{ID: 7, Username: "sample", Email: "sample@example.test", Role: "user", Enabled: true, MaxProfiles: 5, EffectivePolicy: handlers.EffectivePolicyView{MaxProfiles: 5}, CreatedAt: fixedTime(), UpdatedAt: fixedTime()}, Revision: 10, GroupRevision: 3}}
}
func (*fakeAdminAccounts) AdminAccountCapabilities() (bool, bool) { return true, true }
func (f *fakeAdminAccounts) GetAdminAccount(context.Context, int) (handlers.AdminAccountView, error) {
	return f.snapshot, f.err
}
func (f *fakeAdminAccounts) CreateAdminAccount(_ context.Context, in auth.CreateAccountInput) (int, error) {
	f.create = in
	f.writes++
	return 7, f.err
}
func (f *fakeAdminAccounts) UpdateAdminAccount(_ context.Context, _ int, rev, group int64, in models.UpdateUserInput) (int64, error) {
	f.update = in
	f.writes++
	f.snapshot.Revision++
	return f.snapshot.Revision, nil
}

// fixtureLastBreakGlassID is the account the fakes treat as the last
// usable break-glass admin while local password sign-in is off.
const fixtureLastBreakGlassID = 8

func (f *fakeAdminAccounts) DeleteAdminAccount(_ context.Context, id int, rev, group int64) error {
	if id == fixtureLastBreakGlassID {
		return &handlers.APIError{Status: http.StatusConflict, Code: "break_glass_required", Message: "Local password sign-in is off, and this is the last break-glass admin that can still sign in with a password"}
	}
	f.writes++
	return nil
}
func (f *fakeAdminAccounts) TransferAdminOwnership(_ context.Context, id int) error {
	f.transferredTo = id
	return f.transferErr
}
func (f *fakeAdminAccounts) ImpersonateAdminAccount(context.Context, int, string, string) (handlers.TokenPairView, error) {
	if f.err != nil {
		return handlers.TokenPairView{}, f.err
	}
	if f.allowImpersonation {
		return handlers.TokenPairView{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresIn: 3600, User: handlers.UserView{ID: 7, Username: "sample", Role: "user"}}, nil
	}
	return handlers.TokenPairView{}, auth.ErrImpersonationNotAllowed
}
func (*fakeAdminAccounts) ListAdminAccountProfiles(context.Context, int) ([]handlers.AdminProfileView, error) {
	seen := fixedTime()
	return []handlers.AdminProfileView{
		{ID: "profile-1", Name: "Parent", Avatar: "preset:farm-pig", AvatarURL: "/profile-avatars/farm-pig.png", AvatarSource: "preset", HasPIN: true, IsPrimary: true, LastSeenAt: &seen},
		{ID: "profile-2", Name: "Guest", AvatarSource: "none", IsChild: true},
	}, nil
}

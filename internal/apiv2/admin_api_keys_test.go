package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminAPIKeys struct {
	row        handlers.APIKeyConfiguration
	guard      auth.APIKeyPrecondition
	writes     int
	after      *auth.APIKeyPageKey
	createUser int
	err        error
}

func fixtureAdminAPIKeys() *fakeAdminAPIKeys {
	return &fakeAdminAPIKeys{row: handlers.APIKeyConfiguration{ID: 7, UserID: 2, Label: "Automation", KeyPrefix: "sa_12345678", RateTier: adminAPIKeyStandardTier, Scopes: []string{}, CreatedAt: fixedTime(), Revision: 11}}
}
func (f *fakeAdminAPIKeys) GetAdminAPIKey(context.Context, int64) (*handlers.APIKeyConfiguration, error) {
	row := f.row
	return &row, f.err
}
func (f *fakeAdminAPIKeys) ListAdminAPIKeysPage(_ context.Context, after *auth.APIKeyPageKey, _ int) ([]handlers.AdminAPIKeyListItem, bool, error) {
	f.after = after
	row := f.row
	return []handlers.AdminAPIKeyListItem{{APIKeyListItem: handlers.APIKeyListItem{APIKeyConfiguration: row, LastUsedAt: new(fixedTime())}, Username: "owner"}}, after == nil, f.err
}
func (f *fakeAdminAPIKeys) CreateAdminAPIKey(_ context.Context, user int, label string, scopes []string) (*models.APIKey, error) {
	f.createUser = user
	f.writes++
	return &models.APIKey{ID: 8, UserID: user, Label: label, Scopes: scopes, Key: "creation-secret", RateTier: adminAPIKeyStandardTier, CreatedAt: fixedTime()}, f.err
}
func (f *fakeAdminAPIKeys) UpdateAdminAPIKeyTier(_ context.Context, _ int64, tier string, guard auth.APIKeyPrecondition) (*handlers.APIKeyConfiguration, error) {
	panic("unused")
}
func (f *fakeAdminAPIKeys) DeleteAdminAPIKey(_ context.Context, _ int64, guard auth.APIKeyPrecondition) error {
	f.guard = guard
	f.writes++
	return f.err
}

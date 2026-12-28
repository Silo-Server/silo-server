package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeAPIKeyStore records what the handler asked to store.
type fakeAPIKeyStore struct {
	createdScopes []string
	created       bool
}

func (s *fakeAPIKeyStore) Create(_ context.Context, userID int, label string, scopes []string) (*models.APIKey, error) {
	s.created = true
	s.createdScopes = scopes
	return &models.APIKey{ID: 1, UserID: userID, Label: label, Key: "sa_generated", RateTier: "standard", Scopes: scopes}, nil
}

func (s *fakeAPIKeyStore) CreateAsActor(ctx context.Context, _, userID int, label string, scopes []string) (*models.APIKey, error) {
	return s.Create(ctx, userID, label, scopes)
}

func (s *fakeAPIKeyStore) ListByUser(context.Context, int) ([]*models.APIKeyMetadataWithUsage, error) {
	return nil, nil
}

func (s *fakeAPIKeyStore) ListByUserAdmin(context.Context, int) ([]*models.APIKeyMetadataWithUsage, error) {
	return nil, nil
}

func (s *fakeAPIKeyStore) ListAll(context.Context) ([]*models.APIKeyMetadataWithUser, error) {
	return nil, nil
}

func (s *fakeAPIKeyStore) Delete(context.Context, int64, int) error   { return nil }
func (s *fakeAPIKeyStore) DeleteByAdmin(context.Context, int64) error { return nil }
func (s *fakeAPIKeyStore) UpdateTier(context.Context, int64, string) error {
	return nil
}

func (s *fakeAPIKeyStore) GetMetadataByID(context.Context, int64) (*models.APIKeyMetadata, error) {
	return nil, auth.ErrAPIKeyNotFound
}
func (s *fakeAPIKeyStore) ListAllPage(context.Context, *auth.APIKeyPageKey, int) ([]*models.APIKeyMetadataWithUser, bool, error) {
	return nil, false, nil
}
func (s *fakeAPIKeyStore) UpdateTierConditional(context.Context, int64, string, auth.APIKeyPrecondition) (*models.APIKeyMetadata, error) {
	return nil, auth.ErrAPIKeyNotFound
}
func (s *fakeAPIKeyStore) DeleteByAdminConditional(context.Context, int64, auth.APIKeyPrecondition) error {
	return auth.ErrAPIKeyNotFound
}

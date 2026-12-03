package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// APIKeyLookup finds a Silo API key by its full bearer. *auth.APIKeyRepository
// satisfies it.
type APIKeyLookup interface {
	GetByKey(ctx context.Context, key string) (*models.APIKey, error)
}

// ABSAPIKeyAuthenticator implements abs.APIKeyAuthenticator with Silo's API
// keys. Only an unscoped account key signs in: scopes name native routes
// only, so a scoped or profile-bound key is refused, as on the
// Jellyfin-compatible surface. The key acts as its account's primary profile,
// as an account key does on the native API, without that profile's PIN.
// Every request reads the key and account again, so revoking the key or
// disabling the account takes effect at once.
type ABSAPIKeyAuthenticator struct {
	Keys APIKeyLookup
	Pool *pgxpool.Pool
	// LastUsed records each key's use, throttled; nil records nothing.
	LastUsed *auth.APIKeyLastUsedTracker
}

var _ abs.APIKeyAuthenticator = (*ABSAPIKeyAuthenticator)(nil)

// AuthenticateAPIKey implements abs.APIKeyAuthenticator.
func (a *ABSAPIKeyAuthenticator) AuthenticateAPIKey(ctx context.Context, key string) (abs.Principal, error) {
	apiKey, err := a.Keys.GetByKey(ctx, key)
	if errors.Is(err, auth.ErrAPIKeyNotFound) {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	if err != nil {
		return abs.Principal{}, fmt.Errorf("abs api key: look up key: %w", err)
	}
	if apiKey == nil || apiKey.UserID <= 0 || len(apiKey.Scopes) > 0 || apiKey.ProfileID != "" {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	var (
		enabled bool
		profile *string
	)
	err = a.Pool.QueryRow(ctx, `
		SELECT u.enabled,
		       (SELECT id FROM user_profiles WHERE user_id = u.id
		        ORDER BY is_primary DESC, created_at, id LIMIT 1)
		FROM users u WHERE u.id = $1`, apiKey.UserID,
	).Scan(&enabled, &profile)
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	if err != nil {
		return abs.Principal{}, fmt.Errorf("abs api key: read account %d: %w", apiKey.UserID, err)
	}
	if !enabled {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	a.LastUsed.Touch(apiKey.ID)
	principal := abs.Principal{UserID: strconv.Itoa(apiKey.UserID), APIKeyID: apiKey.ID}
	if profile != nil {
		principal.ProfileID = *profile
	}
	return principal, nil
}

package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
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
	Keys   APIKeyLookup
	Pool   *pgxpool.Pool
	Stores userstore.UserStoreProvider
	// LastUsed records each key's use, throttled; nil records nothing.
	LastUsed *auth.APIKeyLastUsedTracker
}

var _ abs.APIKeyAuthenticator = (*ABSAPIKeyAuthenticator)(nil)

// storesUsePool reports whether stores keeps every account's profiles in pool's
// shared user_profiles table (Postgres backend), vs a separate backend such as
// per-user SQLite files.
func storesUsePool(stores userstore.UserStoreProvider, pool *pgxpool.Pool) bool {
	if stores == nil {
		return true
	}
	shared, ok := stores.(interface{ StoresAccountsIn(*pgxpool.Pool) bool })
	return ok && shared.StoresAccountsIn(pool)
}

// primaryProfileFromProvider returns the primary profile ID of uid from stores,
// ordered identically to the Postgres query (is_primary DESC, created_at, id).
func primaryProfileFromProvider(ctx context.Context, stores userstore.UserStoreProvider, uid int) (string, error) {
	store, err := stores.ForUser(ctx, uid)
	if err != nil {
		return "", fmt.Errorf("open user store: %w", err)
	}
	profiles, err := store.ListProfiles(ctx)
	if err != nil {
		return "", fmt.Errorf("list profiles: %w", err)
	}
	if len(profiles) == 0 {
		return "", nil
	}
	ordered := slices.Clone(profiles)
	slices.SortStableFunc(ordered, func(a, b userstore.Profile) int {
		if a.IsPrimary != b.IsPrimary {
			if a.IsPrimary {
				return -1
			}
			return 1
		}
		if a.CreatedAt != b.CreatedAt {
			return strings.Compare(a.CreatedAt, b.CreatedAt)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return ordered[0].ID, nil
}

func parseProfileCreatedAt(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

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
	if storesUsePool(a.Stores, a.Pool) {
		err = a.Pool.QueryRow(ctx, `
			SELECT u.enabled,
			       (SELECT id FROM user_profiles WHERE user_id = u.id
			        ORDER BY is_primary DESC, created_at, id LIMIT 1)
			FROM users u WHERE u.id = $1`, apiKey.UserID,
		).Scan(&enabled, &profile)
	} else {
		err = a.Pool.QueryRow(ctx, `SELECT u.enabled FROM users u WHERE u.id = $1`, apiKey.UserID).Scan(&enabled)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	if err != nil {
		return abs.Principal{}, fmt.Errorf("abs api key: read account %d: %w", apiKey.UserID, err)
	}
	if !enabled {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	principal := abs.Principal{UserID: strconv.Itoa(apiKey.UserID), APIKeyID: apiKey.ID}
	if storesUsePool(a.Stores, a.Pool) {
		if profile != nil {
			principal.ProfileID = *profile
		}
	} else {
		pid, perr := primaryProfileFromProvider(ctx, a.Stores, apiKey.UserID)
		if perr != nil {
			return abs.Principal{}, fmt.Errorf("abs api key: read profile %d: %w", apiKey.UserID, perr)
		}
		principal.ProfileID = pid
	}
	a.LastUsed.Touch(apiKey.ID)
	return principal, nil
}

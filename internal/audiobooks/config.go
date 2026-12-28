package audiobooks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// The token lifetimes are Audiobookshelf 2.38's defaults (TokenManager):
// clients refresh the access token when it expires.
const (
	absJWTSecretKey      = "audiobooks.abs.jwt_secret"
	absDefaultAccessTTL  = time.Hour
	absDefaultRefreshTTL = 30 * 24 * time.Hour
)

// ABSSettingsStore is the server_settings surface the ABS handler needs. The
// encrypting settings decorator satisfies it in production, so the ABS JWT
// secret (a SensitiveSettingKey) rests as ciphertext.
type ABSSettingsStore interface {
	Get(ctx context.Context, key string) (string, error)
	// SetIfAbsent writes only when the key has no value yet, reporting whether
	// this call stored it.
	SetIfAbsent(ctx context.Context, key, value string) (bool, error)
}

// ABSConfigProvider implements abs.ConfigProvider using silo's server_settings
// table. The ABS JWT secret is generated once, by the first server that needs
// it, and shared by every server of the deployment.
type ABSConfigProvider struct {
	Settings ABSSettingsStore

	// secretCache holds the stored secret so we only hit the DB once per
	// process lifetime. Protected by mu.
	mu          sync.Mutex
	secretCache []byte
}

var _ abs.ConfigProvider = (*ABSConfigProvider)(nil)

// JWTSecret returns the HMAC-SHA256 signing key for ABS JWTs, generating and
// storing one (as hex, under "audiobooks.abs.jwt_secret") when none is stored.
// Servers that start on a new database can each generate a key, but only the
// first write lands and every server returns the stored one. A key that can't
// be stored is never returned: no other server would accept its tokens, and
// neither would this one after a restart.
func (c *ABSConfigProvider) JWTSecret(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.secretCache) > 0 {
		return c.secretCache, nil
	}

	stored, err := c.Settings.Get(ctx, absJWTSecretKey)
	if err != nil {
		return nil, fmt.Errorf("abs_config: read jwt secret: %w", err)
	}
	if stored == "" {
		generated := make([]byte, 32)
		if _, err := rand.Read(generated); err != nil {
			return nil, fmt.Errorf("abs_config: generate jwt secret: %w", err)
		}
		if _, err := c.Settings.SetIfAbsent(ctx, absJWTSecretKey, hex.EncodeToString(generated)); err != nil {
			return nil, fmt.Errorf("abs_config: store jwt secret: %w", err)
		}
		stored, err = c.Settings.Get(ctx, absJWTSecretKey)
		if err != nil {
			return nil, fmt.Errorf("abs_config: read jwt secret back: %w", err)
		}
		if stored == "" {
			return nil, errors.New("abs_config: jwt secret is still empty after storing one")
		}
	}
	secret, err := hex.DecodeString(stored)
	if err != nil {
		return nil, fmt.Errorf("abs_config: decode jwt secret: %w", err)
	}
	c.secretCache = secret
	return c.secretCache, nil
}

// AccessTTL returns the default access token lifetime.
// Returns 0 to signal "use built-in default" when no override is set.
func (c *ABSConfigProvider) AccessTTL(_ context.Context) (time.Duration, error) {
	return absDefaultAccessTTL, nil
}

// RefreshTTL returns the default refresh token lifetime.
func (c *ABSConfigProvider) RefreshTTL(_ context.Context) (time.Duration, error) {
	return absDefaultRefreshTTL, nil
}

// StandaloneLoginEnabled reports whether body-creds login is permitted.
// We default to true; an operator can set "audiobooks.abs.login_disabled"
// to "true" in server_settings to gate it off. A failed settings read is
// returned rather than treated as enabled, so the operator's gate cannot be
// bypassed by a database error.
func (c *ABSConfigProvider) StandaloneLoginEnabled(ctx context.Context) (bool, error) {
	disabled, err := c.Settings.Get(ctx, "audiobooks.abs.login_disabled")
	if err != nil {
		return false, fmt.Errorf("abs_config: read login_disabled: %w", err)
	}
	return disabled != "true", nil
}

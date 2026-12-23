package auth

import (
	"errors"
	"testing"
)

// A person can't unlink their only provider account while they hold keys
// and have no password: keys don't count as a way in there (unlinking
// revokes the keys bound to it, and local keys need local passwords).
func TestUnlinkOnlyProviderWithKeysRefusedDB(t *testing.T) {
	env := newKeyEnv(t, "unlinkkeys")
	ctx := t.Context()
	env.enrollFromProvider(t)
	if err := NewIdentityService(env.pool).UnlinkOwn(ctx, env.user.ID, env.identityID); !errors.Is(err, ErrLastSignInMethod) {
		t.Fatalf("unlinking the only provider account = %v, want ErrLastSignInMethod", err)
	}
}

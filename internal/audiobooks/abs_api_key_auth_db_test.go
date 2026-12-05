package audiobooks

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// TestABSAPIKeySignsInAsThePrimaryProfileDB: an unscoped API key signs in as
// its account's primary profile (no profile while the account has none),
// and a scoped key, a key of a disabled account, and an unknown key are
// refused. Catches a key acting as another household profile or a scoped key
// escaping its allowlist on the Audiobookshelf-compatible listener.
func TestABSAPIKeySignsInAsThePrimaryProfileDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	keys := auth.NewAPIKeyRepository(pool)
	authenticator := &ABSAPIKeyAuthenticator{Keys: keys, Pool: pool}
	unscoped, err := keys.Create(ctx, user.ID, "abs", nil)
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := keys.Create(ctx, user.ID, "abs scoped", []string{"watch:read"})
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(key string) (abs.Principal, error) { return authenticator.AuthenticateAPIKey(ctx, key) }

	if p, err := signIn(unscoped.Key); err != nil || p != (abs.Principal{UserID: strconv.Itoa(user.ID), APIKeyID: unscoped.ID}) {
		t.Fatalf("no profiles: principal %+v, err %v; want the account without a profile", p, err)
	}

	// The member is created first, so only is_primary picks the parent.
	member, parent := uuid.NewString(), uuid.NewString()
	for i, p := range []struct {
		id      string
		primary bool
	}{{member, false}, {parent, true}} {
		if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name, is_primary, created_at) VALUES ($1, $2, $3, $4, $5)`,
			p.id, user.ID, p.id[:8], p.primary, time.Now().Add(time.Duration(i-2)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := signIn(unscoped.Key); err != nil || p.ProfileID != parent {
		t.Fatalf("with profiles: principal %+v, err %v; want the primary profile %s", p, err, parent)
	}

	if _, err := signIn(scoped.Key); !errors.Is(err, abs.ErrAPIKeyRefused) {
		t.Fatalf("scoped key: err %v, want refused", err)
	}
	if _, err := signIn("sa_" + uuid.NewString()); !errors.Is(err, abs.ErrAPIKeyRefused) {
		t.Fatalf("unknown key: err %v, want refused", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET enabled = false WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := signIn(unscoped.Key); !errors.Is(err, abs.ErrAPIKeyRefused) {
		t.Fatalf("disabled account: err %v, want refused", err)
	}
}

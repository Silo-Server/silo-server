package audiobooks

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// adminTestAccount creates an account with role, cleaned up after the test.
func adminTestAccount(t *testing.T, pool *pgxpool.Pool, users *auth.UserRepository, role, email string) *models.User {
	t.Helper()
	name := "absadmin-" + uuid.NewString()[:12]
	if email == "" {
		email = name + "@example.test"
	}
	user, err := users.Create(t.Context(), models.CreateUserInput{Username: name, Email: email, Password: absTestPassword, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	return user
}

// TestABSAdminAPIKeysDB: API keys report which ones this listener accepts,
// and minting or deleting one follows the Owner rules.
func TestABSAdminAPIKeysDB(t *testing.T) {
	pool, users, member := absTestAccount(t)
	ctx := t.Context()
	store := &ABSAccountAdminStore{Pool: pool, Keys: auth.NewAPIKeyRepository(pool), Users: users}
	// API keys: an unscoped account key is usable here, a scoped one is not;
	// an admin other than the Owner may not delete another admin's key.
	admin := adminTestAccount(t, pool, users, models.RoleAdmin, "")
	otherAdmin := adminTestAccount(t, pool, users, models.RoleAdmin, "")
	minted, secret, err := store.CreateAPIKey(ctx, strconv.Itoa(admin.ID), strconv.Itoa(member.ID), "abs key")
	if err != nil || secret == "" || !minted.Usable || minted.UserID != strconv.Itoa(member.ID) {
		t.Fatalf("create = %+v, %v", minted, err)
	}
	scoped, err := store.Keys.Create(ctx, member.ID, "scoped", []string{"watch:read"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetAPIKey(ctx, strconv.FormatInt(scoped.ID, 10)); err != nil || got.Usable {
		t.Fatalf("scoped key = %+v, %v; want not usable here", got, err)
	}
	if _, _, err := store.CreateAPIKey(ctx, strconv.Itoa(admin.ID), strconv.Itoa(otherAdmin.ID), "x"); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("minting another admin's key: err %v, want forbidden", err)
	}
	theirs, err := store.Keys.Create(ctx, otherAdmin.ID, "theirs", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), strconv.FormatInt(theirs.ID, 10)); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("deleting another admin's key: err %v, want forbidden", err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), minted.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), minted.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("deleting it again: err %v, want not found", err)
	}

	// An administrator with two-step sign-in cannot prove its second step
	// here, so this surface mints them nothing, for anybody.
	stepped := adminTestAccount(t, pool, users, models.RoleAdmin, "")
	if _, err := pool.Exec(ctx, `INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, stepped.ID); err != nil {
		t.Fatal(err)
	}
	for _, target := range []int{stepped.ID, member.ID} {
		if _, secret, err := store.CreateAPIKey(ctx, strconv.Itoa(stepped.ID), strconv.Itoa(target), "x"); !errors.Is(err, abs.ErrAdminSecondFactor) || secret != "" {
			t.Fatalf("an enrolled administrator minting for %d: %v", target, err)
		}
	}

	// Minting re-checks the request's own sign-in in its transaction: the
	// admin's access token, or the API key it used, revoked after the
	// request authenticated refuses the key.
	jti := "abs-key-mint-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, device_id) VALUES ($1, $2, 'test')`, admin.ID, absTokenHash(jti)); err != nil {
		t.Fatal(err)
	}
	adminKey, err := store.Keys.Create(ctx, admin.ID, "admin key", nil)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(check func(context.Context, pgx.Tx) error) error {
		_, err := store.Keys.CreateAsActor(auth.WithCredentialCheck(ctx, check), admin.ID, member.ID, "rechecked", nil)
		return err
	}
	if err := mint(absCredentialLive(jti, 0)); err != nil {
		t.Fatalf("minting with a live token: %v", err)
	}
	if err := mint(absCredentialLive("", adminKey.ID)); err != nil {
		t.Fatalf("minting with a live key: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE abs_sessions SET revoked_at = now() WHERE token_hash = $1`, absTokenHash(jti)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM api_keys WHERE id = $1`, adminKey.ID); err != nil {
		t.Fatal(err)
	}
	if err := mint(absCredentialLive(jti, 0)); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("minting with a revoked token: err %v, want revoked", err)
	}
	if err := mint(absCredentialLive("", adminKey.ID)); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("minting with a deleted key: err %v, want revoked", err)
	}
}

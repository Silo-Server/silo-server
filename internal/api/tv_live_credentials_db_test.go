package api

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLiveCredentialsFollowTheKeyDB pins the check a live session started
// with an API key is held to: good while the key's row exists, is its
// account's and the account is enabled.
func TestLiveCredentialsFollowTheKeyDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	stamp := time.Now().UnixNano()
	userID, keyID := int(stamp%1_000_000_000)+1_000_000_000, stamp
	if _, err := tx.Exec(ctx, `INSERT INTO users (id, role) VALUES ($1, 'user')`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO api_keys (id, user_id, label, key_hash, revision) VALUES ($1, $2, 'live', $3, 1)`, keyID, userID, fmt.Sprintf("%064x", stamp)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(t.Context(), `DELETE FROM users WHERE id = $1`, userID) })

	credentials := liveCredentials{pool}
	for name, want := range map[string]struct {
		user int
		key  int64
		ok   bool
	}{"the key of its account": {userID, keyID, true}, "another account's key": {userID + 1, keyID, false}, "a key that does not exist": {userID, keyID + 1, false}} {
		if got, err := credentials.APIKeyActive(ctx, want.user, want.key); err != nil || got != want.ok {
			t.Errorf("%s: active %t, %v; want %t", name, got, err, want.ok)
		}
	}
	for _, enabled := range []bool{false, true} {
		if _, err := pool.Exec(ctx, `UPDATE users SET enabled = $2 WHERE id = $1`, userID, enabled); err != nil {
			t.Fatal(err)
		}
		if got, err := credentials.APIKeyActive(ctx, userID, keyID); err != nil || got != enabled {
			t.Errorf("with its account enabled %t: active %t, %v", enabled, got, err)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM api_keys WHERE id = $1`, keyID); err != nil {
		t.Fatal(err)
	}
	if got, err := credentials.APIKeyActive(ctx, userID, keyID); err != nil || got {
		t.Errorf("after the key was deleted: active %t, %v", got, err)
	}
}

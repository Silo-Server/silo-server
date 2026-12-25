// Package pgstoretest gives other packages' tests a real user store: the
// PostgreSQL one, on the database SILO_TEST_DATABASE_URL names.
package pgstoretest

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Pool connects to the test database, or skips the test when
// SILO_TEST_DATABASE_URL is not set.
func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Account adds an account and returns its ID and its user store. The account
// and everything in it are deleted when the test ends.
func Account(t *testing.T, pool *pgxpool.Pool) (int, userstore.UserStore) {
	t.Helper()
	var userID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		"store-"+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatalf("add account: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("delete account: %v", err)
		}
	})
	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), userID)
	if err != nil {
		t.Fatalf("open user store: %v", err)
	}
	return userID, store
}

// New returns the user store of a new account with the named profiles, each
// named after its ID. See Pool and Account.
func New(t *testing.T, profileIDs ...string) userstore.UserStore {
	t.Helper()
	_, store := Account(t, Pool(t))
	for _, id := range profileIDs {
		if err := store.CreateProfile(t.Context(), userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatalf("create profile %s: %v", id, err)
		}
	}
	return store
}

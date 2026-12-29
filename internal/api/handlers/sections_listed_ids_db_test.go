package handlers

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// insertTestUser adds a non-admin account whose own library list is libraryIDs
// and removes it when the test ends, before the libraries it names.
func insertTestUser(t *testing.T, pool *pgxpool.Pool, name string, libraryIDs []int) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(t.Context(),
		`INSERT INTO users (username, email, password_hash, role, library_ids) VALUES ($1, $2, 'x', 'user', $3) RETURNING id`,
		name, name+"@example.invalid", libraryIDs,
	).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

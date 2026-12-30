package tasks

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// An address where someone's second step succeeded is personal data that
// serves nothing after 30 days, and an account that is no longer used never
// clears its own.
func TestLoginSessionCleanupForgetsOldSecondStepAddressesDB(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), `WITH person AS (
			INSERT INTO users (username, email, password_hash, role, enabled) VALUES ('person', 'person@example.invalid', 'x', 'user', true) RETURNING id)
		INSERT INTO auth_second_factor_addresses (user_id, address, last_used_at)
		SELECT id, a.address, now() - a.age FROM person, (VALUES
			('192.0.2.10', interval '29 days'), ('192.0.2.11', interval '31 days')) AS a(address, age)`); err != nil {
		t.Fatal(err)
	}
	if err := NewAuthSessionCleanupTask(auth.NewSessionRepository(pool)).Execute(t.Context(), noopProgressReporter{}); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(t.Context(), `SELECT address FROM auth_second_factor_addresses`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []string{"192.0.2.10"}) {
		t.Fatalf("addresses left = %v, want only the one used 29 days ago", left)
	}
}

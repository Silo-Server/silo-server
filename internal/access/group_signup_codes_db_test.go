package access

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A group stays while a signup code names it, even a disabled, used-up code:
// losing it would send the code's next signups to the default group.
func TestDeleteGroupUsedBySignupCodesDB(t *testing.T) {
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
	name := fmt.Sprintf("signup-code-group-%d", time.Now().UnixNano())
	var group int64
	var creator int
	if err := pool.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, name).Scan(&group); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1, 'x', 'admin') RETURNING id`, name).Scan(&creator); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = pool.Exec(cleanup, `DELETE FROM invite_codes WHERE created_by = $1`, creator)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, creator)
		_, _ = pool.Exec(cleanup, `DELETE FROM access_groups WHERE id = $1`, group)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO invite_codes (code, label, max_uses, use_count, enabled, created_by, access_group_id)
		VALUES ($1::text || '-a', 'Guests', 1, 1, false, $2, $3), ($1::text || '-b', '', 1, 1, false, $2, $3)`, name, creator, group); err != nil {
		t.Fatal(err)
	}
	store := NewGroupStore(pool)
	for label, remove := range map[string]func(context.Context, int64, GroupPrecondition) error{
		"conditional": store.DeleteConditional, "moving members": store.DeleteMovingMembers,
	} {
		used, ok := errors.AsType[*GroupUsedBySignupCodesError](remove(ctx, group, GroupPrecondition{Any: true}))
		if !ok || used.Total != 2 || !slices.Equal(used.Codes, []string{name + "-b", "Guests"}) {
			t.Fatalf("%s delete = %+v, want refused for both codes", label, used)
		}
	}
	// A code saved after the check: only the foreign key sees it.
	_, err = pool.Exec(ctx, `DELETE FROM access_groups WHERE id = $1`, group)
	if _, ok := errors.AsType[*GroupUsedBySignupCodesError](signupCodeGroupError(err)); !ok {
		t.Fatalf("foreign key refusal = %v, want it typed", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE invite_codes SET access_group_id = NULL WHERE created_by = $1`, creator); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMovingMembers(ctx, group, GroupPrecondition{Any: true}); err != nil {
		t.Fatalf("delete with no code left = %v", err)
	}
}

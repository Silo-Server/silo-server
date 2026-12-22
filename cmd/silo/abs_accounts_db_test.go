package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

const absAdminTestPassword = "correct horse battery"

// absAdminTestAccount creates an admin account, cleaned up after the test.
func absAdminTestAccount(t *testing.T, pool *pgxpool.Pool, users *auth.UserRepository) *models.User {
	t.Helper()
	name := "absadmin-" + uuid.NewString()[:12]
	user, err := users.Create(t.Context(), models.CreateUserInput{Username: name, Email: name + "@example.test", Password: absAdminTestPassword, Role: models.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	return user
}

// TestABSAccountManagerAppliesAccountRulesDB: accounts the user routes create
// get a default profile and a placeholder email, start disabled when asked,
// and take library and download changes; an admin other than the Owner may
// neither grant the admin role nor delete another admin.
func TestABSAccountManagerAppliesAccountRulesDB(t *testing.T) {
	pool := multinodeTestPool(t)
	ctx := t.Context()
	users := auth.NewUserRepository(pool)
	admin := absAdminTestAccount(t, pool, users)
	otherAdmin := absAdminTestAccount(t, pool, users)
	accounts := handlers.NewAdminHandler(users, pool, pgstore.NewPostgresProvider(pool))
	accounts.AccessGroups = access.NewGroupStore(pool)
	m := &absAccountManager{admin: accounts, pool: pool}
	actor := strconv.Itoa(admin.ID)

	name := fmt.Sprintf("absnew-%d", time.Now().UnixNano())
	id, err := m.CreateAccount(ctx, actor, abs.NewAccount{Username: name, Password: absAdminTestPassword, Disabled: true, LibraryIDs: []int{}})
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(id)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, uid) })
	var (
		enabled  bool
		email    string
		profiles int
	)
	if err := pool.QueryRow(ctx, `SELECT enabled, email::text, (SELECT COUNT(*) FROM user_profiles WHERE user_id = u.id AND is_primary AND name = $2)
		FROM users u WHERE id = $1`, uid, name).Scan(&enabled, &email, &profiles); err != nil {
		t.Fatal(err)
	}
	if enabled || profiles != 1 || len(email) < 8 || email[len(email)-8:] != ".invalid" {
		t.Fatalf("new account: enabled %v, email %q, primary profiles named after it %d", enabled, email, profiles)
	}
	if _, err := m.CreateAccount(ctx, actor, abs.NewAccount{Username: name, Password: absAdminTestPassword}); !errors.Is(err, abs.ErrUsernameTaken) {
		t.Fatalf("taken username: err %v", err)
	}

	no := false
	err = m.UpdateAccount(ctx, actor, id, abs.AccountChanges{
		DownloadAllowed: &no,
		Libraries:       func(current []int) ([]int, bool) { return []int{}, current == nil || len(current) > 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	var download *bool
	var libraries []int
	if err := pool.QueryRow(ctx, `SELECT download_allowed, library_ids FROM users WHERE id = $1`, uid).Scan(&download, &libraries); err != nil {
		t.Fatal(err)
	}
	if download == nil || *download || libraries == nil || len(libraries) != 0 {
		t.Fatalf("after update: download %v, libraries %v; want no downloads and no libraries", download, libraries)
	}

	if _, err := m.CreateAccount(ctx, actor, abs.NewAccount{Username: name + "-admin", Password: absAdminTestPassword, Admin: true}); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("granting admin: err %v, want forbidden", err)
	}
	if err := m.DeleteAccount(ctx, actor, strconv.Itoa(otherAdmin.ID)); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("deleting another admin: err %v, want forbidden", err)
	}
	if err := m.DeleteAccount(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	if _, err := users.GetByID(ctx, uid); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("deleted account still there: %v", err)
	}
}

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

// TestABSAccountEmailNeedsSecondFactorDB: an Audiobookshelf sign-in cannot
// prove a second step, so an administrator with two-step sign-in moves no
// other account's email address there. Every other change still goes through.
func TestABSAccountEmailNeedsSecondFactorDB(t *testing.T) {
	pool := multinodeTestPool(t)
	ctx := t.Context()
	users := auth.NewUserRepository(pool)
	admin := absAdminTestAccount(t, pool, users)
	name := "absmember-" + uuid.NewString()[:12]
	member, err := users.Create(ctx, models.CreateUserInput{Username: name, Email: name + "@example.test", Password: absAdminTestPassword, Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, member.ID) })
	accounts := handlers.NewAdminHandler(users, pool, pgstore.NewPostgresProvider(pool))
	accounts.AccessGroups = access.NewGroupStore(pool)
	m := &absAccountManager{admin: accounts, pool: pool}
	move := func(user *models.User, prefix string) error {
		email := prefix + user.Email
		return m.UpdateAccount(ctx, strconv.Itoa(admin.ID), strconv.Itoa(user.ID), abs.AccountChanges{Email: &email})
	}
	if err := move(member, "a-"); err != nil {
		t.Fatalf("an administrator without two-step sign-in: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := move(member, "b-"); !errors.Is(err, abs.ErrAdminSecondFactor) {
		t.Fatalf("an enrolled administrator: %v, want the two-step refusal", err)
	}
	if after, err := users.GetByID(ctx, member.ID); err != nil || after.Email != "a-"+member.Email {
		t.Fatalf("after the refusal: %+v, %v", after, err)
	}
	no := false
	if err := m.UpdateAccount(ctx, strconv.Itoa(admin.ID), strconv.Itoa(member.ID), abs.AccountChanges{DownloadAllowed: &no}); err != nil {
		t.Fatalf("another change: %v", err)
	}
	if err := move(admin, "own-"); err != nil {
		t.Fatalf("the administrator's own address: %v", err)
	}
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

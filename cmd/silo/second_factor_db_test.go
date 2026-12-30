package main

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// An Audiobookshelf sign-in cannot prove a second step, so an Owner with
// two-step sign-in makes nobody an administrator there. Its own database: it
// moves the server's ownership.
func TestABSAdministratorNeedsSecondFactorDB(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users := auth.NewUserRepository(pool)
	account := func(name, role string) *models.User {
		t.Helper()
		user, err := users.Create(t.Context(), models.CreateUserInput{Username: name, Email: name + "@example.test", Password: absAdminTestPassword, Role: role})
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	owner, member := account("owner", models.RoleAdmin), account("member", models.RoleUser)
	for _, sql := range []string{
		`UPDATE users SET is_owner = true WHERE id = $1`,
		`INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`,
	} {
		if _, err := pool.Exec(t.Context(), sql, owner.ID); err != nil {
			t.Fatal(err)
		}
	}
	accounts := handlers.NewAdminHandler(users, pool, pgstore.NewPostgresProvider(pool))
	accounts.AccessGroups = access.NewGroupStore(pool)
	m := &absAccountManager{admin: accounts, pool: pool}
	actor, yes := strconv.Itoa(owner.ID), true

	if _, err := m.CreateAccount(t.Context(), actor, abs.NewAccount{Username: "second", Password: absAdminTestPassword, Admin: true}); !errors.Is(err, abs.ErrAdminSecondFactor) {
		t.Errorf("creating an administrator: %v, want the two-step refusal", err)
	}
	if err := m.UpdateAccount(t.Context(), actor, strconv.Itoa(member.ID), abs.AccountChanges{Admin: &yes}); !errors.Is(err, abs.ErrAdminSecondFactor) {
		t.Errorf("making an account an administrator: %v, want the two-step refusal", err)
	}
	if _, err := m.CreateAccount(t.Context(), actor, abs.NewAccount{Username: "reader", Password: absAdminTestPassword}); err != nil {
		t.Errorf("creating a member: %v", err)
	}
	var admins int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM users WHERE role = 'admin'`).Scan(&admins); err != nil || admins != 1 {
		t.Errorf("%d administrators, %v; want the Owner alone", admins, err)
	}
}

// After a reset the command says how the account really signs in.
func TestResetSecondFactorCommandSaysHowToSignInDB(t *testing.T) {
	dsn := dbtest.Own(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Setenv("DATABASE_URL", dsn)
	users := auth.NewUserRepository(pool)
	for _, tc := range []struct {
		name, setup, want string
		serverOff         bool
	}{
		{name: "password", setup: `SELECT $1::bigint`, want: "It signs in with its password alone."},
		{name: "directory", setup: `UPDATE users SET local_password_login_enabled = false WHERE id = $1`, want: "It has no Silo password"},
		{name: "server-off", setup: `SELECT $1::bigint`, serverOff: true, want: "Local password sign-in is off on this server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, err := users.Create(t.Context(), models.CreateUserInput{Username: tc.name, Email: tc.name + "@example.test", Password: absAdminTestPassword, Role: models.RoleUser})
			if err != nil {
				t.Fatal(err)
			}
			for _, sql := range []string{tc.setup, `INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`} {
				if _, err := pool.Exec(t.Context(), sql, user.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.serverOff {
				if _, err := pool.Exec(t.Context(), `INSERT INTO server_settings (key, value) VALUES ('auth.local_password_login', 'false')
					ON CONFLICT (key) DO UPDATE SET value = excluded.value`); err != nil {
					t.Fatal(err)
				}
			}
			var out strings.Builder
			if err := runAuthCommand(t.Context(), []string{"second-factor", "reset", "-env=", "-user", tc.name}, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "Two-step sign-in is off for "+tc.name) || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("printed %q, want %q", out.String(), tc.want)
			}
		})
	}
}

package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A signup joins the access group its code names when it is redeemed, and the
// default group when the code names none.
func TestSignupJoinsInviteCodeGroupDB(t *testing.T) {
	env := newExternalSignInEnv(t)
	ctx := t.Context()
	t.Cleanup(saveSettings(t, env.pool, "signup.enabled"))
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "true")
	env.setSetting(t, "signup.enabled", "true")
	creator := env.localAccount(t, "code-owner", models.RoleAdmin)
	group := func(label string) int64 {
		t.Helper()
		var id int64
		if err := env.pool.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, env.name(label)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	guests, family := group("guests"), group("family")
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = env.pool.Exec(cleanup, `DELETE FROM invite_codes WHERE created_by = $1`, creator.ID)
		_, _ = env.pool.Exec(cleanup, `DELETE FROM users WHERE access_group_id = ANY($1)`, []int64{guests, family})
		_, _ = env.pool.Exec(cleanup, `DELETE FROM access_groups WHERE id = ANY($1)`, []int64{guests, family})
	})
	var defaultGroup int64
	if err := env.pool.QueryRow(ctx, `SELECT id FROM access_groups WHERE is_default`).Scan(&defaultGroup); err != nil {
		t.Fatal(err)
	}
	users, sessions, codes := NewUserRepository(env.pool), NewSessionRepository(env.pool), NewInviteCodeRepository(env.pool)
	service := NewService(NewLocalProvider(users, sessions), NewJWTService("synthetic-invite-group-secret", time.Minute, time.Hour), sessions, users, codes,
		serversettings.NewServerSettingsRepo(env.pool), pgstore.NewPostgresProvider(env.pool))
	create := func(label string, uses int, group *int64) *models.InviteCode {
		t.Helper()
		row, err := codes.CreateNamed(ctx, models.CreateInviteCodeInput{Code: env.name(label), MaxUses: uses, CreatedBy: creator.ID, AccessGroupID: group})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	signup := func(name, code string) error {
		_, _, err := service.Signup(ctx, name, name+"@example.test", "correct horse battery", code, true, "Home", "test", "")
		return err
	}
	joined := func(label, code string, want int64) {
		t.Helper()
		name := env.name(label)
		if err := signup(name, code); err != nil {
			t.Fatal(err)
		}
		user, err := users.GetByUsername(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if user.AccessGroupID == nil || *user.AccessGroupID != want {
			t.Fatalf("%s joined group %v, want %d", label, user.AccessGroupID, want)
		}
	}

	joined("ungrouped", create("plain", 1, nil).Code, defaultGroup)
	grouped := create("grouped", 2, &guests)
	joined("first", grouped.Code, guests)
	if err := codes.Update(ctx, grouped.ID, models.UpdateInviteCodeInput{AccessGroupID: models.SetValue(family)}); err != nil {
		t.Fatal(err)
	}
	joined("second", grouped.Code, family)

	last := create("last-use", 1, &guests)
	names := []string{env.name("racer-a"), env.name("racer-b")}
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i := range names {
		wg.Go(func() { errs[i] = signup(names[i], last.Code) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), ErrInviteCodeExhausted) {
		t.Fatalf("racing signups = %v, want one success and one exhausted code", errs)
	}
	var accounts, inGroup int
	if err := env.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE access_group_id = $2) FROM users WHERE username = ANY($1)`, names, guests).Scan(&accounts, &inGroup); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || inGroup != 1 {
		t.Fatalf("the last use created %d accounts, %d in the code's group; want 1 and 1", accounts, inGroup)
	}
}

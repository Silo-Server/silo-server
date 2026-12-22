package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// singleConnectionService is env's service on a pool of one connection, so a
// revocation that asks the pool for a second connection while it holds the
// first waits until ctx ends.
func singleConnectionService(t *testing.T, env *keyEnv) *Service {
	t.Helper()
	config := env.pool.Config()
	config.MaxConns = 1
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users, sessions := NewUserRepository(pool), NewSessionRepository(pool)
	return NewService(NewLocalProvider(users, sessions), env.jwt, sessions, users, nil, nil, nil)
}

// A session limited to itself that tries to end another session is refused
// without a second connection: the refusal is worked out before the
// revocation's transaction holds the pool's only one.
func TestLimitedSessionRefusalNeedsOneConnectionDB(t *testing.T) {
	env := newSetupCodeEnv(t, "revokepool")
	user := env.localAccount(t, "revokepool-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	svc := singleConnectionService(t, env)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = svc.RevokeSessionChecked(ctx, pair.SessionID, other.SessionID, user.ID, nil)
	if !errors.Is(err, ErrSetupCodeSessionOutOfReach) {
		t.Fatalf("ending another session on a pool of one: %v, want ErrSetupCodeSessionOutOfReach", err)
	}
}

// approveTV starts a device sign-in named name, approves it from approver
// and, when collect is true, collects it. It answers the TV's session (empty
// when not collected) and the request's device code.
func approveTV(t *testing.T, env *keyEnv, approver *Claims, name string, collect bool) (session, deviceCode string) {
	t.Helper()
	ctx := t.Context()
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	started, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "setuptie-" + name + "-" + env.suffix, DevicePlatform: "tvos"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM device_login_requests WHERE device_code_hash = $1`, hashDeviceLoginSecret(started.DeviceCode))
	})
	if err := devices.Approve(WithClaims(ctx, approver), DeviceLoginLookupInput{UserCode: started.UserCode}, approver.UserID); err != nil {
		t.Fatalf("approve %s: %v", name, err)
	}
	if !collect {
		return "", started.DeviceCode
	}
	poll, err := devices.Poll(ctx, started.DeviceCode, "")
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect %s: %+v, %v", name, poll, err)
	}
	return poll.TokenPair.SessionID, started.DeviceCode
}

// A TV stays tied to the phone that approved it for 24 hours. Ending the
// phone's session within that time, from Signed-in sessions, by signing it
// out or by an administrator, signs the TV out in the same transaction.
// After 24 hours the TV stands on its own: ending the phone leaves it signed
// in, and it is ended by name like any device, which leaves the phone alone.
// A playback handoff the phone started ends with it at any age.
func TestSetupCodeTVStaysTiedForADayDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuptie")
	ctx := t.Context()
	admin := env.localAccount(t, "setuptie-admin", models.RoleAdmin)

	tiedTo := func(t *testing.T, got []string, want ...string) {
		t.Helper()
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("tied sessions ended = %v; want %v", got, want)
		}
	}

	t.Run("phone ended from Signed-in sessions at 23h", func(t *testing.T) {
		issuing, phone, tv, handoff := setupPhoneWithTV(t, env, "23h", 23*time.Hour)
		ended, err := env.svc.RevokeSessionCheckedTied(ctx, issuing.SessionID, phone.SessionID, env.user.ID, nil)
		if err != nil {
			t.Fatalf("end the phone: %v", err)
		}
		tiedTo(t, ended, tv.SessionID, handoff)
		requireLive(t, env, false, "after the phone ended at 23h", phone.SessionID, tv.SessionID, handoff)
	})

	t.Run("phone signed out at 25h", func(t *testing.T) {
		_, phone, tv, handoff := setupPhoneWithTV(t, env, "25h", 25*time.Hour)
		ended, err := env.svc.LogoutTied(ctx, phone.SessionID)
		if err != nil {
			t.Fatalf("sign the phone out: %v", err)
		}
		tiedTo(t, ended, handoff)
		requireLive(t, env, true, "the TV after the phone ended at 25h", tv.SessionID)
		requireLive(t, env, false, "the phone and its handoff", phone.SessionID, handoff)
	})

	t.Run("phone ended by an administrator at 23h", func(t *testing.T) {
		_, phone, tv, handoff := setupPhoneWithTV(t, env, "admin", 23*time.Hour)
		n, ended, err := env.svc.sessions.RevokeAsAdminTied(ctx, admin.ID, env.user.ID, &phone.SessionID)
		if err != nil || n != 3 {
			t.Fatalf("admin ends the phone: %d, %v; want 3", n, err)
		}
		tiedTo(t, ended, tv.SessionID, handoff)
		requireLive(t, env, false, "after the admin ended the phone", phone.SessionID, tv.SessionID, handoff)
	})

	t.Run("either side of 24 hours", func(t *testing.T) {
		_, inside, insideTV, _ := setupPhoneWithTV(t, env, "inside", 24*time.Hour-time.Minute)
		if _, err := env.svc.LogoutTied(ctx, inside.SessionID); err != nil {
			t.Fatal(err)
		}
		requireLive(t, env, false, "a TV a minute inside the day", insideTV.SessionID)
		_, outside, outsideTV, _ := setupPhoneWithTV(t, env, "outside", 24*time.Hour+time.Minute)
		if _, err := env.svc.LogoutTied(ctx, outside.SessionID); err != nil {
			t.Fatal(err)
		}
		requireLive(t, env, true, "a TV a minute past the day", outsideTV.SessionID)
	})

	t.Run("TV removed on its own after 24h", func(t *testing.T) {
		issuing, phone, tv, _ := setupPhoneWithTV(t, env, "own", 25*time.Hour)
		ended, err := env.svc.RevokeSessionCheckedTied(ctx, issuing.SessionID, tv.SessionID, env.user.ID, nil)
		if err != nil {
			t.Fatalf("end the TV: %v", err)
		}
		tiedTo(t, ended)
		requireLive(t, env, false, "the TV removed by name", tv.SessionID)
		requireLive(t, env, true, "the phone after its TV was removed", phone.SessionID)
	})

	// A provider session's approvals stand on their own: ending it, by each
	// path, leaves the TV it approved signed in.
	t.Run("a provider session's TV isn't tied", func(t *testing.T) {
		for name, end := range map[string]func(id string) ([]string, error){
			"signed out": func(id string) ([]string, error) { return env.svc.LogoutTied(ctx, id) },
			"from Signed-in sessions": func(id string) ([]string, error) {
				return env.svc.RevokeSessionCheckedTied(ctx, "", id, env.user.ID, nil)
			},
			"by an administrator": func(id string) ([]string, error) {
				_, tied, err := env.svc.sessions.RevokeAsAdminTied(ctx, admin.ID, env.user.ID, &id)
				return tied, err
			},
		} {
			provider := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
			tv, _ := approveTV(t, env, provider, "provider-"+strings.ReplaceAll(name, " ", "-"), true)
			ended, err := end(provider.SessionID)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			tiedTo(t, ended)
			requireLive(t, env, true, name+": the provider session's TV", tv)
		}
	})
}

// Ending a phone and its TVs is one transaction: a failure while ending the
// TVs leaves the phone signed in too, so nothing is left half done, and a
// retry ends them all.
func TestSetupCodeTiedEndIsAtomicDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupatomic")
	ctx := t.Context()
	issuing, phone, tv, handoff := setupPhoneWithTV(t, env, "atomic", time.Hour)
	// An approval the phone made that no TV collected yet: withdrawing it is
	// the last step, and this trigger fails it, for this request only.
	approveTV(t, env, phone, "atomic-waiting", false)
	if _, err := env.pool.Exec(ctx, `CREATE OR REPLACE FUNCTION setup_atomic_fail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER setup_atomic_fail BEFORE UPDATE ON device_login_requests FOR EACH ROW
		WHEN (OLD.device_name = 'setuptie-atomic-waiting-`+env.suffix+`') EXECUTE FUNCTION setup_atomic_fail()`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DROP TRIGGER IF EXISTS setup_atomic_fail ON device_login_requests; DROP FUNCTION IF EXISTS setup_atomic_fail()`)
	}
	t.Cleanup(dropTrigger)

	if _, err := env.svc.RevokeSessionCheckedTied(ctx, issuing.SessionID, phone.SessionID, env.user.ID, nil); err == nil {
		t.Fatal("ending the phone succeeded despite the injected failure")
	}
	requireLive(t, env, true, "after a failed end", phone.SessionID, tv.SessionID, handoff)

	dropTrigger()
	if _, err := env.svc.RevokeSessionCheckedTied(ctx, issuing.SessionID, phone.SessionID, env.user.ID, nil); err != nil {
		t.Fatalf("retry: %v", err)
	}
	requireLive(t, env, false, "after the retry", phone.SessionID, tv.SessionID, handoff)
}

// Preview and sign-in count the provider's absolute age from the same place,
// the issuing session's provider sign-in, so a preview never offers an
// account the sign-in then refuses. Here the issuing session's sign-in is
// past the age while the identity signed in again elsewhere since.
func TestSetupCodePreviewAndSignInAgreeOnTheProviderAgeDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupage")
	ctx := t.Context()
	issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	issued := env.issueSetupCode(t, issuing)
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")
	env.makeDue(t)
	env.exec(t, `UPDATE auth_sessions SET provider_since = NOW() - make_interval(secs => $2), created_at = NOW() - make_interval(secs => $2)
		WHERE id = $1`, issuing.SessionID, (recheckRefreshExpiry + time.Hour).Seconds())
	env.exec(t, `UPDATE plugin_auth_identities SET last_authenticated_at = NOW() WHERE id = $1`, env.identityID)

	_, previewErr := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true})
	_, signInErr := env.signInWithCode(t, issued.Code)
	if !errors.Is(previewErr, ErrAppCodeInvalid) || !errors.Is(signInErr, ErrAppCodeInvalid) {
		t.Fatalf("past the provider's age: preview %v, sign-in %v; want both refused", previewErr, signInErr)
	}
}

package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/models"
)

// switchOff turns auth.app_key_sign_in off as the settings write does: the
// settings lock in exclusive mode, the row, and the sweep, in one
// transaction.
func switchOff(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := switchOffEnding(ctx, pool)
	return err
}

// switchOffEnding is switchOff answering the sessions the sweep ended.
func switchOffEnding(ctx context.Context, pool *pgxpool.Pool) ([]EndedSession, error) {
	var ended []EndedSession
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := LockSwitchWrite(ctx, tx); err != nil {
			return err
		}
		if err := lockServerSettings(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, 'false')
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, config.AuthAppKeySignInSettingKey); err != nil {
			return err
		}
		var err error
		ended, err = EndAppKeySessionsTx(ctx, tx)
		return err
	})
	return ended, err
}

// Turning the switch off ends every session a key opened, the person's own
// devices' and a granted app's, and no other session; key sign-in is refused
// while it is off and in demo mode; and turning it back on lets the same
// device key sign in again.
func TestAppKeySwitchOffEndsKeySessionsDB(t *testing.T) {
	env := newKeyEnv(t, "keyswitch")
	t.Cleanup(saveSettings(t, env.pool, config.AuthAppKeySignInSettingKey, demomode.SettingKey))
	ctx := t.Context()
	user := env.localAccount(t, "keyswitch-user", models.RoleUser)
	person, device, enrolled := env.enroll(t, user)
	app := newTestKey(t)
	granted, err := env.redeem(t, app, env.grantEnvelope(t, person, user.ID, app, nil))
	if err != nil {
		t.Fatalf("grant redeem: %v", err)
	}
	password := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	deviceSignIn := env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil)

	admin := env.localAccount(t, "keyswitch-admin", models.RoleAdmin)
	adminPerson, _, _ := env.enroll(t, admin)
	adminPassword := env.loginSession(t, admin, models.SessionOpenedPassword, nil)
	pending, _ := env.introduceWaiting(t, adminPerson)
	request := env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})
	if err := switchOff(ctx, env.pool); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"own device key": enrolled.Pair.SessionID, "granted app": granted.Pair.SessionID} {
		if env.sessionLive(t, id, user.ID) {
			t.Errorf("%s session live after the switch went off", name)
		}
	}
	for name, id := range map[string]string{"password": password.SessionID, "device sign-in": deviceSignIn.SessionID} {
		if !env.sessionLive(t, id, user.ID) {
			t.Errorf("%s session ended by the switch", name)
		}
	}

	// A password session can outlive a switch change between the API check and service call.
	if _, _, err := env.signIn.IssueChallenge(ctx); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("challenge while off: %v", err)
	}
	if _, err := env.signIn.IssueSessionAppCode(ctx, password, ActingProfile{}); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("session code while off: %v", err)
	}
	if err := env.signIn.ApprovePendingKey(ctx, adminPassword, pending, ActingProfile{}); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("approve while off: %v", err)
	}
	if err := env.signIn.ReplacePersonKey(ctx, adminPassword, newTestKey(t).pub, ActingProfile{}); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("replace while off: %v", err)
	}
	if waiting := env.pendingIDs(t, adminPassword); len(waiting) != 1 || waiting[0] != pending {
		t.Errorf("waiting devices changed while off: %v", waiting)
	}
	// Every key path reads the switch under the settings lock.
	if _, err := env.signIn.SignIn(ctx, request); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Fatalf("sign-in with the switch off = %v", err)
	}

	// Back on: the same device key signs in again and its session renews.
	// In demo mode key sign-in is refused as with the setting off. (A key
	// session the sweep missed is ended at its next refresh:
	// TestKeySessionSweepMissedEndsAtRefreshDB drives that through the
	// routes.)
	env.setSetting(t, config.AuthAppKeySignInSettingKey, "true")
	again, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device}))
	if err != nil || again.DeviceID != enrolled.DeviceID {
		t.Fatalf("the same device key after the switch came back on = %+v, %v", again, err)
	}
	if _, err := env.svc.Refresh(ctx, again.Pair.RefreshToken); err != nil {
		t.Fatalf("renewing a key session with the switch on = %v", err)
	}
	request = env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})
	env.setSetting(t, demomode.SettingKey, demomode.OnValue)
	if _, err := env.signIn.SignIn(ctx, request); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("sign-in in demo mode = %v", err)
	}
	env.setSetting(t, demomode.SettingKey, "")
}

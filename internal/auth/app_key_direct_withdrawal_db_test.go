package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/darthShadow/shunpike/coordination/protocol"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Every path that ends a login session by revoking the device key that
// opened it withdraws, once it commits, the direct-connection entry that
// session enrolled, and leaves the entry of the account's password session.
// Without the withdrawal the entry and its ticket keep working until the
// lease ends. Each row ends the session a provider-bound device key opened;
// the last two end it because the app key switch is off, by the switch-off's
// sweep and at the session's renewal.
func TestKeySessionEndersWithdrawDirectEntriesDB(t *testing.T) {
	rows := []struct {
		name string
		end  sessionEnder
	}{
		{"the person revokes the device key", func(t *testing.T, env *keyEnv, _ *IdentityService, _ testKey, keyed *KeySignInResult) error {
			return env.signIn.RevokeOwnDeviceKey(t.Context(), env.loginSession(t, env.user, models.SessionOpenedPassword, nil), keyed.DeviceID)
		}},
		{"an administrator revokes the device key", func(t *testing.T, env *keyEnv, _ *IdentityService, _ testKey, keyed *KeySignInResult) error {
			admin := env.localAccount(t, "keydirect-admin", models.RoleAdmin)
			return env.signIn.AdminRevokeDeviceKey(t.Context(), admin.ID, env.user.ID, keyed.DeviceID)
		}},
		{"the person unlinks the key's identity", func(t *testing.T, env *keyEnv, identities *IdentityService, _ testKey, _ *KeySignInResult) error {
			// The account keeps its password, so the unlink isn't refused as
			// its last way in.
			if _, err := env.pool.Exec(t.Context(), `UPDATE users SET local_password_login_enabled = true WHERE id = $1`, env.user.ID); err != nil {
				t.Fatal(err)
			}
			return identities.UnlinkOwn(t.Context(), env.user.ID, env.identityID)
		}},
		{"an administrator unlinks the key's identity", func(t *testing.T, env *keyEnv, identities *IdentityService, _ testKey, _ *KeySignInResult) error {
			return identities.AdminUnlink(t.Context(), env.user.ID, env.identityID, 0, false)
		}},
		{"the key signs in after its provider was uninstalled", func(t *testing.T, env *keyEnv, _ *IdentityService, device testKey, _ *KeySignInResult) error {
			if _, err := env.pool.Exec(t.Context(), `DELETE FROM plugin_installations WHERE id = $1`, env.installationID); err != nil {
				t.Fatal(err)
			}
			_, err := env.signIn.SignIn(t.Context(), env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device}))
			if !errors.Is(err, ErrKeySignatureInvalid) {
				t.Fatalf("sign-in with the dead key = %v", err)
			}
			return nil
		}},
		{"ownership moves to an administrator with the key", func(t *testing.T, env *keyEnv, _ *IdentityService, _ testKey, _ *KeySignInResult) error {
			// Regression: the transfer handler withdraws only the session ids
			// TransferOwnership returns, and its test fakes the repository, so
			// a transfer that returned none would leave the entry working.
			ctx := t.Context()
			// Stored as an administrator in place, so the key stays approved;
			// promoting through the repository would revoke it first.
			if _, err := env.pool.Exec(ctx, `UPDATE users SET role = $2 WHERE id = $1`, env.user.ID, models.RoleAdmin); err != nil {
				t.Fatal(err)
			}
			owner := env.serverOwner(t)
			t.Cleanup(func() {
				ctx := context.WithoutCancel(ctx)
				_, _ = env.pool.Exec(ctx, `UPDATE users SET is_owner = false WHERE id = $1`, env.user.ID)
				_, _ = env.pool.Exec(ctx, `UPDATE users SET is_owner = true WHERE id = $1`, owner)
			})
			ended, err := NewUserRepository(env.pool).TransferOwnership(ctx, owner, env.user.ID)
			if err != nil {
				return err
			}
			// What the handler does with them after the commit.
			withdrawEndedSessions(ctx, env.signIn.withdrawer, env.user.ID, ended)
			return nil
		}},
		{"the app key switch is turned off", func(t *testing.T, env *keyEnv, _ *IdentityService, _ testKey, _ *KeySignInResult) error {
			// Regression: the settings write withdraws only the sessions
			// EndAppKeySessionsTx answers (its handler test records them with
			// a fake), so a sweep that answered none, or the wrong account,
			// would leave the entry working.
			ctx := t.Context()
			t.Cleanup(saveSettings(t, env.pool, config.AuthAppKeySignInSettingKey))
			ended, err := switchOffEnding(ctx, env.pool)
			if err != nil {
				return err
			}
			// What the settings write does with them after the commit
			// (afterSwitchOff).
			WithdrawSessions(ctx, env.signIn.withdrawer, ended)
			return nil
		}},
		{"the key session renews with the switch off", func(t *testing.T, env *keyEnv, _ *IdentityService, _ testKey, keyed *KeySignInResult) error {
			// Stored by hand, with no sweep: renewal ends the session itself.
			env.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "false")
			if _, err := env.svc.Refresh(t.Context(), keyed.Pair.RefreshToken); !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("renewing the key session with the switch off = %v, want revoked", err)
			}
			return nil
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) { wantEndedSessionEntryWithdrawn(t, row.end) })
	}
}

// sessionEnder ends the login session the provider-bound device key opened.
type sessionEnder func(t *testing.T, env *keyEnv, identities *IdentityService, device testKey, keyed *KeySignInResult) error

// wantEndedSessionEntryWithdrawn enrolls a direct-connection entry for a
// provider-bound key's session and one for a password session, ends the
// key's session with end, and wants only the first entry withdrawn.
func wantEndedSessionEntryWithdrawn(t *testing.T, end sessionEnder) {
	env := newKeyEnv(t, "keydirect")
	ctx := t.Context()
	coord, err := directconn.NewCoordination(directconn.CoordinationConfig{Store: directconn.NewCoordinationStore(nil, ""), AuthSecret: "synthetic-key-withdrawal-secret"})
	if err != nil {
		t.Fatal(err)
	}
	env.signIn.SetSessionWithdrawer(coord)
	env.svc.SetSessionWithdrawer(coord)
	identities := NewIdentityService(env.pool)
	identities.SetSessionWithdrawer(coord)
	enroll := func(sessionID, device string, b byte) string {
		var key protocol.NodeKey
		key[0], key[31] = b, 1
		enrollment, err := coord.Enroll(ctx, directconn.EnrollRequest{UserID: env.user.ID, ProfileID: "p-owner", SessionID: sessionID, DeviceID: device, NodeKey: key, ConnectionPath: "automatic"})
		if err != nil {
			t.Fatal(err)
		}
		return enrollment.Ticket
	}
	device, keyed := env.enrollFromProvider(t)
	password := env.loginSession(t, env.user, models.SessionOpenedPassword, nil)
	phone, tv := enroll(keyed.Pair.SessionID, "phone", 1), enroll(password.SessionID, "tv", 2)

	if err := end(t, env, identities, device, keyed); err != nil {
		t.Fatal(err)
	}
	if env.sessionLive(t, keyed.Pair.SessionID, env.user.ID) {
		t.Fatal("the key's session is still live")
	}
	if _, _, err := coord.Authorize(ctx, phone); !errors.Is(err, directconn.ErrInvalidTicket) {
		t.Fatalf("the ended key session's ticket: %v, want invalid", err)
	}
	if _, _, err := coord.Authorize(ctx, tv); err != nil {
		t.Fatalf("the password session's entry was withdrawn: %v", err)
	}
}

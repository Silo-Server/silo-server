package auth

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

func viaDeviceSignIn(t *testing.T, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sessionID string) *bool {
	t.Helper()
	var via *bool
	if err := pool.QueryRow(t.Context(), `SELECT via_device_sign_in FROM auth_sessions WHERE id = $1`, sessionID).Scan(&via); err != nil {
		t.Fatal(err)
	}
	return via
}

func requireVia(t *testing.T, label string, got *bool, want bool) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s session via_device_sign_in = %v, want %v", label, got, want)
	}
}

// TestSessionsRecordDeviceSignInDB: device sign-in, Quick Connect and the
// remote-playback handoff record their session as opened by device sign-in;
// password, provider and acting-as-an-account sign-ins record it as not.
// Regression: without the mark a session on a shared TV is read as an
// ordinary sign-in of the account and may see and end its other sessions.
func TestSessionsRecordDeviceSignInDB(t *testing.T) {
	env := newRecheckEnv(t, "session_reach", "")
	ctx := t.Context()
	approver, _ := env.session(t, false)
	approving := WithClaims(ctx, &Claims{UserID: env.user.ID, SessionID: approver, TokenType: TokenTypeAccess})

	for _, purpose := range []string{DeviceLoginPurposeLogin, DeviceLoginPurposeRemote} {
		devices, start, profileID := revocationDevice(t, env, purpose)
		if err := approveRevocationDevice(approving, devices, start, env.user.ID, profileID); err != nil {
			t.Fatal(err)
		}
		poll, err := devices.Poll(ctx, start.DeviceCode, "")
		if err != nil || poll.TokenPair == nil {
			t.Fatalf("%s poll = %+v, %v", purpose, poll, err)
		}
		requireVia(t, purpose, viaDeviceSignIn(t, env.pool, poll.TokenPair.SessionID), true)
	}

	devices, _, profileID := revocationDevice(t, env, DeviceLoginPurposeRemote)
	quick, err := devices.StartQuickConnect(ctx, QuickConnectStartInput{DeviceName: "device-revocation-" + env.suffix, AppName: "Jellyfin Web"})
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.ApproveForProfile(approving, DeviceLoginLookupInput{UserCode: quick.Code, AccountID: env.user.ID}, env.user.ID, profileID); err != nil {
		t.Fatal(err)
	}
	collected, err := devices.CollectQuickConnect(ctx, quick.Secret, nil)
	if err != nil || collected.TokenPair == nil {
		t.Fatalf("quick connect = %+v, %v", collected, err)
	}
	requireVia(t, "quick connect", viaDeviceSignIn(t, env.pool, collected.TokenPair.SessionID), true)

	provider, err := env.svc.OpenIdentitySession(ctx, nil, IdentitySession{UserID: env.user.ID, IdentityID: env.identityID, DeviceName: "provider", Evidence: EvidenceProvider})
	if err != nil {
		t.Fatal(err)
	}
	requireVia(t, "provider", viaDeviceSignIn(t, env.pool, provider.SessionID), false)

	hash, err := bcrypt.GenerateFromPassword([]byte("synthetic-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	account := func(role string) int {
		name := fmt.Sprintf("reach-%s-%s", role, env.suffix)
		var id int
		if err := env.pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, enabled)
			VALUES ($1, $2, $3, $4, true) RETURNING id`, name, name+"@example.test", string(hash), role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM auth_sessions WHERE user_id = $1 OR impersonator_user_id = $1`, id)
			_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, id)
		})
		return id
	}
	viewed, admin := account("user"), account("admin")
	password, _, err := env.svc.Login(ctx, "reach-user-"+env.suffix, "synthetic-password", "password", "")
	if err != nil {
		t.Fatal(err)
	}
	requireVia(t, "password", viaDeviceSignIn(t, env.pool, password.SessionID), false)
	actingAs, _, _, err := env.svc.StartImpersonation(ctx, admin, viewed, "acting as", "")
	if err != nil {
		t.Fatal(err)
	}
	requireVia(t, "acting as an account", viaDeviceSignIn(t, env.pool, actingAs.SessionID), false)
}

package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestDeviceLoginApprovalRevalidatesSessionDB(t *testing.T) {
	for _, purpose := range []string{DeviceLoginPurposeLogin, DeviceLoginPurposeRemote} {
		for _, state := range []string{"revoked", "expired", "unknown", "missing_session", "api_key", "impersonation"} {
			t.Run(purpose+"/"+state, func(t *testing.T) {
				env := newRecheckEnv(t, "stale_approval", "")
				ctx := t.Context()
				approver, refresh := env.session(t, true)
				claims := &Claims{UserID: env.user.ID, SessionID: approver, TokenType: TokenTypeAccess}
				devices, start, profileID := revocationDevice(t, env, purpose)
				switch state {
				case "revoked":
					env.makeDue(t)
					env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_DISABLED, "")
					if _, err := env.svc.Refresh(ctx, refresh); !errors.Is(err, ErrSessionRevoked) {
						t.Fatalf("provider refusal = %v", err)
					}
				case "expired":
					if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`, approver); err != nil {
						t.Fatal(err)
					}
				case "unknown":
					claims.SessionID = "unknown-session"
				case "missing_session":
					claims.SessionID = ""
				case "api_key":
					claims.TokenType = TokenTypeAPIKey
				case "impersonation":
					claims.ImpersonatorUserID = new(env.user.ID)
				}
				if err := approveRevocationDevice(WithClaims(ctx, claims), devices, start, env.user.ID, profileID); !errors.Is(err, ErrSessionRevoked) {
					t.Fatalf("approval from %s session = %v, want ErrSessionRevoked", state, err)
				}
				poll, err := devices.Poll(ctx, start.DeviceCode, "")
				if err != nil || poll.Status != DeviceLoginStatusPending || poll.TokenPair != nil {
					t.Fatalf("refused approval changed the device request: %+v, %v", poll, err)
				}
			})
		}
	}
}

func revocationDevice(t *testing.T, env *recheckEnv, purpose string) (*DeviceLoginService, *DeviceLoginStartResult, string) {
	t.Helper()
	ctx := t.Context()
	stores := pgstore.NewPostgresProvider(env.pool)
	profiles := access.NewProfileTokenService("device-revocation-profile-secret", time.Hour)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, NewSessionRepository(env.pool), stores, profiles)
	name := "device-revocation-" + env.suffix
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM device_login_requests WHERE device_name = $1`, name)
	})
	start, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: name, ClientPurpose: purpose, Temporary: purpose == DeviceLoginPurposeRemote})
	if err != nil {
		t.Fatal(err)
	}
	profileID := ""
	if purpose == DeviceLoginPurposeRemote {
		store, err := stores.ForUser(ctx, env.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		accounts, err := store.ListProfiles(ctx)
		if err != nil || len(accounts) == 0 {
			t.Fatalf("profiles = %v, %v", accounts, err)
		}
		profileID = accounts[0].ID
	}
	return devices, start, profileID
}

func approveRevocationDevice(ctx context.Context, devices *DeviceLoginService, start *DeviceLoginStartResult, userID int, profileID string) error {
	if profileID == "" {
		return devices.Approve(ctx, DeviceLoginLookupInput{UserCode: start.UserCode}, userID)
	}
	return devices.ApproveForProfile(ctx, DeviceLoginLookupInput{UserCode: start.UserCode}, userID, profileID)
}

package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// mainApproveSQL is DeviceLoginService.Approve's update on main at d953ad32f,
// the release before setup codes, verbatim: what an older server runs when
// someone approves a TV code there.
const mainApproveSQL = `
			UPDATE device_login_requests
			SET status = $2,
				approved_by_user_id = $3,
				approved_at = $4,
				approved_identity_id = $7,
				approved_provider_since = $8,
				approved_by_demo_session = $9,
				approver_manages_keys = $10,
				denied_at = NULL,
				updated_at = $4
			WHERE id = $1
				AND status = $5
				AND client_purpose = $6
				AND temporary = FALSE
				AND expires_at > NOW()
		`

// setupPhone signs a phone in with a setup code issued from a provider
// session, and answers the phone's claims.
func setupPhone(t *testing.T, env *keyEnv) *Claims {
	t.Helper()
	issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	pair, err := env.signInWithCode(t, env.issueSetupCode(t, issuing).Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	return &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
}

// requestRow reads a request's status and setup approval mark by device code.
func requestRow(t *testing.T, env *keyEnv, deviceCode string) (status string, marked bool) {
	t.Helper()
	if err := env.pool.QueryRow(t.Context(), `SELECT status, setup_approved_at IS NOT NULL FROM device_login_requests WHERE device_code_hash = $1`,
		hashDeviceLoginSecret(deviceCode)).Scan(&status, &marked); err != nil {
		t.Fatal(err)
	}
	return status, marked
}

// collectedSession reads what a collected session recorded of its approval.
type collectedSession struct {
	userID        int
	identityID    *int64
	managesKeys   bool
	approvedBy    *string
	setupLimited  bool
	openedViaRead string
}

func readCollected(t *testing.T, env *keyEnv, sessionID string) collectedSession {
	t.Helper()
	var c collectedSession
	if err := env.pool.QueryRow(t.Context(), `SELECT user_id, identity_id, device_approver_manages_keys, approved_by_session_id,
			setup_code_limited, COALESCE(opened_via, '') FROM auth_sessions WHERE id = $1`, sessionID).Scan(
		&c.userID, &c.identityID, &c.managesKeys, &c.approvedBy, &c.setupLimited, &c.openedViaRead); err != nil {
		t.Fatal(err)
	}
	return c
}

// A TV the phone approves stays pending, marked, so a server from the
// release before answers it as still waiting; the phone's own lookup shows
// it approved; a server of this release collects it, tied to the phone and
// with the setup code's limits.
func TestSetupApprovalWaitsForThisReleaseDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupmark")
	ctx := t.Context()
	phone := setupPhone(t, env)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	started, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "setuptie-mark-" + env.suffix, DevicePlatform: "tvos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Approve(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: started.UserCode}, env.user.ID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if status, marked := requestRow(t, env, started.DeviceCode); status != DeviceLoginStatusPending || !marked {
		t.Fatalf("stored approval: status %q, marked %v; want pending and marked", status, marked)
	}
	info, err := devices.Lookup(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: started.UserCode})
	if err != nil || info.Status != DeviceLoginStatusApproved {
		t.Fatalf("the phone's lookup = %+v, %v; want approved", info, err)
	}
	// Approving again from the phone is the same approval.
	if err := devices.Approve(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: started.UserCode}, env.user.ID); err != nil {
		t.Fatalf("approve again: %v", err)
	}
	poll, err := devices.Poll(ctx, started.DeviceCode, "")
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect: %+v, %v", poll, err)
	}
	got := readCollected(t, env, poll.TokenPair.SessionID)
	if got.approvedBy == nil || *got.approvedBy != phone.SessionID || !got.setupLimited {
		t.Errorf("collected session: tie %v, limited %v; want tied to the phone and limited", got.approvedBy, got.setupLimited)
	}
}

// An older server approving the same TV code while the setup approval waits
// replaces it completely: the TV collects the later approver's account,
// identity binding and key flag, with neither the phone's tie nor the setup
// code's limits.
func TestOlderServerApprovalReplacesASetupApprovalDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupreplace")
	ctx := t.Context()
	phone := setupPhone(t, env)
	other := env.localAccount(t, "setupreplace-other", models.RoleUser)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	started, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "setuptie-replace-" + env.suffix, DevicePlatform: "tvos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Approve(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: started.UserCode}, env.user.ID); err != nil {
		t.Fatalf("the phone approves: %v", err)
	}
	// The other account approves on a server of the release before, from a
	// password session (no identity, may manage keys).
	tag, err := env.pool.Exec(ctx, mainApproveSQL, mustRequestID(t, env, started.DeviceCode), DeviceLoginStatusApproved, other.ID,
		time.Now().UTC(), DeviceLoginStatusPending, DeviceLoginPurposeLogin, nil, nil, false, true)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("the older server's approval: %v, %d rows", err, tag.RowsAffected())
	}
	poll, err := devices.Poll(ctx, started.DeviceCode, "")
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect: %+v, %v", poll, err)
	}
	got := readCollected(t, env, poll.TokenPair.SessionID)
	if got.userID != other.ID || got.identityID != nil || !got.managesKeys || got.approvedBy != nil || got.setupLimited {
		t.Errorf("collected session = %+v; want the other account's, no identity, managing keys, untied and unlimited", got)
	}
}

func mustRequestID(t *testing.T, env *keyEnv, deviceCode string) string {
	t.Helper()
	var id string
	if err := env.pool.QueryRow(t.Context(), `SELECT id FROM device_login_requests WHERE device_code_hash = $1`,
		hashDeviceLoginSecret(deviceCode)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Signing the phone out while its approval waits withdraws it: the TV's next
// poll is denied.
func TestEndingThePhoneWithdrawsAWaitingSetupApprovalDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupwithdraw")
	ctx := t.Context()
	phone := setupPhone(t, env)
	_, deviceCode := approveTV(t, env, phone, "withdraw", false)
	if _, err := env.svc.LogoutTied(ctx, phone.SessionID); err != nil {
		t.Fatal(err)
	}
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	poll, err := devices.Poll(ctx, deviceCode, "")
	if err != nil || poll.Status != DeviceLoginStatusDenied || poll.TokenPair != nil {
		t.Fatalf("the TV's poll after the phone signed out = %+v, %v; want denied", poll, err)
	}
}

// A TV keeps the setup code's limits after the phone's session row is
// deleted (an expired session's row goes in the hourly cleanup, and nothing
// references it): it still may not issue a credential.
func TestTVKeepsTheLimitsAfterThePhoneRowIsGoneDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupgone")
	ctx := t.Context()
	phone := setupPhone(t, env)
	tvSession, _ := approveTV(t, env, phone, "gone", true)
	tv := &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: tvSession, TokenType: TokenTypeAccess}
	if err := SessionMayIssueCredential(ctx, env.pool, tv); !errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Fatalf("before: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `DELETE FROM auth_sessions WHERE id = $1`, phone.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := SessionMayIssueCredential(context.WithoutCancel(ctx), env.pool, tv); !errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Fatalf("after the phone's row is gone: %v; want ErrSetupCodeSessionNotAllowed", err)
	}
}

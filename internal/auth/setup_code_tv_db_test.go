package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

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

// requestStatus reads a request's status by device code.
func requestStatus(t *testing.T, env *keyEnv, deviceCode string) string {
	t.Helper()
	var status string
	if err := env.pool.QueryRow(t.Context(), `SELECT status FROM device_login_requests WHERE device_code_hash = $1`,
		hashDeviceLoginSecret(deviceCode)).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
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

// A TV the phone approves is collected tied to the phone and with the setup
// code's limits, and so is the next device that TV approves.
func TestTVsThePhoneLetInAreTiedAndLimitedDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupcollect")
	phone := setupPhone(t, env)
	tv, _ := approveTV(t, env, phone, "collect", true)
	got := readCollected(t, env, tv)
	if got.approvedBy == nil || *got.approvedBy != phone.SessionID || !got.setupLimited {
		t.Errorf("the TV: %+v; want tied to the phone and limited", got)
	}
	tvClaims := &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: tv, TokenType: TokenTypeAccess}
	next, _ := approveTV(t, env, tvClaims, "collect-next", true)
	if got := readCollected(t, env, next); got.approvedBy == nil || *got.approvedBy != tv || !got.setupLimited {
		t.Errorf("the device the TV let in: %+v; want tied to the TV and limited", got)
	}
	provider := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	other, _ := approveTV(t, env, provider, "collect-provider", true)
	if got := readCollected(t, env, other); got.setupLimited {
		t.Errorf("a provider session's TV is limited: %+v", got)
	}
}

// Signing the phone out while its approval waits for the TV withdraws it:
// the TV's next poll is denied.
func TestEndingThePhoneWithdrawsItsWaitingApprovalDB(t *testing.T) {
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

// A TV collecting its approval while the phone is being ended, by each way of
// ending it, never outlives the phone: collection and the ending both take
// the account row first, so either the TV collects and is ended with the
// phone, or the approval is withdrawn and the TV is told so.
func TestCollectingWhileThePhoneEndsDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuprace")
	ctx := t.Context()
	admin := env.localAccount(t, "setuprace-admin", models.RoleAdmin)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	ends := map[string]func(issuing *Claims, issued IssuedAppCode, phone string) error{
		"signed out": func(_ *Claims, _ IssuedAppCode, phone string) error {
			_, err := env.svc.LogoutTied(ctx, phone)
			return err
		},
		"from Signed-in sessions": func(issuing *Claims, _ IssuedAppCode, phone string) error {
			_, err := env.svc.RevokeSessionCheckedTied(ctx, issuing.SessionID, phone, env.user.ID, nil)
			return err
		},
		"by an administrator": func(_ *Claims, _ IssuedAppCode, phone string) error {
			_, _, err := env.svc.sessions.RevokeAsAdminTied(ctx, admin.ID, env.user.ID, &phone)
			return err
		},
		"Not you? Remove it": func(issuing *Claims, issued IssuedAppCode, _ string) error {
			_, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle)
			return err
		},
	}
	for name, end := range ends {
		for round := range 3 {
			issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
			issued := env.issueSetupCode(t, issuing)
			pair, err := env.signInWithCode(t, issued.Code)
			if err != nil {
				t.Fatal(err)
			}
			phone := &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
			_, deviceCode := approveTV(t, env, phone, fmt.Sprintf("race-%d-%s", round, strings.ReplaceAll(name, " ", "")), false)

			var poll *DeviceLoginPollResult
			var pollErr, endErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); poll, pollErr = devices.Poll(ctx, deviceCode, "") }()
			go func() { defer wg.Done(); endErr = end(issuing, issued, phone.SessionID) }()
			wg.Wait()
			if pollErr != nil || endErr != nil {
				t.Fatalf("%s, round %d: poll %v, end %v", name, round, pollErr, endErr)
			}
			requireLive(t, env, false, name+": the phone", phone.SessionID)
			switch {
			case poll.TokenPair != nil:
				requireLive(t, env, false, name+": the TV that collected", poll.TokenPair.SessionID)
			case poll.Status != DeviceLoginStatusDenied:
				t.Errorf("%s, round %d: poll = %+v; want the TV collected and ended, or denied", name, round, poll)
			}
			if status := requestStatus(t, env, deviceCode); status == DeviceLoginStatusApproved {
				t.Errorf("%s, round %d: the approval is still waiting to be collected", name, round)
			}
		}
	}
}

// The first release with setup codes accepts them but makes none; the next
// issues them. During a rolling upgrade a code the new server made works on
// the old one throughout: preview, sign-in, the panel's status, the TV the
// phone approves, and "Not you? Remove it". The old one still makes none.
func TestSetupCodesAcrossTheTwoReleasesDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuprelease")
	ctx := t.Context()
	accepting := NewAppKeySignIn(env.pool, env.svc, ExistingAppKeysOnly)
	accepting.now = func() time.Time { return env.now }
	issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	if _, err := accepting.IssueSessionAppCode(ctx, issuing, ActingProfile{}, AppCodePurposeSetup); !errors.Is(err, ErrSetupCodesNotIssued) {
		t.Fatalf("the first release issuing a setup code: %v, want ErrSetupCodesNotIssued", err)
	}
	issued := env.issueSetupCode(t, issuing) // by the release that issues them
	if _, err := accepting.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true}); err != nil {
		t.Fatalf("preview on the first release: %v", err)
	}
	h := http.Header{}
	h.Set("X-Silo-Device-Name", "Alex's iPhone")
	pair, err := accepting.SignInWithSetupCode(WithClientDevice(ctx, h), SetupCodeSignIn{Code: issued.Code, IP: "203.0.113.9"})
	if err != nil {
		t.Fatalf("sign-in on the first release: %v", err)
	}
	if status, err := accepting.ReadSessionAppCode(ctx, issuing, issued.Handle); err != nil || status.State != AppCodeStateUsed {
		t.Fatalf("status on the first release = %+v, %v", status, err)
	}
	phone := &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	tv, _ := approveTV(t, env, phone, "release", true)
	if got := readCollected(t, env, tv); got.approvedBy == nil || *got.approvedBy != phone.SessionID || !got.setupLimited {
		t.Errorf("the TV: %+v; want tied and limited", got)
	}
	if _, ended, err := accepting.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || len(ended) != 2 {
		t.Fatalf("Remove on the first release: ended %v, %v; want the phone and the TV", ended, err)
	}
	requireLive(t, env, false, "after Remove on the first release", phone.SessionID, tv)
}

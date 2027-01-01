package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
)

// waitingTV starts an ordinary device sign-in.
func (e *doorsEnv) waitingTV(t *testing.T) *DeviceLoginStartResult {
	t.Helper()
	start, err := e.devices.Start(t.Context(), DeviceLoginStartInput{DeviceName: e.name("tv"), ClientPurpose: DeviceLoginPurposeLogin})
	if err != nil {
		t.Fatal(err)
	}
	return start
}

// approveTV approves a new device sign-in from the session.
func (e *doorsEnv) approveTV(t *testing.T, by *Claims, nearby bool) error {
	t.Helper()
	lookup, ctx := DeviceLoginLookupInput{UserCode: e.waitingTV(t).UserCode}, WithClaims(t.Context(), by)
	if nearby {
		return e.devices.ApproveNearby(ctx, lookup, by.UserID)
	}
	return e.devices.Approve(ctx, lookup, by.UserID)
}

// codeGiven gives a code in the session and lets it grow old.
func (e *doorsEnv) codeGiven(t *testing.T, claims *Claims, app authenticator) {
	t.Helper()
	if _, err := e.steps.factors.Verify(t.Context(), claims, SecondFactorAnswer{SecondFactorTOTP, app.next(t)}); err != nil {
		t.Fatal(err)
	}
	e.ageStep(t, claims, 24*time.Hour)
}

// keyedSession opens a session of an enrolled account with a device key that
// was enrolled the given way.
func (e *doorsEnv) keyedSession(t *testing.T, user *models.User, enrolledVia string) *Claims {
	t.Helper()
	kind := models.DeviceKeyKindDevice
	if enrolledVia == models.AppKeyEnrolledGrant {
		kind = models.DeviceKeyKindApp
	}
	key, err := e.signIn.keys.InsertDeviceKey(t.Context(), NewDeviceKey{UserID: user.ID, PublicKey: newTestKey(t).pub,
		Kind: kind, Name: "Phone", EnrolledVia: enrolledVia})
	if err != nil {
		t.Fatal(err)
	}
	claims := e.steps.session(t, user)
	e.exec(t, `UPDATE auth_sessions SET device_key_id = $2 WHERE id = $1`, claims.SessionID, key.ID)
	return claims
}

func wantCodeAsked(t *testing.T, what string, err error) {
	t.Helper()
	if _, stale := errors.AsType[*FreshSecondFactorRequiredError](err); !stale {
		t.Errorf("%s: %v, want a code asked for", what, err)
	}
}

// A tap on a phone signs a nearby TV in only from a session the person opened
// and gave a code in. Nothing else passes on the claim, and refusals that a
// code would not help stay refusals.
func TestNearbyApprovalSessionsDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "nearby", models.RoleUser)
	app := env.enrollIn(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))

	pair, err := env.steps.complete(t.Context(), env.steps.challenge(t, user.Username, localTestPassword), SecondFactorTOTP, app.next(t))
	if err != nil {
		t.Fatal(err)
	}
	signedIn := &Claims{UserID: user.ID, Role: user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	env.ageStep(t, signedIn, 24*time.Hour)
	wantCodeAsked(t, "an old code without the claim", env.approveTV(t, signedIn, false))
	if err := env.approveTV(t, signedIn, true); err != nil {
		t.Errorf("password and code at sign-in: %v", err)
	}
	wantCodeAsked(t, "a typed code after a nearby approval", env.approveTV(t, signedIn, false))

	// Opening these needs no password, so they start without a step.
	opened := func(via string) *Claims {
		t.Helper()
		claims := env.steps.session(t, user)
		env.exec(t, `UPDATE auth_sessions SET opened_via = NULLIF($2, ''), via_device_sign_in = ($2 = 'device_login') WHERE id = $1`, claims.SessionID, via)
		return claims
	}
	for _, tc := range []struct {
		name   string
		claims *Claims
		passes bool
	}{
		{"the person's device key", env.keyedSession(t, user, models.AppKeyEnrolledSession), true},
		{"a provider", opened(models.SessionOpenedProvider), true},
		{"a device sign-in", opened(models.SessionOpenedDeviceLogin), false},
		{"demo sign-in", opened(models.SessionOpenedDemo), false},
		{"no recorded origin", opened(""), false},
	} {
		wantCodeAsked(t, tc.name+", no code given", env.approveTV(t, tc.claims, true))
		env.codeGiven(t, tc.claims, app)
		if err := env.approveTV(t, tc.claims, true); !tc.passes {
			wantCodeAsked(t, tc.name+", code given", err)
		} else if err != nil {
			t.Errorf("%s, code given: %v", tc.name, err)
		}
	}

	grant := env.keyedSession(t, user, models.AppKeyEnrolledGrant)
	env.exec(t, `UPDATE auth_sessions SET second_factor_at = now(), second_factor_generation =
		(SELECT generation FROM auth_second_factor_accounts WHERE user_id = $2) WHERE id = $1`, grant.SessionID, user.ID)
	wantErr(t, env.approveTV(t, grant, true), ErrSessionNotAllowed)
	wantErr(t, env.approveTV(t, &Claims{UserID: user.ID, Role: user.Role, TokenType: TokenTypeAPIKey}, true), ErrSessionRevoked)
	admin := env.ownerAccount(t, "nearby-admin")
	acting, _, _, err := env.svc.StartImpersonation(t.Context(), admin.ID, user.ID, "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, env.approveTV(t, &Claims{UserID: user.ID, SessionID: acting.SessionID, ImpersonatorUserID: &admin.ID, TokenType: TokenTypeAccess}, true), ErrSessionRevoked)
	env.exec(t, `UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, signedIn.SessionID)
	wantErr(t, env.approveTV(t, signedIn, true), ErrSessionRevoked)
}

// A code counts for the second factors it was given for. New recovery codes
// or a new app, set up in another session, ask this one for a code again.
func TestNearbyApprovalNeedsTheCurrentFactorsDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "nearby-changed", models.RoleUser)
	settings := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	app := env.enrollIn(t, settings)
	phone := env.keyedSession(t, user, models.AppKeyEnrolledSession)
	current := func(what string) {
		t.Helper()
		env.codeGiven(t, phone, app)
		if err := env.approveTV(t, phone, true); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	current("before any change")

	if _, err := env.steps.factors.RegenerateRecoveryCodes(t.Context(), SecondFactorChange{Claims: settings, Password: localTestPassword}); err != nil {
		t.Fatal(err)
	}
	wantCodeAsked(t, "new recovery codes", env.approveTV(t, phone, true))
	current("a code after the new recovery codes")

	app = env.enrollIn(t, settings)
	wantCodeAsked(t, "a new app", env.approveTV(t, phone, true))
	current("a code from the new app")
	env.ageStep(t, settings, 24*time.Hour)
	if err := env.approveTV(t, settings, true); err != nil {
		t.Errorf("the session that set the app up: %v", err)
	}

	// A session from before the generation was recorded.
	env.exec(t, `UPDATE auth_sessions SET second_factor_generation = NULL WHERE id = $1`, phone.SessionID)
	wantCodeAsked(t, "no generation recorded", env.approveTV(t, phone, true))
}

// With the claim a step for replaced factors asks for a code even when it is
// recent. Without it, and in a session the claim does nothing for, a recent
// step is enough whatever it was for.
func TestNearbyApprovalWithARecentStepDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "nearby-recent", models.RoleUser)
	settings := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	app := env.enrollIn(t, settings)
	phone := env.keyedSession(t, user, models.AppKeyEnrolledSession)
	tv := env.steps.session(t, user)
	env.exec(t, `UPDATE auth_sessions SET opened_via = 'device_login', via_device_sign_in = true WHERE id = $1`, tv.SessionID)
	stepNow := func(claims *Claims) {
		t.Helper()
		env.codeGiven(t, claims, app)
		env.ageStep(t, claims, time.Minute)
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T)
	}{
		{"a replaced app", func(t *testing.T) { app = env.enrollIn(t, settings) }},
		{"new recovery codes", func(t *testing.T) {
			if _, err := env.steps.factors.RegenerateRecoveryCodes(t.Context(), SecondFactorChange{Claims: settings, Password: localTestPassword}); err != nil {
				t.Fatal(err)
			}
		}},
		{"no generation recorded", func(t *testing.T) {
			env.exec(t, `UPDATE auth_sessions SET second_factor_generation = NULL WHERE user_id = $1`, user.ID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stepNow(phone)
			stepNow(tv)
			if err := env.approveTV(t, phone, true); err != nil {
				t.Fatalf("before the change: %v", err)
			}
			tc.change(t)
			if err := env.approveTV(t, phone, false); err != nil {
				t.Errorf("without the claim: %v", err)
			}
			wantCodeAsked(t, "with the claim", env.approveTV(t, phone, true))
			if err := env.approveTV(t, tv, true); err != nil {
				t.Errorf("a device sign-in's recent step: %v", err)
			}
			stepNow(phone)
			if err := env.approveTV(t, phone, true); err != nil {
				t.Errorf("after a new code: %v", err)
			}
		})
	}
}

// The claim opens an ordinary device sign-in only, and the TV's own session
// can do nothing with it.
func TestNearbyApprovalReachesOnlyTheTVDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "nearby-reach", models.RoleUser)
	phone := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	env.enrollIn(t, phone)
	env.ageStep(t, phone, 24*time.Hour)
	ctx := WithClaims(t.Context(), phone)

	handoff, err := env.devices.Start(ctx, DeviceLoginStartInput{DeviceName: env.name("cast"), ClientPurpose: DeviceLoginPurposeRemote, Temporary: true})
	if err != nil {
		t.Fatal(err)
	}
	quick, err := env.devices.StartQuickConnect(ctx, QuickConnectStartInput{DeviceName: env.name("quick"), AppName: "Jellyfin Web"})
	if err != nil {
		t.Fatal(err)
	}
	for what, lookup := range map[string]DeviceLoginLookupInput{
		"a remote-playback handoff": {UserCode: handoff.UserCode},
		"a Quick Connect request":   {UserCode: quick.Code, AccountID: user.ID},
	} {
		if err := env.devices.ApproveNearby(ctx, lookup, user.ID); !errors.Is(err, ErrDeviceLoginPurpose) {
			t.Errorf("%s: %v, want %v", what, err, ErrDeviceLoginPurpose)
		}
	}

	before := env.stepOf(t, phone.SessionID)
	start := env.waitingTV(t)
	if err := env.devices.ApproveNearby(ctx, DeviceLoginLookupInput{UserCode: start.UserCode}, user.ID); err != nil {
		t.Fatal(err)
	}
	if after := env.stepOf(t, phone.SessionID); after == nil || !after.Equal(*before) {
		t.Errorf("the phone's step moved from %v to %v", before, after)
	}
	poll, err := env.devices.Poll(t.Context(), start.DeviceCode, "")
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect = %+v, %v", poll, err)
	}
	tv := &Claims{UserID: user.ID, Role: user.Role, SessionID: poll.TokenPair.SessionID, TokenType: TokenTypeAccess}
	if step := env.stepOf(t, tv.SessionID); step != nil {
		t.Errorf("the TV's session has a step from %v", step)
	}
	if n := env.count(t, `SELECT count(*) FROM auth_sessions WHERE id = $1 AND second_factor_generation IS NULL`, tv.SessionID); n != 1 {
		t.Error("the TV's session has a factor generation")
	}
	wantCodeAsked(t, "another TV from the TV", env.approveTV(t, tv, true))
	_, err = NewAPIKeyRepository(env.pool).Create(WithClaims(t.Context(), tv), user.ID, "k", nil)
	wantCodeAsked(t, "an API key from the TV", err)
}

func (e *doorsEnv) stepOf(t *testing.T, sessionID string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := e.pool.QueryRow(t.Context(), `SELECT second_factor_at FROM auth_sessions WHERE id = $1`, sessionID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// Two phones tap at once: one account gets the TV. Two phones of one account
// both succeed, and the TV collects one session.
func TestConcurrentNearbyApprovalsDB(t *testing.T) {
	env := newDoorsEnv(t)
	phone := func(user *models.User) *Claims {
		claims := env.loginSession(t, user, models.SessionOpenedPassword, nil)
		env.enrollIn(t, claims)
		env.ageStep(t, claims, 24*time.Hour)
		return claims
	}
	label := uuid.NewString()[:8]
	first := phone(env.localAccount(t, "tap-a-"+label, models.RoleUser))
	second := phone(env.localAccount(t, "tap-b-"+label, models.RoleUser))
	for _, tc := range []struct {
		name      string
		taps      [2]*Claims
		conflicts int
	}{
		{"two accounts", [2]*Claims{first, second}, 1},
		{"one account", [2]*Claims{first, first}, 0},
	} {
		for range 5 {
			start := env.waitingTV(t)
			results := make(chan error, len(tc.taps))
			for _, by := range tc.taps {
				go func(ctx context.Context) {
					results <- env.devices.ApproveNearby(WithClaims(ctx, by), DeviceLoginLookupInput{UserCode: start.UserCode}, by.UserID)
				}(t.Context())
			}
			conflicts := 0
			for range tc.taps {
				if err := <-results; errors.Is(err, ErrDeviceLoginConflict) {
					conflicts++
				} else if err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
			}
			if conflicts != tc.conflicts {
				t.Fatalf("%s: %d refused as a conflict, want %d", tc.name, conflicts, tc.conflicts)
			}
			poll, err := env.devices.Poll(t.Context(), start.DeviceCode, "")
			if err != nil || poll.TokenPair == nil {
				t.Fatalf("%s: collect = %+v, %v", tc.name, poll, err)
			}
			if again, err := env.devices.Poll(t.Context(), start.DeviceCode, ""); err == nil && again.TokenPair != nil {
				t.Fatalf("%s: collected twice", tc.name)
			}
		}
	}
}

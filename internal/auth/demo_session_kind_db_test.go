package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/models"
)

// unreadableSettings fails every read, standing for a settings store that
// cannot be reached.
type unreadableSettings struct{}

func (unreadableSettings) Get(context.Context, string) (string, error) {
	return "", errors.New("settings store unreachable")
}

// demoStates are the server states a demo session's refusals must hold in:
// a public demo, demo mode turned off with app keys on, and a demo setting
// that cannot be read. Each sets the stored settings and the settings reader
// the account service uses.
var demoStates = []struct {
	name   string
	demo   string
	unread bool
}{
	{name: "demo server", demo: demomode.OnValue},
	{name: "demo mode off, app keys on", demo: "false"},
	{name: "demo setting unreadable", demo: demomode.OnValue, unread: true},
}

// lastingAccessOps is every operation that leaves behind something that
// signs in or acts as the account later, as the account services run it for
// claims. A demo session is refused each with ErrSessionNotAllowed; a
// password session of the same account is not refused for how it was opened
// (its own operation may still fail for another reason, such as an unsigned
// key request).
func lastingAccessOps(t *testing.T, env *keyEnv, devices *DeviceLoginService, userID int) []struct {
	name string
	run  func(context.Context, *Claims) error
} {
	_, binding := preapprovalSecret(t)
	return []struct {
		name string
		run  func(context.Context, *Claims) error
	}{
		{"read the key list", func(ctx context.Context, c *Claims) error { _, err := env.signIn.ListOwnKeys(ctx, c); return err }},
		{"read the devices waiting for approval", func(ctx context.Context, c *Claims) error {
			_, err := env.signIn.ListPendingKeys(ctx, c)
			return err
		}},
		{"read the device sign-ins approved in advance", func(ctx context.Context, c *Claims) error {
			_, err := devices.ListPreapprovals(WithClaims(ctx, c), userID)
			return err
		}},
		{"enroll a key", func(ctx context.Context, c *Claims) error {
			_, err := env.signIn.Enroll(ctx, KeyEnrollRequest{Claims: c})
			return err
		}},
		{"replace the person key", func(ctx context.Context, c *Claims) error {
			return env.signIn.ReplacePersonKey(ctx, c, appkeys.PublicKey{}, ActingProfile{})
		}},
		{"approve a waiting app key", func(ctx context.Context, c *Claims) error {
			return env.signIn.ApprovePendingKey(ctx, c, uuid.NewString(), ActingProfile{})
		}},
		{"read or send the profile set", func(ctx context.Context, c *Claims) error { return env.signIn.SessionMayManageKeys(ctx, c) }},
		{"make an app code", func(ctx context.Context, c *Claims) error {
			_, err := env.signIn.IssueSessionAppCode(ctx, c, ActingProfile{}, "")
			return err
		}},
		{"approve a device sign-in in advance", func(ctx context.Context, c *Claims) error {
			_, err := devices.Preapprove(WithClaims(ctx, c), DevicePreapprovalInput{DeviceName: "TV", Binding: binding}, userID)
			return err
		}},
		{"create an API key, link a sign-in provider account or change the password", func(ctx context.Context, c *Claims) error {
			return env.signIn.SessionMayIssueCredential(ctx, c)
		}},
	}
}

// setDemoState puts the server in state for the rest of the test.
func setDemoState(t *testing.T, env *keyEnv, demo string, unread bool) {
	t.Helper()
	env.setSetting(t, demomode.SettingKey, demo)
	env.setSetting(t, config.AuthAppKeySignInSettingKey, "true")
	if unread {
		before := env.svc.settings
		env.svc.settings = unreadableSettings{}
		t.Cleanup(func() { env.svc.settings = before })
	}
}

// TestDemoSessionCreatesNoLastingAccessDB: a demo session, which presented
// no credential, is refused every operation that leaves lasting access to
// the account, on a demo server, after demo mode is turned off, and while
// the demo setting cannot be read: the refusal follows from how the session
// was opened alone. A password session of the same account is not refused
// for how it was opened. Regression: demo sign-in recorded no origin, so
// with demo mode off its session could approve a device in a way that gave
// the device an ordinary session, create an API key and link a provider.
func TestDemoSessionCreatesNoLastingAccessDB(t *testing.T) {
	env := newKeyEnv(t, "demokind")
	t.Cleanup(saveSettings(t, env.pool, demomode.SettingKey, config.AuthAppKeySignInSettingKey))
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	user := env.localAccount(t, "demokind-visitor", models.RoleUser)
	demo := env.loginSession(t, user, models.SessionOpenedDemo, nil)
	password := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	for _, state := range demoStates {
		t.Run(state.name, func(t *testing.T) {
			setDemoState(t, env, state.demo, state.unread)
			for _, op := range lastingAccessOps(t, env, devices, user.ID) {
				if err := op.run(t.Context(), demo); !errors.Is(err, ErrSessionNotAllowed) {
					t.Errorf("demo session, %s: err = %v, want ErrSessionNotAllowed", op.name, err)
				}
				if err := op.run(t.Context(), password); errors.Is(err, ErrSessionNotAllowed) {
					t.Errorf("password session, %s: refused for how it was opened", op.name)
				}
			}
			access, err := ReadSessionKeyAccess(t.Context(), env.pool, demo)
			if err != nil || access != (SessionKeyAccess{}) {
				t.Errorf("demo session key access = %+v, %v; want none and no sign-in-again offer", access, err)
			}
		})
	}
}

// TestDemoSessionDeviceApprovalDB: a demo session may approve a device
// sign-in, a remote-playback handoff or a Quick Connect request that is
// waiting now, and the device collects a demo session, no
// more trusted than the one that let it in, which keeps its kind when it
// refreshes and is refused everything that creates lasting access. A
// password session's approval still gives the device a device-sign-in
// session. Holds on a demo server and with demo mode off. Regression: the
// device collected an ordinary device-sign-in session that renewed, so a
// session nobody in particular opened became a trusted one.
func TestDemoSessionDeviceApprovalDB(t *testing.T) {
	env := newKeyEnv(t, "demodevice")
	t.Cleanup(saveSettings(t, env.pool, demomode.SettingKey, config.AuthAppKeySignInSettingKey))
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	user := env.localAccount(t, "demodevice-visitor", models.RoleUser)
	collect := func(t *testing.T, approver *Claims) (*models.AuthSession, *TokenPair) {
		t.Helper()
		ctx := t.Context()
		start, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "Living room TV", DevicePlatform: "tvos"})
		if err != nil {
			t.Fatal(err)
		}
		if err := devices.Approve(WithClaims(ctx, approver), DeviceLoginLookupInput{UserCode: start.UserCode}, user.ID); err != nil {
			t.Fatalf("approve: %v", err)
		}
		poll, err := devices.Poll(ctx, start.DeviceCode, "")
		if err != nil || poll.TokenPair == nil {
			t.Fatalf("collect: %+v, %v", poll, err)
		}
		claims, err := env.jwt.ValidateToken(poll.TokenPair.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		session, err := env.svc.sessions.GetByID(ctx, claims.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		return session, poll.TokenPair
	}
	kind := func(t *testing.T, sessionID string) (string, *bool) { return sessionKind(t, env, sessionID) }
	for _, state := range demoStates[:2] {
		t.Run(state.name, func(t *testing.T) {
			setDemoState(t, env, state.demo, false)
			session, pair := collect(t, env.loginSession(t, user, models.SessionOpenedDemo, nil))
			if openedVia, via := kind(t, session.ID); openedVia != models.SessionOpenedDemo || via == nil || *via {
				t.Fatalf("collected session opened_via = %q, via_device_sign_in = %s; want demo, false", openedVia, boolText(via))
			}
			claims := &Claims{UserID: user.ID, Role: user.Role, SessionID: session.ID, TokenType: TokenTypeAccess}
			for _, op := range lastingAccessOps(t, env, devices, user.ID) {
				if err := op.run(t.Context(), claims); !errors.Is(err, ErrSessionNotAllowed) {
					t.Errorf("collected demo session, %s: err = %v, want ErrSessionNotAllowed", op.name, err)
				}
			}
			if _, err := env.svc.Refresh(t.Context(), pair.RefreshToken); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if openedVia, _ := kind(t, session.ID); openedVia != models.SessionOpenedDemo {
				t.Fatalf("after refresh opened_via = %q", openedVia)
			}

			ordinary, _ := collect(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
			if openedVia, via := kind(t, ordinary.ID); openedVia != models.SessionOpenedDeviceLogin || via == nil || !*via {
				t.Fatalf("password approval: opened_via = %q, via_device_sign_in = %s; want device_login, true", openedVia, boolText(via))
			}
		})
	}
	// A server of the previous release collects without reading
	// approved_by_demo_session. The schema refuses its collection of a demo
	// approval, and the session it opened rolls back with it, while its
	// collection of an ordinary approval still goes through.
	t.Run("collected by a server of the previous release", func(t *testing.T) {
		setDemoState(t, env, "false", false)
		for _, via := range []string{models.SessionOpenedDemo, models.SessionOpenedPassword} {
			name := "older-collect-" + uuid.NewString()
			start, err := devices.Start(t.Context(), DeviceLoginStartInput{DeviceName: name, DevicePlatform: "tvos"})
			if err != nil {
				t.Fatal(err)
			}
			if err := devices.Approve(WithClaims(t.Context(), env.loginSession(t, user, via, nil)),
				DeviceLoginLookupInput{UserCode: start.UserCode}, user.ID); err != nil {
				t.Fatalf("approve: %v", err)
			}
			err = olderReleaseCollect(t, env, name, user.ID)
			wantStatus, wantSessions := DeviceLoginStatusConsumed, 1
			if via == models.SessionOpenedDemo {
				if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23514" {
					t.Fatalf("older release's collection of a demo approval: %v, want a check violation", err)
				}
				wantStatus, wantSessions = DeviceLoginStatusApproved, 0
			} else if err != nil {
				t.Fatalf("older release's collection of a %s approval: %v", via, err)
			}
			var status string
			var sessions int
			if err := env.pool.QueryRow(t.Context(), `SELECT r.status, (SELECT count(*) FROM auth_sessions WHERE device_name = r.device_name)
				FROM device_login_requests r WHERE r.device_name = $1`, name).Scan(&status, &sessions); err != nil {
				t.Fatal(err)
			}
			if status != wantStatus || sessions != wantSessions {
				t.Fatalf("%s approval after the older release's collection: status %q with %d sessions, want %q with %d",
					via, status, sessions, wantStatus, wantSessions)
			}
		}
	})
	demoProfileApprovals(t, env)
}

// olderReleaseCollect collects the approved request named deviceName the way
// a server of the previous release does: in one transaction it opens a device
// sign-in session, which records no origin, and consumes the request without
// setting demo_collection_checked.
func olderReleaseCollect(t *testing.T, env *keyEnv, deviceName string, userID int) error {
	t.Helper()
	return pgx.BeginFunc(t.Context(), env.pool, func(tx pgx.Tx) error {
		sessionID := uuid.NewString()
		if _, err := tx.Exec(t.Context(), `INSERT INTO auth_sessions (id, user_id, device_name, expires_at, via_device_sign_in)
			VALUES ($1, $2, $3, NOW() + interval '1 hour', true)`, sessionID, userID, deviceName); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE device_login_requests
			SET status = 'consumed', auth_session_id = $2, consumed_at = NOW(), updated_at = NOW(), binding_checked = TRUE
			WHERE device_name = $1`, deviceName, sessionID)
		return err
	})
}

// demoProfileApprovals: the profile approvals (the remote-playback handoff,
// Quick Connect from the native API and from a Jellyfin-compatible session)
// record the approving demo session's kind, so the device collects a demo
// session, as a device sign-in does.
func demoProfileApprovals(t *testing.T, env *keyEnv) {
	t.Helper()
	t.Run("remote-playback handoff", func(t *testing.T) {
		handoff, start, profileID := revocationDevice(t, env.recheckEnv, DeviceLoginPurposeRemote)
		approver := env.loginSession(t, env.user, models.SessionOpenedDemo, nil)
		if err := approveRevocationDevice(WithClaims(t.Context(), approver), handoff, start, env.user.ID, profileID); err != nil {
			t.Fatalf("approve: %v", err)
		}
		poll, err := handoff.Poll(t.Context(), start.DeviceCode, "")
		if err != nil || poll.TokenPair == nil {
			t.Fatalf("collect: %+v, %v", poll, err)
		}
		if openedVia, via := sessionKind(t, env, poll.TokenPair.SessionID); openedVia != models.SessionOpenedDemo || via == nil || *via {
			t.Fatalf("handoff session opened_via = %q, via_device_sign_in = %s; want demo, false", openedVia, boolText(via))
		}
	})
	// Quick Connect, approved from the native API and from a
	// Jellyfin-compatible session behind the demo session.
	for name, approve := range map[string]func(t *testing.T, devices *DeviceLoginService, code, profileID string) error{
		"quick connect": func(t *testing.T, devices *DeviceLoginService, code, profileID string) error {
			approver := env.loginSession(t, env.user, models.SessionOpenedDemo, nil)
			return devices.ApproveForProfile(WithClaims(t.Context(), approver), DeviceLoginLookupInput{UserCode: code, AccountID: env.user.ID}, env.user.ID, profileID)
		},
		"quick connect from a Jellyfin session": func(t *testing.T, devices *DeviceLoginService, code, profileID string) error {
			approver := env.loginSession(t, env.user, models.SessionOpenedDemo, nil)
			token, err := env.jwt.GenerateAccessToken(env.user.ID, env.user.Role, approver.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			return devices.ApproveQuickConnectAsSession(t.Context(), code, token, profileID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			devices, _, profileID := revocationDevice(t, env.recheckEnv, DeviceLoginPurposeRemote)
			quick, err := devices.StartQuickConnect(t.Context(), QuickConnectStartInput{DeviceName: "device-revocation-" + env.suffix, AppName: "Jellyfin Web"})
			if err != nil {
				t.Fatal(err)
			}
			if err := approve(t, devices, quick.Code, profileID); err != nil {
				t.Fatalf("approve: %v", err)
			}
			collected, err := devices.CollectQuickConnect(t.Context(), quick.Secret, nil)
			if err != nil || collected.TokenPair == nil {
				t.Fatalf("collect: %+v, %v", collected, err)
			}
			if openedVia, via := sessionKind(t, env, collected.TokenPair.SessionID); openedVia != models.SessionOpenedDemo || via == nil || *via {
				t.Fatalf("quick connect session opened_via = %q, via_device_sign_in = %s; want demo, false", openedVia, boolText(via))
			}
		})
	}
}

// sessionKind reads a session's opened_via and via_device_sign_in from its
// row: the session repository does not read opened_via back.
func sessionKind(t *testing.T, env *keyEnv, sessionID string) (string, *bool) {
	t.Helper()
	var openedVia string
	var via *bool
	if err := env.pool.QueryRow(t.Context(), `SELECT COALESCE(opened_via, ''), via_device_sign_in FROM auth_sessions WHERE id = $1`,
		sessionID).Scan(&openedVia, &via); err != nil {
		t.Fatal(err)
	}
	return openedVia, via
}

// boolText prints a nullable column for a failure message.
func boolText(v *bool) string {
	if v == nil {
		return "NULL"
	}
	return strconv.FormatBool(*v)
}

// TestNoOriginSessionOnDemoAccountDB: a session with no recorded origin on
// the account demo.username names is read as a demo session, by the rule
// demo sign-in and the marking migration use (trimmed as Go trims, matched
// without regard to case), and refused what a demo session is refused; its
// device approval gives the device a demo session. A blank or unset setting
// names no account, and a session with no recorded origin on another
// account, or a recorded password session on the demo account, keeps what it
// had. Regression: during a rolling deploy a server of the previous release
// opens demo sign-in sessions with no recorded origin after the migration
// marked the demo account's sessions, and once demo mode was off such a
// session could create an API key or link a provider.
func TestNoOriginSessionOnDemoAccountDB(t *testing.T) {
	env := newKeyEnv(t, "demonull")
	t.Cleanup(saveSettings(t, env.pool, demomode.SettingKey, demomode.UsernameKey, config.AuthAppKeySignInSettingKey))
	setDemoState(t, env, "false", false)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	visitor := env.localAccount(t, "demonull-visitor", models.RoleUser)
	other := env.localAccount(t, "demonull-other", models.RoleUser)
	noOrigin := env.loginSession(t, visitor, "", nil)
	password := env.loginSession(t, visitor, models.SessionOpenedPassword, nil)
	otherNoOrigin := env.loginSession(t, other, "", nil)
	ptr := func(s string) *string { return &s }
	for _, tc := range []struct {
		name     string
		setting  *string
		wantDemo bool
	}{
		{"named exactly", ptr(visitor.Username), true},
		{"case and surrounding white space differ", ptr("  " + strings.ToUpper(visitor.Username) + "\t　"), true},
		{"blank", ptr(" \t "), false},
		{"empty", ptr(""), false},
		{"unset", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setting == nil {
				env.exec(t, `DELETE FROM server_settings WHERE key = $1`, demomode.UsernameKey)
			} else {
				env.setSetting(t, demomode.UsernameKey, *tc.setting)
			}
			ctx := t.Context()
			wantVia := ""
			if tc.wantDemo {
				wantVia = models.SessionOpenedDemo
			}
			if origin, err := ReadSessionOrigin(ctx, env.pool, noOrigin); err != nil || origin.OpenedVia != wantVia {
				t.Fatalf("no-origin session on the demo account reads as %q (%v), want %q", origin.OpenedVia, err, wantVia)
			}
			err := SessionMayIssueCredential(ctx, env.pool, noOrigin)
			if tc.wantDemo != errors.Is(err, ErrSessionNotAllowed) || (!tc.wantDemo && err != nil) {
				t.Errorf("no-origin session on the demo account, issuing a credential: %v, refused want %v", err, tc.wantDemo)
			}
			for _, action := range []SessionAction{ActionManageKeys, ActionReadKeys} {
				if err := SessionAllows(ctx, env.pool, noOrigin, action); !errors.Is(err, ErrSessionNotAllowed) {
					t.Errorf("no-origin session on the demo account, action %d: %v, want ErrSessionNotAllowed", action, err)
				}
			}
			// getAppKeySessionAccess: a demo session gets no offer to sign
			// in again; a session older than the record does.
			access, err := ReadSessionKeyAccess(ctx, env.pool, noOrigin)
			if want := (SessionKeyAccess{SignInAgain: !tc.wantDemo}); err != nil || access != want {
				t.Errorf("no-origin session on the demo account, key access = %+v (%v), want %+v", access, err, want)
			}
			if err := SessionMayIssueCredential(ctx, env.pool, otherNoOrigin); err != nil {
				t.Errorf("no-origin session on another account, issuing a credential: %v", err)
			}
			if origin, err := ReadSessionOrigin(ctx, env.pool, otherNoOrigin); err != nil || origin.OpenedVia != "" {
				t.Errorf("no-origin session on another account reads as %q (%v)", origin.OpenedVia, err)
			}
			if err := SessionMayIssueCredential(ctx, env.pool, password); err != nil {
				t.Errorf("password session on the demo account, issuing a credential: %v", err)
			}
			if tc.name != "named exactly" && tc.name != "unset" {
				return
			}
			// The device the no-origin session approves collects a demo
			// session when that session reads as one.
			start, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "TV " + tc.name, DevicePlatform: "tvos"})
			if err != nil {
				t.Fatal(err)
			}
			if err := devices.Approve(WithClaims(ctx, noOrigin), DeviceLoginLookupInput{UserCode: start.UserCode}, visitor.ID); err != nil {
				t.Fatalf("approve: %v", err)
			}
			poll, err := devices.Poll(ctx, start.DeviceCode, "")
			if err != nil || poll.TokenPair == nil {
				t.Fatalf("collect: %+v, %v", poll, err)
			}
			wantDevice := models.SessionOpenedDeviceLogin
			if tc.wantDemo {
				wantDevice = models.SessionOpenedDemo
			}
			if openedVia, _ := sessionKind(t, env, poll.TokenPair.SessionID); openedVia != wantDevice {
				t.Errorf("device approved by the no-origin session collected %q, want %q", openedVia, wantDevice)
			}
		})
	}
}

package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// deviceLoginTestService builds a DeviceLoginService on the migrated database
// named by SILO_TEST_DATABASE_URL, plus one enabled account to approve with
// and a namer for this test's device names, which cleanup deletes by.
func deviceLoginTestService(t *testing.T) (*DeviceLoginService, *pgxpool.Pool, int, func(string) string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	// Room for a staged test's blocker, parties and poll on a 4-CPU runner.
	poolConfig.MaxConns = 16
	// A name of this test's own, so a staged wait counts only this test's
	// backends, never another test's waiting on a shared advisory lock.
	poolConfig.ConnConfig.RuntimeParams["application_name"] = fmt.Sprintf("silo-test-%d", time.Now().UnixNano())
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'x', 'user', true)
		RETURNING id`,
		"device-login-"+suffix, "device-login-"+suffix+"@example.invalid",
	).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM device_login_requests WHERE device_name LIKE $1`, "device-login-test-"+suffix+"%")
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM auth_sessions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, userID)
	})

	svc := NewDeviceLoginService(pool, NewUserRepository(pool), NewJWTService("device-login-test-secret", time.Hour, 24*time.Hour), NewSessionRepository(pool), nil, nil)
	name := func(label string) string { return "device-login-test-" + suffix + "-" + label }
	return svc, pool, userID, name
}

// TestDeviceLoginDenyApprovedByAnotherAccountDB: once one account approves,
// another account can no more deny the request than approve it, so the
// device still collects the approval. The approving account can still
// withdraw its own approval.
func TestDeviceLoginDenyApprovedByAnotherAccountDB(t *testing.T) {
	svc, pool, userID, name := deviceLoginTestService(t)
	ctx := t.Context()
	var otherID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'x', 'user', true)
		RETURNING id`,
		name("other"), name("other")+"@example.invalid",
	).Scan(&otherID); err != nil {
		t.Fatalf("insert other user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, otherID)
	})

	start, err := svc.Start(ctx, DeviceLoginStartInput{DeviceName: name("deny-other")})
	if err != nil {
		t.Fatal(err)
	}
	lookup := DeviceLoginLookupInput{UserCode: start.UserCode}
	if err := svc.Approve(ctx, lookup, userID, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.Approve(ctx, lookup, otherID, false); !errors.Is(err, ErrDeviceLoginConflict) {
		t.Fatalf("approve by another account error = %v", err)
	}
	if err := svc.Deny(ctx, lookup, otherID); !errors.Is(err, ErrDeviceLoginConflict) {
		t.Fatalf("deny by another account error = %v", err)
	}
	if poll, err := svc.Poll(ctx, start.DeviceCode, ""); err != nil || poll.TokenPair == nil {
		t.Fatalf("poll after another account's deny = %+v, %v", poll, err)
	}

	withdrawn, err := svc.Start(ctx, DeviceLoginStartInput{DeviceName: name("deny-own")})
	if err != nil {
		t.Fatal(err)
	}
	lookup = DeviceLoginLookupInput{UserCode: withdrawn.UserCode}
	if err := svc.Approve(ctx, lookup, userID, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.Deny(ctx, lookup, userID); err != nil {
		t.Fatalf("deny own approval error = %v", err)
	}
	if poll, err := svc.Poll(ctx, withdrawn.DeviceCode, ""); err != nil || poll.Status != DeviceLoginStatusDenied || poll.TokenPair != nil {
		t.Fatalf("poll after withdrawing = %+v, %v", poll, err)
	}
}

// testDeviceLoginBinding draws a binding secret and returns it with its
// binding, both unpadded base64url, as a TV makes them.
func testDeviceLoginBinding(t *testing.T) (secret, binding string) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(sum[:])
}

// deviceLoginRowState is what a poll can change on a stored request.
type deviceLoginRowState struct {
	status            string
	consumed, session bool
	updatedAt         time.Time
}

func readDeviceLoginRow(t *testing.T, pool *pgxpool.Pool, deviceName string) deviceLoginRowState {
	t.Helper()
	var st deviceLoginRowState
	if err := pool.QueryRow(t.Context(), `SELECT status, consumed_at IS NOT NULL, auth_session_id IS NOT NULL, updated_at
		FROM device_login_requests WHERE device_name = $1`, deviceName).Scan(&st.status, &st.consumed, &st.session, &st.updatedAt); err != nil {
		t.Fatal(err)
	}
	return st
}

// requireBindingMismatch polls deviceCode with each secret and requires the
// binding refusal every time.
func requireBindingMismatch(t *testing.T, svc *DeviceLoginService, label, deviceCode string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if poll, err := svc.Poll(t.Context(), deviceCode, secret); !errors.Is(err, ErrDeviceLoginBindingMismatch) || poll != nil {
			t.Fatalf("%s: poll with secret %q = %+v, %v", label, secret, poll, err)
		}
	}
}

// TestDeviceLoginSessionBindingDB: a request started with a binding shows it
// to the approver and is collected only by a poll carrying the secret it was
// made from. A poll without the secret or with another one is refused
// whatever the state, and leaves the request as it was.
func TestDeviceLoginSessionBindingDB(t *testing.T) {
	svc, pool, userID, name := deviceLoginTestService(t)
	ctx := t.Context()
	secret, binding := testDeviceLoginBinding(t)
	otherSecret, _ := testDeviceLoginBinding(t)
	// No secret, another device's secret, the binding itself, and a value
	// that is not base64url.
	wrong := []string{"", otherSecret, binding, "not base64url!"}

	for _, bad := range []string{binding[:42], binding + "=", "+" + binding[1:], binding + "A"} {
		if _, err := svc.Start(ctx, DeviceLoginStartInput{DeviceName: name("bad"), Binding: bad}); !errors.Is(err, ErrDeviceLoginBadBinding) {
			t.Fatalf("start with binding %q error = %v", bad, err)
		}
	}

	tv, err := svc.Start(ctx, DeviceLoginStartInput{DeviceName: name("tv"), Binding: binding})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := svc.Lookup(ctx, DeviceLoginLookupInput{UserCode: tv.UserCode}); err != nil || info.Binding != binding {
		t.Fatalf("lookup = %+v, %v", info, err)
	}
	requireBindingMismatch(t, svc, "pending", tv.DeviceCode, wrong...)
	if poll, err := svc.Poll(ctx, tv.DeviceCode, secret); err != nil || poll.Status != DeviceLoginStatusPending {
		t.Fatalf("pending poll with the secret = %+v, %v", poll, err)
	}
	if err := svc.Approve(ctx, DeviceLoginLookupInput{UserCode: tv.UserCode}, userID, false); err != nil {
		t.Fatal(err)
	}
	before := readDeviceLoginRow(t, pool, name("tv"))
	requireBindingMismatch(t, svc, "approved", tv.DeviceCode, wrong...)
	if after := readDeviceLoginRow(t, pool, name("tv")); after != before || after.status != DeviceLoginStatusApproved || after.consumed || after.session {
		t.Fatalf("refused polls changed the request: %+v, was %+v", after, before)
	}
	poll, err := svc.Poll(ctx, tv.DeviceCode, secret)
	if err != nil || poll.TokenPair == nil || poll.User == nil || poll.User.ID != userID {
		t.Fatalf("poll with the secret = %+v, %v", poll, err)
	}
	requireBindingMismatch(t, svc, "consumed", tv.DeviceCode, "")
	if session, err := svc.sessions.GetByID(ctx, poll.TokenPair.SessionID); err != nil || session.VerifiedLoginBinding != binding {
		t.Fatalf("session missing the verified pairing fingerprint: %v", err)
	}
}

package auth

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A route checks the main profile's PIN before its operation's transaction
// starts, and the transaction may then wait for the account. Each operation
// that creates lasting access checks the profile again under the account
// lock: it refuses when the PIN changed in between, when another write holds
// the profile's row, and when the profile is gone, and it changes nothing.
// With the profile as it now stands, each goes through.
func TestKeyOperationsRecheckActingProfileDB(t *testing.T) {
	env := newKeyEnv(t, "keyacting")
	ctx := t.Context()
	admin := env.localAccount(t, "keyacting-admin", models.RoleAdmin)
	person, _, _ := env.enroll(t, admin)
	claims := env.loginSession(t, admin, models.SessionOpenedPassword, nil)
	waiting, _ := env.introduceWaiting(t, person)
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, NewSessionRepository(env.pool), nil, nil)
	checked, current := env.mainProfileWithChangedPIN(t, admin)
	// No password yet, so adding one reaches the profile check.
	env.passwordless(t, admin)

	replacement := newTestKey(t)
	operations := []struct {
		name string
		run  func(ActingProfile) error
	}{
		{"enroll", func(acting ActingProfile) error {
			device := newTestKey(t)
			_, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
				KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
				PersonKey:  person.pub, Claims: claims, Acting: acting,
			})
			return err
		}},
		{"approve in advance", func(acting ActingProfile) error {
			_, binding := preapprovalSecret(t)
			_, err := devices.Preapprove(WithClaims(ctx, claims), DevicePreapprovalInput{DeviceName: "TV", Binding: binding, Acting: acting}, admin.ID)
			return err
		}},
		{"approve a waiting device", func(acting ActingProfile) error {
			return env.signIn.ApprovePendingKey(ctx, claims, waiting, acting)
		}},
		{"issue an app code", func(acting ActingProfile) error {
			_, err := env.signIn.IssueSessionAppCode(ctx, claims, acting, "")
			return err
		}},
		// A new person key refuses the devices the old one introduced, so
		// it follows every operation that needs them.
		{"replace the person key", func(acting ActingProfile) error {
			return env.signIn.ReplacePersonKey(ctx, claims, replacement.pub, acting)
		}},
		// Last: once it has a password, the account can't add one.
		{"add a password", func(acting ActingProfile) error {
			return env.signIn.AddPassword(ctx, claims, acting, "margin fossil quench")
		}},
	}
	refused := func(t *testing.T, why string, acting ActingProfile) {
		t.Helper()
		for _, op := range operations {
			if err := op.run(acting); !errors.Is(err, ErrActingProfileChanged) {
				t.Fatalf("%s, %s = %v, want ErrActingProfileChanged", op.name, why, err)
			}
		}
	}

	refused(t, "checked against the PIN before it changed", checked)
	refused(t, "as a profile that is gone", ActingProfile{ID: uuid.NewString()})

	setPrimary := func(primary bool) {
		t.Helper()
		if _, err := env.pool.Exec(ctx, `UPDATE user_profiles SET is_primary = $3 WHERE user_id = $1 AND id = $2`, admin.ID, checked.ID, primary); err != nil {
			t.Fatal(err)
		}
	}
	setPrimary(false)
	refused(t, "as a profile that is no longer the main one", current)
	setPrimary(true)

	// A profile write in progress: the operation doesn't wait for it.
	writer, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `UPDATE user_profiles SET name = 'Renamed' WHERE user_id = $1 AND id = $2`, admin.ID, checked.ID); err != nil {
		t.Fatal(err)
	}
	refused(t, "while another write holds the profile", current)
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if got := env.pendingIDs(t, claims); len(got) != 1 || got[0] != waiting {
		t.Fatalf("waiting keys after the refusals = %v, want [%s]", got, waiting)
	}
	var keys, preapprovals int
	var password bool
	if err := env.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM auth_device_keys WHERE user_id = $1 AND status = 'active'),
		(SELECT count(*) FROM device_login_requests WHERE approved_by_user_id = $1 AND preapproved_at IS NOT NULL),
		(SELECT password_hash IS NOT NULL FROM users WHERE id = $1)`,
		admin.ID).Scan(&keys, &preapprovals, &password); err != nil {
		t.Fatal(err)
	}
	if keys != 1 || preapprovals != 0 || password {
		t.Fatalf("after the refusals: %d active keys, %d sign-ins approved in advance, a password %v; want 1, 0 and none", keys, preapprovals, password)
	}

	for _, op := range operations {
		if err := op.run(current); err != nil {
			t.Fatalf("%s as the profile stands now: %v", op.name, err)
		}
	}
}

// mainProfileWithChangedPIN adds a main profile to user and changes its PIN.
// checked is the profile as a route saw it before the change; current is
// the profile as it now stands.
func (e *keyEnv) mainProfileWithChangedPIN(t *testing.T, user *models.User) (checked, current ActingProfile) {
	t.Helper()
	ctx := t.Context()
	checked = ActingProfile{ID: uuid.NewString()}
	if _, err := e.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name, is_primary, pin_hash)
		VALUES ($1, $2, 'Main', true, 'hash-of-1234')`, checked.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	current = checked
	if err := e.pool.QueryRow(ctx, `UPDATE user_profiles SET pin_hash = 'hash-of-4321'
		WHERE user_id = $1 AND id = $2 RETURNING pin_revision`, user.ID, checked.ID).Scan(&current.PINRevision); err != nil {
		t.Fatal(err)
	}
	if current.PINRevision == checked.PINRevision {
		t.Fatal("changing the PIN did not advance its revision")
	}
	return checked, current
}

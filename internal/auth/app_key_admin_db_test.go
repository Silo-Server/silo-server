package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// seededKeys are a person key, an active device key and a waiting device
// key on one account.
type seededKeys struct {
	person, device, waiting string
}

// seedKeys gives userID a live person key (keeping one it already has), an
// active device key and a waiting one, stored directly.
func (e *keyEnv) seedKeys(t *testing.T, userID int) seededKeys {
	t.Helper()
	ctx := t.Context()
	person, err := e.signIn.keys.UnrevokedPersonKey(ctx, userID)
	if errors.Is(err, ErrAppKeyNotFound) {
		person, err = e.signIn.keys.InsertPersonKey(ctx, NewPersonKey{UserID: userID, PublicKey: newTestKey(t).pub, EnrolledVia: models.AppKeyEnrolledSession})
	}
	if err != nil {
		t.Fatal(err)
	}
	out := seededKeys{person: person.ID}
	for _, status := range []string{models.DeviceKeyStatusActive, models.DeviceKeyStatusPending} {
		key, err := e.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: userID, PublicKey: newTestKey(t).pub, Kind: models.DeviceKeyKindDevice,
			Name: "Seeded " + status, Status: status, EnrolledVia: models.AppKeyEnrolledIntroduce, PersonKeyID: &person.ID})
		if err != nil {
			t.Fatal(err)
		}
		if status == models.DeviceKeyStatusActive {
			out.device = key.ID
		} else {
			out.waiting = key.ID
		}
	}
	return out
}

// serverOwner returns the server's Owner, making one of the env's admin
// accounts the Owner when the database has none. Only one account can be
// the Owner, so a test shares the one that exists.
func (e *keyEnv) serverOwner(t *testing.T) int {
	t.Helper()
	ctx := t.Context()
	var id int
	err := e.pool.QueryRow(ctx, `SELECT id FROM users WHERE is_owner`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		owner := e.localAccount(t, "adminkeys-owner", models.RoleAdmin)
		if _, err := e.pool.Exec(ctx, `UPDATE users SET is_owner = true WHERE id = $1`, owner.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.WithoutCancel(ctx), `UPDATE users SET is_owner = false WHERE id = $1`, owner.ID)
		})
		return owner.ID
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Who may change another account's keys, one row per operation per kind of
// caller: any administrator acts on an ordinary account and on their own,
// only the Owner on another administrator, nobody but the Owner on the
// Owner, and a disabled administrator or an account that is not an
// administrator on none. A key of another account and a missing account are
// not found. Which account a scoped API key or "view as user" acts as is
// handlers.TestAdminKeyActor.
func TestAdminAppKeyAuthorityDB(t *testing.T) {
	env := newKeyEnv(t, "adminkeyauth")
	admin := env.localAccount(t, "adminkeyauth-admin", models.RoleAdmin)
	otherAdmin := env.localAccount(t, "adminkeyauth-other", models.RoleAdmin)
	user := env.localAccount(t, "adminkeyauth-user", models.RoleUser)
	owner := env.serverOwner(t)
	disabled := env.localAccount(t, "adminkeyauth-disabled", models.RoleAdmin)
	if _, err := env.pool.Exec(t.Context(), `UPDATE users SET enabled = false WHERE id = $1`, disabled.ID); err != nil {
		t.Fatal(err)
	}
	stranger := env.seedKeys(t, otherAdmin.ID)

	ops := []struct {
		name string
		call func(ctx context.Context, actor, target int, keys seededKeys) error
	}{
		{"revoke device key", func(ctx context.Context, actor, target int, keys seededKeys) error {
			return env.signIn.AdminRevokeDeviceKey(ctx, actor, target, keys.device)
		}},
		{"revoke person key", func(ctx context.Context, actor, target int, _ seededKeys) error {
			return env.signIn.AdminRevokePersonKey(ctx, actor, target)
		}},
		{"deny waiting key", func(ctx context.Context, actor, target int, keys seededKeys) error {
			return env.signIn.AdminDenyPendingKey(ctx, actor, target, keys.waiting)
		}},
	}
	callers := []struct {
		name          string
		actor, target int
		// seed gives the target keys first; refused rows act on made-up IDs.
		seed bool
		// keys overrides the seeded IDs, for a key of another account.
		keys *seededKeys
		want error
	}{
		{name: "the Owner on another admin", actor: owner, target: otherAdmin.ID, seed: true},
		{name: "an admin on an ordinary account", actor: admin.ID, target: user.ID, seed: true},
		{name: "an admin on their own account", actor: admin.ID, target: admin.ID, seed: true},
		{name: "an admin on another admin", actor: admin.ID, target: otherAdmin.ID, want: ErrAdminProtected},
		{name: "an admin on the Owner", actor: admin.ID, target: owner, want: ErrOwnerProtected},
		{name: "an account that is not an admin", actor: user.ID, target: user.ID, want: ErrAdminProtected},
		{name: "a disabled admin on an ordinary account", actor: disabled.ID, target: user.ID, want: ErrAdminProtected},
		{name: "a key of another account", actor: admin.ID, target: user.ID, keys: &stranger, want: ErrAppKeyNotFound},
		{name: "a missing account", actor: admin.ID, target: -1, want: ErrNotFound},
	}
	for _, op := range ops {
		for _, tc := range callers {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				keys := seededKeys{person: uuid.NewString(), device: uuid.NewString(), waiting: uuid.NewString()}
				if tc.seed {
					keys = env.seedKeys(t, tc.target)
				}
				if tc.keys != nil {
					keys = *tc.keys
				}
				want := tc.want
				// The person key is the account's own, so naming another
				// account's keys doesn't apply to it.
				if op.name == "revoke person key" && tc.keys != nil {
					want = nil
				}
				if err := op.call(t.Context(), tc.actor, tc.target, keys); !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			})
		}
	}
}

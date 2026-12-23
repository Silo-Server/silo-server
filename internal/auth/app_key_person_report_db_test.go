package auth

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A person key this server revoked is never taken again while the account
// that held it exists: not by enroll, an app code's redeem or a replace, on
// its own account or another. Nothing prunes revoked rows; deleting the
// account deletes them, and then the key may be enrolled again. A cleanup
// job for key rows would break this, and this test with it.
func TestRevokedPersonKeyIsNeverTakenAgainDB(t *testing.T) {
	env := newKeyEnv(t, "keyreuse")
	ctx := t.Context()
	holder := env.localAccount(t, "keyreuse-holder", models.RoleUser)
	revoked, _, _ := env.enroll(t, holder)
	if err := env.signIn.keys.RevokePersonKey(ctx, holder.ID); err != nil {
		t.Fatal(err)
	}
	other := env.localAccount(t, "keyreuse-other", models.RoleUser)

	for _, account := range []*models.User{holder, other} {
		device := newTestKey(t)
		_, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
			KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: revoked, device: &device}),
			PersonKey:  revoked.pub, Claims: env.loginSession(t, account, models.SessionOpenedPassword, nil),
		})
		if !errors.Is(err, ErrAppKeyAlreadyEnrolled) {
			t.Fatalf("enroll on account %d: %v", account.ID, err)
		}
		issued, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, account, models.SessionOpenedPassword, nil), ActingProfile{})
		if err != nil {
			t.Fatal(err)
		}
		var enrolled *KeyEnrolledError
		if _, _, err := env.redeemCode(t, revoked, issued.Code); !errors.As(err, &enrolled) || enrolled.Member != KeyMemberPerson {
			t.Fatalf("app code redeem on account %d: %v", account.ID, err)
		}
		if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, account, models.SessionOpenedPassword, nil), revoked.pub, ActingProfile{}); !errors.Is(err, ErrAppKeyAlreadyEnrolled) {
			t.Fatalf("replace on account %d: %v", account.ID, err)
		}
	}

	if _, err := NewUserRepository(env.pool).MutateAdminAccount(ctx, holder.ID, -1, nil,
		func(*models.User, pgx.Tx) (bool, error) { return true, nil }); err != nil {
		t.Fatalf("delete the account: %v", err)
	}
	if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, other, models.SessionOpenedPassword, nil), revoked.pub, ActingProfile{}); err != nil {
		t.Fatalf("enrolling the key once its account is gone: %v", err)
	}
}

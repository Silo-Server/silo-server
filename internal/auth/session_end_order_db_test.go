package auth

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Promotion to administrator withdraws every device sign-in the account
// approved that no device has collected, in advance or at the moment:
// collecting one afterwards is refused with no session.
func TestPromotionWithdrawsApprovalsDB(t *testing.T) {
	svc, pool, _, name := deviceLoginTestService(t)
	ctx := t.Context()
	users := NewUserRepository(pool)
	promote := func(ctx context.Context, id int) error {
		_, err := users.MutateAdminAccount(ctx, id, -1, &models.UpdateUserInput{Role: new(models.RoleAdmin)},
			func(*models.User, pgx.Tx) (bool, error) { return false, nil })
		return err
	}
	account := func(label string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, enabled)
			VALUES ($1, $2, 'x', 'user', true) RETURNING id`, name(label), name(label)+"@example.invalid").Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	approvals := []struct {
		name    string
		approve func(t *testing.T, id int, label string) (code, secret string)
	}{
		{"in advance", func(t *testing.T, id int, label string) (string, string) {
			approver := preapprovalApprover(t, svc, id, nil, nil)
			secret, binding := preapprovalSecret(t)
			created, err := svc.Preapprove(approver, DevicePreapprovalInput{DeviceName: name(label), Binding: binding}, id)
			if err != nil {
				t.Fatal(err)
			}
			return created.DeviceCode, secret
		}},
		{"at the moment", func(t *testing.T, id int, label string) (string, string) {
			start, err := svc.Start(ctx, DeviceLoginStartInput{DeviceName: name(label)})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Approve(ctx, DeviceLoginLookupInput{UserCode: start.UserCode}, id, false); err != nil {
				t.Fatal(err)
			}
			return start.DeviceCode, ""
		}},
	}
	for _, kind := range approvals {
		t.Run(kind.name, func(t *testing.T) {
			// Approve, promote, collect.
			promoted := account(kind.name + " promoted")
			code, secret := kind.approve(t, promoted, kind.name+" before promotion")
			if err := promote(ctx, promoted); err != nil {
				t.Fatal(err)
			}
			if poll, err := svc.Poll(ctx, code, secret); err != nil || poll.TokenPair != nil || poll.Status != DeviceLoginStatusDenied {
				t.Fatalf("collect after promotion = %+v, %v; want denied with no session", poll, err)
			}

		})
	}
}

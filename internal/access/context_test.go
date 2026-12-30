package access

import "testing"

// The account a request resolved answers for itself only. A title page asks
// for the account it is serving, and an administrator's own permission must
// not decide what another account's page shows, such as file paths.
func TestResolvedAccountAnswersOnlyForItself(t *testing.T) {
	const admin, viewer = 1, 2
	ctx := SetResolvedUserPolicy(t.Context(), ResolvedUserPolicy{
		UserID: admin, Resolved: true, Enabled: true, Permissions: []string{"metadata_curation"},
	})
	if account, ok := GetResolvedAccount(ctx, admin); !ok || account.UserID != admin || len(account.Permissions) != 1 {
		t.Errorf("the resolved account = %+v, %t, want the one the request resolved", account, ok)
	}
	if account, ok := GetResolvedAccount(ctx, viewer); ok || account.Enabled || len(account.Permissions) != 0 {
		t.Errorf("another account = %+v, %t, want none", account, ok)
	}
	if policy, ok := GetResolvedUserPolicy(ctx, viewer); ok {
		t.Errorf("another account's policy = %+v, want none", policy)
	}
}

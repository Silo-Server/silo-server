package auth

import (
	"errors"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// TestProviderRecheckRefusalStopsSessionOfResolvedSignInDB: a sign-in
// resolves, then a re-check refuses the account before the sign-in's session
// is created. The session must not open after the refusal.
func TestProviderRecheckRefusalStopsSessionOfResolvedSignInDB(t *testing.T) {
	env := newRecheckEnv(t, "refused_before_session", "")
	ctx := t.Context()
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_NOT_PERMITTED, "")
	if checkStatus, _, err := env.recheck.recheck(ctx, env.identityState(t), 0, false); err != nil || checkStatus != CheckStatusNotPermitted {
		t.Fatalf("re-check = %q, %v", checkStatus, err)
	}
	_, err := env.svc.OpenIdentitySession(ctx, nil, IdentitySession{UserID: env.user.ID, IdentityID: env.identityID, DeviceName: "refused-test", Evidence: EvidenceProvider})
	if !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("session after the refusal = %v, want ErrNotPermitted", err)
	}
}

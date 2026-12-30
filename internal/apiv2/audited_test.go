package apiv2

import (
	"slices"
	"testing"
)

// TestAuditedOperationsAreExplicit pins the operations outside /admin that
// record domain audit rows. Adding one is a deliberate audit-contract change:
// update docs/admin-api.md ("Account and permission audit details") with it.
func TestAuditedOperationsAreExplicit(t *testing.T) {
	var got []string
	for _, op := range DeclaredOperations() {
		if op.Audited {
			got = append(got, op.OperationID)
		}
	}
	slices.Sort(got)
	want := []string{"addAccountPassword", "allowCollection", "allowCollectionTitles", "allowServerCollection", "allowTitle", "approvePendingAppKey", "beginTOTPEnrollment", "changePassword", "completeAppSignInSecondFactor", "completeLoginSecondFactor", "completePasswordReset", "completePasswordResetLink", "confirmTOTPEnrollment", "continueAppSignIn", "createAppCode", "createPersonalAPIKey", "createProfile", "deleteProfile", "deleteSession", "denyPendingAppKey", "disallowCollection", "disallowServerCollection", "disallowTitle", "endImpersonation", "enrollAppKeys", "enrollDirectConnectionDevice", "introduceAppKey", "patchAllowedTitles", "preapproveDeviceLogin", "putPasskeyApproval", "putProfileSet", "redeemAppCode", "redeemAppKeyGrant", "redeemSignInLink", "regenerateRecoveryCodes", "removeTOTP", "replacePersonKey", "revokePersonalAPIKey", "setSignInLinkPassword", "signInWithAppKey", "updateProfile", "verifySecondFactor"}
	if !slices.Equal(got, want) {
		t.Fatalf("audited operations = %v, want %v", got, want)
	}
}

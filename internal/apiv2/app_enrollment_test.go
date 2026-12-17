package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A client that cached yesterday's capabilities must get the same answer
// as one deciding what to offer today.
func TestExistingAppKeysOnly(t *testing.T) {
	keys := &fakeAppKeys{enabled: true, existingOnly: true}
	deps := appKeyDeps(keys)
	deps.Invitations = fixtureInvitations()
	h := NewHandler(deps)
	rec := do(t, h, http.MethodGet, Prefix+"/auth/keys/capability", "", nil)
	var caps AppKeyCapability
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil || rec.Code != 200 || caps.State != StateAvailable || !caps.SignIn || !caps.Introduce || caps.Enroll || caps.AppCodes || caps.Grants {
		t.Errorf("expected only returning devices and recovery: %s", rec.Body)
	}
	rec = do(t, h, http.MethodPost, Prefix+"/invitations/lookup", `{"token":"pending"}`, nil)
	var lookup InvitationLookup
	if err := json.Unmarshal(rec.Body.Bytes(), &lookup); err != nil || rec.Code != 200 || lookup.AppJoin || !lookup.PasswordJoin || !lookup.AcceptanceAvailable {
		t.Errorf("expected ordinary join only: %s", rec.Body)
	}
	keyBody := `{"person_key":"` + testPersonKey + `","message":` + testEnvelope + `}`
	for _, tc := range []struct {
		path, body string
		headers    map[string]string
	}{
		{"/invitations/app-code", `{"token":"pending","username":"sam"}`, nil},
		{"/auth/app-codes", `{}`, mainProfile(memberToken)},
		{"/auth/app-codes/redeem", keyBody, nil},
		{"/auth/keys/enroll", keyBody, mainProfile(memberToken)},
		{"/auth/grants/redeem", testEnvelope, nil},
	} {
		t.Run(tc.path, func(t *testing.T) {
			requireProblem(t, do(t, h, http.MethodPost, Prefix+tc.path, tc.body, tc.headers), TypeCapabilityDisabled)
		})
	}
	if keys.calls != 0 {
		t.Fatalf("unexpected enrollment calls: %d", keys.calls)
	}
}

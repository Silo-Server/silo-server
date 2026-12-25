package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// fakeProfileSets records the command it was asked to apply.
type fakeProfileSets struct {
	unsupported bool
	// applyErr is the service's refusal; a refused set is not counted as
	// applied.
	applyErr error
	calls    int
	cmd      handlers.ProfileSetCommand
}

func (f *fakeProfileSets) ProfileSetSupported() bool { return !f.unsupported }

func (f *fakeProfileSets) ApplyProfileSet(_ context.Context, cmd handlers.ProfileSetCommand) (handlers.ProfileSetResult, error) {
	if f.applyErr != nil {
		return handlers.ProfileSetResult{}, f.applyErr
	}
	f.calls++
	f.cmd = cmd
	return handlers.ProfileSetResult{Version: 1}, nil
}

func (f *fakeProfileSets) HeldProfileSet(context.Context, int) (handlers.ProfileSetHeld, error) {
	panic("unused")
}

// profileSetKeys answers a verified signed set for account 1, or verifyErr.
type profileSetKeys struct {
	*fakeAppKeys
	verifyErr  error
	sessionErr error
}

func (k *profileSetKeys) VerifyProfileSet(context.Context, auth.KeyRequest) (*auth.ProfileSetAuthority, error) {
	if k.verifyErr != nil {
		return nil, k.verifyErr
	}
	return &auth.ProfileSetAuthority{UserID: 1, PersonKeyID: "verified-kid", Set: []byte(testSet)}, nil
}

func (k *profileSetKeys) SessionMayManageKeys(context.Context, *auth.Claims) error {
	return k.sessionErr
}

// testSet is a well-formed set with a member a newer app might add.
const testSet = `{"version":1,"base_version":0,"intent":"join","selected":[{"sync_id":"0f8fad5b-d9cb-469f-a165-70867728950e","name":"Sam","picture":"","pin":{"keep":true},"is_child":false,"max_content_rating":"","max_advisory_age":null,"require_advisory_age":false,"requests_blocked":false,"settings":{},"a_newer_member":1}]}`

const testSessionSet = `{"set":` + testSet + `}`

// testOpenSessionSet carries members a newer app might add to the set and
// to a PIN, and a 64-character name padded with spaces.
var testOpenSessionSet = `{"set":{"version":1,"base_version":0,"intent":"join","future":true,"selected":[{"sync_id":"0f8fad5b-d9cb-469f-a165-70867728950e","name":"  ` +
	strings.Repeat("n", 64) + `  ","picture":"","pin":{"keep":true,"future":1},"is_child":false,"max_content_rating":"","max_advisory_age":null,"require_advisory_age":false,"requests_blocked":false,"settings":{}}]}}`

// TestPutProfileSetAuthority: who may send a profile set, in which form. It
// catches an admin account changed by a signature alone, a held-back
// session (another app, a TV, an administrator acting as the account)
// sending one, the switch closing the session form, and a stale profile
// header refusing a signed set.
func TestPutProfileSetAuthority(t *testing.T) {
	keys := &profileSetKeys{}
	sets := &fakeProfileSets{}
	settings := &fakeSettings{}
	deps := appKeyDeps(keys)
	deps.ProfileSet, deps.DemoSettings = sets, settings
	h := NewHandler(deps)
	for _, tc := range []struct {
		name       string
		body       string
		headers    map[string]string
		enabled    bool
		verifyErr  error
		sessionErr error
		sets       fakeProfileSets
		want       ProblemType
		signed     bool
		demo       bool
	}{
		{name: "signed form in demo mode", body: testEnvelope, enabled: true, demo: true, want: TypePermissionDenied},
		{name: "session form in demo mode", body: testSessionSet, demo: true, headers: map[string]string{"Authorization": "Bearer " + memberToken, profileHeader: "p-owner"}, want: TypePermissionDenied},
		{name: "unknown set and pin members, padded name", body: testOpenSessionSet, headers: map[string]string{"Authorization": "Bearer " + memberToken, profileHeader: "p-owner"}},
		{name: "API key in the session form", body: testSessionSet, headers: bearer(apiKeyToken), want: TypeAuthenticationRequired},
		{name: "admin account by signature", body: testEnvelope, enabled: true, verifyErr: auth.ErrProfileSetAdminAccount, want: TypePermissionDenied},
		{name: "admin account by session", body: testSessionSet, headers: map[string]string{"Authorization": "Bearer " + adminToken, profileHeader: "p-owner"}},
		{name: "switch off, signed", body: testEnvelope, want: TypeCapabilityDisabled},
		{name: "switch off, session", body: testSessionSet, headers: map[string]string{"Authorization": "Bearer " + memberToken, profileHeader: "p-owner"}},
		{name: "held-back session", body: testSessionSet, headers: bearer(memberToken), sessionErr: auth.ErrSessionNotAllowed, want: TypePermissionDenied},
		{name: "session form without a session", body: testSessionSet, want: TypeAuthenticationRequired},
		// A client reads 401 as signed out; this session is only told to
		// change its temporary password first.
		{name: "session form, session must change its password", body: testSessionSet,
			headers: map[string]string{"Authorization": "Bearer " + temporaryPasswordToken, profileHeader: "p-owner"}, want: TypePasswordChangeRequired},
		{name: "session form, unknown token", body: testSessionSet, headers: bearer("tok-unknown"), want: TypeAuthenticationRequired},
		{name: "session form, ended session", body: testSessionSet, headers: bearer(expiredToken), want: TypeAuthenticationRequired},
		{name: "signed with a session that must change its password", body: testEnvelope, enabled: true, signed: true,
			headers: bearer(temporaryPasswordToken)},
		{name: "session form not as the main profile", body: testSessionSet, headers: map[string]string{"Authorization": "Bearer " + memberToken, profileHeader: "p-owner"},
			sets: fakeProfileSets{applyErr: handlers.ErrProfileSetNotMainProfile}, want: TypeMainProfileRequired},
		{name: "main profile PIN not proven", body: testSessionSet, headers: map[string]string{"Authorization": "Bearer " + householdToken, profileHeader: "p-primary-locked"}, want: TypeProfileVerificationRequired},
		{name: "both forms", body: `{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9","sig":"c2ln","set":{"version":1,"base_version":0,"intent":"join","selected":[]}}`, enabled: true, want: TypeValidationFailed},
		{name: "neither form", body: `{}`, enabled: true, want: TypeValidationFailed},
		{name: "store without profile sets", body: testSessionSet, sets: fakeProfileSets{unsupported: true}, want: TypeCapabilityUnsupported},
		{name: "signed with a stale profile header", body: testEnvelope, enabled: true, signed: true,
			headers: map[string]string{"Authorization": "Bearer " + memberToken, profileHeader: "p-gone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*keys = profileSetKeys{fakeAppKeys: &fakeAppKeys{enabled: tc.enabled}, verifyErr: tc.verifyErr, sessionErr: tc.sessionErr}
			*sets = tc.sets
			settings.demo = tc.demo
			rec := do(t, h, http.MethodPut, Prefix+"/profiles/set", tc.body, tc.headers)
			if tc.want != (ProblemType{}) {
				requireProblem(t, rec, tc.want)
				if sets.calls != 0 {
					t.Fatal("the set was applied")
				}
				return
			}
			wantKey := ""
			if tc.signed {
				wantKey = "verified-kid"
			}
			if rec.Code != http.StatusOK || sets.calls != 1 || sets.cmd.PersonKeyID != wantKey {
				t.Fatalf("status %d, calls %d, cmd %+v: %s", rec.Code, sets.calls, sets.cmd, rec.Body.String())
			}
		})
	}
}

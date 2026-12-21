package apiv2

import (
	"context"
	"crypto/mlkem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// mainProfile is tok's request acting as account 1's (and account 2's)
// primary profile, which has no PIN.
func mainProfile(tok string) map[string]string {
	return with(bearer(tok), "X-Profile-Id", "p-owner")
}

// lockedAdminHouseholds gives account 2 (an administrator) a PIN-protected
// primary profile; every other account is as fakeHouseholds has it.
type lockedAdminHouseholds struct{ fakeHouseholds }

func (h lockedAdminHouseholds) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	if userID == 2 {
		return fakeHouseholdStore{profiles: []userstore.Profile{{ID: "p-primary-locked", IsPrimary: true, PINHash: "hash"}}}, nil
	}
	return h.fakeHouseholds.ForUser(ctx, userID)
}

// twoProfileAdminHouseholds gives account 2 (an administrator) two profiles,
// neither protected.
type twoProfileAdminHouseholds struct{ fakeHouseholds }

func (h twoProfileAdminHouseholds) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	if userID == 2 {
		return fakeHouseholdStore{profiles: []userstore.Profile{{ID: "p-owner", IsPrimary: true}, {ID: "p-second"}}}, nil
	}
	return h.fakeHouseholds.ForUser(ctx, userID)
}

const putApprovalBody = `{"person_key_id":"PgujdSfBbNNyXngLWCsOgw","tag":"8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA","key":"` + testPersonKey + `"}`

const retireApprovalBody = `{"person_key_id":"PgujdSfBbNNyXngLWCsOgw","tag":"8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA"}`

const pendingKeyPath = "/auth/keys/pending/0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11"

// keyCreatingRoutes are the app key routes that need the verified main
// profile.
func keyCreatingRoutes() []struct{ method, path, body string } {
	enrollBody := `{"person_key":"` + testPersonKey + `","message":{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9","sig":"c2ln","device_sig":"c2ln"}}`
	return []struct{ method, path, body string }{
		{method: http.MethodPost, path: "/auth/keys/enroll", body: enrollBody},
		{method: http.MethodPut, path: "/auth/keys/person", body: `{"person_key":"` + testPersonKey + `"}`},
		{method: http.MethodPost, path: pendingKeyPath + "/approve", body: `{}`},
		{method: http.MethodPut, path: "/auth/keys/passkey-approval", body: putApprovalBody},
		{method: http.MethodPost, path: "/auth/app-codes", body: `{}`},
	}
}

// Enrolling keys, replacing the person key and approving a waiting device
// give lasting access to the account every profile of the household shares,
// so only the household's main profile, verified with its PIN when it has
// one, may: a secondary profile and an unverified main profile are refused
// before the service runs. A request that names no profile passes only from
// an administrator account with a single unprotected profile; with several
// profiles, or a PIN, an administrator names the main profile like anyone.
func TestKeyCreatingRoutesNeedVerifiedMainProfile(t *testing.T) {
	keys := &fakeAppKeys{}
	h := NewHandler(appKeyDeps(keys))
	routes := keyCreatingRoutes()
	locked := with(bearer(householdToken), "X-Profile-Id", "p-primary-locked")
	for _, tc := range []struct {
		name       string
		headers    map[string]string
		households userstore.UserStoreProvider
		refused    *ProblemType
	}{
		{name: "secondary profile", headers: with(bearer(householdToken), "X-Profile-Id", "p-kid"), refused: &TypeMainProfileRequired},
		{name: "main profile with a PIN, unverified", headers: locked, refused: &TypeProfileVerificationRequired},
		{name: "main profile with a PIN, verified", headers: with(locked, "X-Profile-Token", "ptok")},
		{name: "main profile without a PIN", headers: mainProfile(memberToken)},
		{name: "one profile without a PIN, no header, not an administrator", headers: bearer(memberToken), refused: &TypeMainProfileRequired},
		{name: "one profile without a PIN, no header, administrator", headers: bearer(adminToken)},
		{name: "main profile with a PIN, no header, administrator", headers: bearer(adminToken), households: lockedAdminHouseholds{}, refused: &TypeMainProfileRequired},
		{name: "two profiles without a PIN, no header, administrator", headers: bearer(adminToken), households: twoProfileAdminHouseholds{}, refused: &TypeMainProfileRequired},
		{name: "two profiles without a PIN, main profile named, administrator", headers: mainProfile(adminToken), households: twoProfileAdminHouseholds{}},
	} {
		for _, route := range routes {
			t.Run(tc.name+" "+route.path, func(t *testing.T) {
				*keys = fakeAppKeys{enabled: true, households: tc.households, err: auth.ErrPersonKeyConflict, pendingErr: auth.ErrPersonKeyConflict}
				rec := do(t, h, route.method, Prefix+route.path, route.body, tc.headers)
				if tc.refused != nil {
					requireProblem(t, rec, *tc.refused)
					if keys.calls != 0 {
						t.Fatal("the service ran for a refused profile")
					}
					return
				}
				if keys.calls != 1 {
					t.Fatalf("status = %d, calls %d: %s", rec.Code, keys.calls, rec.Body.String())
				}
			})
		}
	}
}

// A session that may not manage keys (a TV's, another app's, one with no
// record of how it opened) is told so whatever profile it names. Were the
// profile checked first, it would be sent to switch profile and prove a PIN,
// and then be refused anyway.
func TestKeyCreatingRoutesRefuseTheSessionBeforeTheProfile(t *testing.T) {
	secondary := with(bearer(householdToken), "X-Profile-Id", "p-kid")
	keys := &fakeAppKeys{enabled: true, manageErr: auth.ErrSessionNotAllowed}
	h := NewHandler(appKeyDeps(keys))
	for _, route := range keyCreatingRoutes() {
		t.Run(route.path, func(t *testing.T) {
			keys.calls = 0
			for _, headers := range []map[string]string{secondary, bearer(householdToken)} {
				requireProblem(t, do(t, h, route.method, Prefix+route.path, route.body, headers), TypePermissionDenied)
			}
			if keys.calls != 0 {
				t.Fatal("the service ran for a refused session")
			}
		})
	}
}

// The route checks the main profile before the operation's transaction, so
// it hands the operation the profile it checked, to be checked again under
// the account lock. A request that named no profile hands over none. An
// operation that finds the profile changed answers
// profile_verification_required, and the app verifies the profile again.
func TestKeyCreatingRoutesPassTheCheckedProfile(t *testing.T) {
	reply, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	// Enrollment seals a reply after the profile check succeeds.
	enrolled := &handlers.AppKeyAnswer{Result: &auth.KeySignInResult{
		Status: appkeys.ReplySignedIn, User: &models.User{ID: 2},
		DeviceID: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11",
		ReplyKey: reply.EncapsulationKey(), Challenge: make([]byte, appkeys.ChallengeSize),
	}}
	keys := &fakeAppKeys{}
	h := NewHandler(appKeyDeps(keys))
	verified := with(with(bearer(householdToken), "X-Profile-Id", "p-primary-locked"), "X-Profile-Token", "ptok")
	for _, route := range keyCreatingRoutes() {
		t.Run(route.path, func(t *testing.T) {
			*keys = fakeAppKeys{enabled: true, err: auth.ErrActingProfileChanged, pendingErr: auth.ErrActingProfileChanged, appCodeErr: auth.ErrActingProfileChanged}
			requireProblem(t, do(t, h, route.method, Prefix+route.path, route.body, verified), TypeProfileVerificationRequired)
			if keys.acting.ID != "p-primary-locked" {
				t.Fatalf("the operation got profile %q, want the one the route checked", keys.acting.ID)
			}
			*keys = fakeAppKeys{enabled: true, acting: auth.ActingProfile{ID: "unset"}, answer: enrolled}
			rec := do(t, h, route.method, Prefix+route.path, route.body, bearer(adminToken))
			if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
				t.Fatalf("with no profile named: %d %s", rec.Code, rec.Body)
			}
			if keys.calls != 1 || keys.acting != (auth.ActingProfile{}) {
				t.Fatalf("with no profile named: calls %d, profile %+v", keys.calls, keys.acting)
			}
		})
	}
	// Adding a password goes to the account service, not the key service.
	t.Run("/account/password/add", func(t *testing.T) {
		add := func(addErr error, headers map[string]string) (*httptest.ResponseRecorder, []auth.ActingProfile) {
			deps := appKeyDeps(&fakeAppKeys{enabled: true})
			var added []auth.ActingProfile
			accounts := deps.Accounts.(fakeAccounts)
			accounts.added, accounts.addErr = &added, addErr
			deps.Accounts = accounts
			return do(t, NewHandler(deps), http.MethodPost, Prefix+"/account/password/add", `{"new_password":"margin fossil quench"}`, headers), added
		}
		rec, added := add(auth.ErrActingProfileChanged, verified)
		requireProblem(t, rec, TypeProfileVerificationRequired)
		if len(added) != 1 || added[0].ID != "p-primary-locked" {
			t.Fatalf("the operation got %+v, want the profile the route checked", added)
		}
		if _, added = add(nil, bearer(adminToken)); len(added) != 1 || added[0] != (auth.ActingProfile{}) {
			t.Fatalf("with no profile named: %+v", added)
		}
	})
}

// The waiting-device routes need the account's own login session: an API
// key, an administrator acting as the account and a remote-playback session
// are refused before the service runs. Sessions the service refuses (a TV's,
// another app's, one with no record of how it opened; an account no longer
// an administrator) keep their 403, and a key that can't be decided is 404.
func TestPendingKeyRoutesRefusals(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{method: http.MethodGet, path: "/auth/keys/pending"},
		{method: http.MethodPost, path: pendingKeyPath + "/approve", body: `{}`},
		{method: http.MethodPost, path: pendingKeyPath + "/deny", body: `{}`},
	}
	keys := &fakeAppKeys{}
	h := NewHandler(appKeyDeps(keys))
	for _, route := range routes {
		for _, token := range []string{apiKeyToken, impersonatedToken, remotePlaybackToken} {
			t.Run(token+" "+route.method+" "+route.path, func(t *testing.T) {
				*keys = fakeAppKeys{enabled: true}
				requireProblem(t, do(t, h, route.method, Prefix+route.path, route.body, bearer(token)), TypePermissionDenied)
				if keys.calls != 0 {
					t.Fatal("service ran")
				}
			})
		}
		for _, tc := range []struct {
			err  error
			want ProblemType
		}{
			{err: auth.ErrSessionNotAllowed, want: TypePermissionDenied},
			{err: auth.ErrApproverNotAdmin, want: TypePermissionDenied},
			{err: auth.ErrAppKeyNotFound, want: TypeNotFound},
		} {
			if route.method == http.MethodGet && tc.want == TypeNotFound {
				continue
			}
			t.Run(tc.err.Error()+" "+route.method+" "+route.path, func(t *testing.T) {
				*keys = fakeAppKeys{enabled: true, pendingErr: tc.err}
				requireProblem(t, do(t, h, route.method, Prefix+route.path, route.body, mainProfile(adminToken)), tc.want)
			})
		}
	}
}

// Listing and denying waiting devices need neither a profile nor an
// administrator account: a member's session that names no profile lists
// nothing, and denying a key it does not own is 404, not 403. Approving
// checks the main profile before the administrator role, so a
// non-administrator naming another profile is sent to the main profile, and
// the same account as its verified main profile is told it may not.
func TestPendingKeyRoutesForANonAdministrator(t *testing.T) {
	rec := do(t, NewHandler(appKeyDeps(&fakeAppKeys{enabled: true})), http.MethodGet, Prefix+"/auth/keys/pending", "", bearer(memberToken))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
		t.Fatalf("list: status %d: %s", rec.Code, rec.Body.String())
	}
	notOwned := &fakeAppKeys{enabled: true, pendingErr: auth.ErrAppKeyNotFound}
	requireProblem(t, do(t, NewHandler(appKeyDeps(notOwned)), http.MethodPost, Prefix+pendingKeyPath+"/deny", `{}`, bearer(memberToken)), TypeNotFound)

	verifiedMain := with(with(bearer(householdToken), "X-Profile-Id", "p-primary-locked"), "X-Profile-Token", "ptok")
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    ProblemType
	}{
		{name: "another profile", headers: with(bearer(householdToken), "X-Profile-Id", "p-kid"), want: TypeMainProfileRequired},
		{name: "the verified main profile", headers: verifiedMain, want: TypePermissionDenied},
	} {
		t.Run("approve as "+tc.name, func(t *testing.T) {
			keys := &fakeAppKeys{enabled: true, pendingErr: auth.ErrApproverNotAdmin}
			requireProblem(t, do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+pendingKeyPath+"/approve", `{}`, tc.headers), tc.want)
		})
	}
}

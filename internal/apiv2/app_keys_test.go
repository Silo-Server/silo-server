package apiv2

import (
	"context"
	"crypto/mlkem"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeAppKeys answers the app key calls: the signed ones, the revocation and
// the replacement with err when set, otherwise answer. A grant redemption
// answers grantErr first when set.
type fakeAppKeys struct {
	existingOnly bool
	enabled      bool
	err          error
	grantErr     error
	// credentialErr answers SessionMayIssueCredential.
	credentialErr error
	answer        *handlers.AppKeyAnswer
	keys          auth.OwnAppKeys
	pending       []*models.AppDeviceKey
	// pendingErr is what the waiting-device operations answer.
	pendingErr error
	calls      int
	// households backs the real main-profile rule; nil uses fakeHouseholds.
	households userstore.UserStoreProvider
	// acting is the checked profile the last key-creating call carried.
	acting auth.ActingProfile
	// sessionAccess answers AppKeySessionAccess; appCodeErr answers
	// IssueSessionAppCode.
	sessionAccess auth.SessionKeyAccess
	appCodeErr    error
	// manageErr answers SessionMayManageKeys.
	manageErr error
}

// ActsAsVerifiedMainProfile runs the production rule against the fake
// households, so the route tests exercise it, not a stand-in.
func (f *fakeAppKeys) ActsAsVerifiedMainProfile(ctx context.Context, userID int, profileID string, verify func(*userstore.Profile) error) (bool, auth.ActingProfile, error) {
	rule := handlers.NewAuthHandler(nil, nil, nil)
	if f.households != nil {
		rule.SetHouseholdStores(f.households, false)
	} else {
		rule.SetHouseholdStores(fakeHouseholds{}, false)
	}
	return rule.ActsAsVerifiedMainProfile(ctx, userID, profileID, verify)
}

func (f *fakeAppKeys) PutPasskeyApproval(_ context.Context, _ *auth.Claims, _ appkeys.PasskeyBinding, acting auth.ActingProfile) error {
	f.acting = acting
	f.calls++
	return f.err
}

func (f *fakeAppKeys) ListPendingAppKeys(context.Context, *auth.Claims) ([]*models.AppDeviceKey, error) {
	f.calls++
	return f.pending, f.pendingErr
}

func (f *fakeAppKeys) ApprovePendingAppKey(_ context.Context, _ *auth.Claims, _ string, acting auth.ActingProfile) error {
	f.acting = acting
	f.calls++
	return f.pendingErr
}

func (f *fakeAppKeys) DenyPendingAppKey(context.Context, *auth.Claims, string) error {
	f.calls++
	return f.pendingErr
}

func (f *fakeAppKeys) AppKeyEnrollmentEnabled() bool { return !f.existingOnly }

func (f *fakeAppKeys) AppKeySignInEnabled(context.Context) (bool, error) { return f.enabled, nil }

func (f *fakeAppKeys) IssueKeyChallenge(context.Context) (string, int64, error) {
	f.calls++
	return "8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA", 1795578600, nil
}

func (f *fakeAppKeys) signed() (*handlers.AppKeyAnswer, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.answer, nil
}

func (f *fakeAppKeys) IntroduceAppKey(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error) {
	return f.signed()
}

func (f *fakeAppKeys) SignInWithAppKey(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error) {
	return f.signed()
}

func (f *fakeAppKeys) EnrollAppKeys(_ context.Context, req auth.KeyEnrollRequest) (*handlers.AppKeyAnswer, error) {
	f.acting = req.Acting
	return f.signed()
}

func (f *fakeAppKeys) RedeemAppKeyGrant(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error) {
	if f.grantErr != nil {
		f.calls++
		return nil, f.grantErr
	}
	return f.signed()
}

func (f *fakeAppKeys) ListOwnAppKeys(context.Context, *auth.Claims) (auth.OwnAppKeys, error) {
	f.calls++
	return f.keys, nil
}

func (f *fakeAppKeys) RevokeOwnDeviceKey(context.Context, *auth.Claims, string) error {
	f.calls++
	return f.err
}

func (f *fakeAppKeys) ReplacePersonKey(_ context.Context, _ *auth.Claims, _ appkeys.PublicKey, acting auth.ActingProfile) error {
	f.acting = acting
	f.calls++
	return f.err
}

func (f *fakeAppKeys) IssueSessionAppCode(_ context.Context, _ *auth.Claims, acting auth.ActingProfile) (auth.IssuedAppCode, error) {
	f.acting = acting
	f.calls++
	if f.appCodeErr != nil {
		return auth.IssuedAppCode{}, f.appCodeErr
	}
	return testIssuedAppCode(), nil
}

func (f *fakeAppKeys) RedeemAppCode(context.Context, auth.KeyRedeemRequest) (*handlers.AppKeyAnswer, error) {
	return f.signed()
}

func (f *fakeAppKeys) AppKeySessionAccess(context.Context, *auth.Claims) (auth.SessionKeyAccess, error) {
	return f.sessionAccess, nil
}

// testAppCode is a well-formed app code.
const testAppCode = "q0yR3lbxN7D5mE4pTH2n6Qv8sK1aWcJfUgXoYdZiBtM"

// testIssuedAppCode is a fresh code; the half second keeps expires_in at
// 600 however long the request takes to answer.
func testIssuedAppCode() auth.IssuedAppCode {
	return auth.IssuedAppCode{Code: testAppCode, ExpiresAt: time.Now().Add(auth.AppCodeLifetime + 500*time.Millisecond)}
}

func (f *fakeAppKeys) SessionMayIssueCredential(context.Context, *auth.Claims) error {
	return f.credentialErr
}

// A syntactically valid envelope; the fake service never verifies it.
const testEnvelope = `{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9","sig":"c2ln"}`

const testPersonKey = "FIwawKrmkR0OjLTSmkUnD12un0Ty7HcSwnMuQ-CUsj0"

func appKeyDeps(keys AppKeyService) Dependencies {
	deps := pilotDeps(nil, nil)
	deps.ServerIdentity = fakeServerIdentity{id: fixtureServerID}
	deps.AppKeys = keys
	return deps
}

// While auth.app_key_sign_in is off, every route that issues a challenge,
// opens a session or changes the person key answers capability_disabled
// before the service runs; a person's own key list and its revocation stay
// open, so keys can still be reviewed and revoked.
func TestAppKeyRoutesFollowTheSwitch(t *testing.T) {
	keys := &fakeAppKeys{}
	disabled := NewHandler(appKeyDeps(keys))
	demo, unread := &fakeAppKeys{enabled: true}, &fakeAppKeys{enabled: true}
	deps := appKeyDeps(demo)
	deps.DemoSettings = fakeSettings{demo: true}
	demoHandler := NewHandler(deps)
	deps = appKeyDeps(unread)
	deps.DemoSettings = fakeSettings{err: errors.New("settings unavailable")}
	unreadHandler := NewHandler(deps)
	for _, tc := range []struct {
		method, path, body string
		headers            map[string]string
		open               int
		demoCloses         bool // open while the switch is off, closed in demo mode
	}{
		{method: http.MethodPost, path: "/auth/keys/challenge", body: `{}`},
		{method: http.MethodPost, path: "/auth/keys/introduce", body: testEnvelope},
		{method: http.MethodPost, path: "/auth/keys/sign-in", body: testEnvelope},
		{method: http.MethodPost, path: "/auth/grants/redeem", body: testEnvelope},
		{method: http.MethodPost, path: "/auth/keys/enroll", body: `{"person_key":"` + testPersonKey + `","message":` + testEnvelope + `}`, headers: bearer(memberToken)},
		{method: http.MethodPut, path: "/auth/keys/person", body: `{"person_key":"` + testPersonKey + `"}`, headers: bearer(memberToken)},
		{method: http.MethodPut, path: "/auth/keys/passkey-approval", body: putApprovalBody, headers: mainProfile(memberToken)},
		{method: http.MethodPut, path: "/auth/keys/passkey-approval", body: retireApprovalBody, headers: mainProfile(memberToken), open: http.StatusNoContent, demoCloses: true},
		{method: http.MethodGet, path: "/auth/keys", headers: bearer(memberToken), open: http.StatusOK},
		{method: http.MethodDelete, path: "/auth/keys/devices/0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", headers: bearer(memberToken), open: http.StatusNoContent},
		{method: http.MethodPost, path: "/auth/keys/pending/0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11/approve", body: `{}`, headers: mainProfile(memberToken)},
		{method: http.MethodGet, path: "/auth/keys/pending", headers: bearer(memberToken), open: http.StatusOK},
		{method: http.MethodPost, path: "/auth/keys/pending/0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11/deny", body: `{}`, headers: bearer(memberToken), open: http.StatusNoContent},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			*keys = fakeAppKeys{}
			rec := do(t, disabled, tc.method, Prefix+tc.path, tc.body, tc.headers)
			if tc.open != 0 {
				if rec.Code != tc.open || keys.calls != 1 {
					t.Fatalf("status = %d, calls %d: %s", rec.Code, keys.calls, rec.Body.String())
				}
				if !tc.demoCloses {
					return
				}
			} else {
				requireProblem(t, rec, TypeCapabilityDisabled)
				if keys.calls != 0 {
					t.Fatalf("service ran %d times with the switch off", keys.calls)
				}
			}
			// A demo server's visitors share one account, so app keys are
			// off there whatever the setting says: the same routes close,
			// and the same ones stay open.
			demo.calls = 0
			requireProblem(t, do(t, demoHandler, tc.method, Prefix+tc.path, tc.body, tc.headers), TypeCapabilityDisabled)
			if demo.calls != 0 {
				t.Fatalf("service ran %d times in demo mode", demo.calls)
			}
			// A demo setting that can't be read closes them too: the
			// route fails, and the service doesn't run.
			unread.calls = 0
			if rec := do(t, unreadHandler, tc.method, Prefix+tc.path, tc.body, tc.headers); rec.Code < http.StatusInternalServerError || unread.calls != 0 {
				t.Fatalf("with the demo setting unreadable: status %d, service ran %d times", rec.Code, unread.calls)
			}
		})
	}
}

// The sealed reply is the only place session tokens leave a key sign-in, and
// another team's client parses its plaintext: only the reply key's holder can
// open it, and its fields are the protocol's. A signed_in answer also carries
// the pinned local route the device moves to; approval_required doesn't.
// person_key_id has three states a client tells apart: a string, null (the
// account has no person key) and absent (approval_required, and every answer
// to another app's key, which also gets no email and no creation time).
func TestAppKeySealedReply(t *testing.T) {
	keys := &fakeAppKeys{}
	deps := appKeyDeps(keys)
	deps.ServerConnections = ServerConnections{
		LocalTLSPin: "n4bQgYhMfWWaL+qgxVrQFaO/TxsrC4Is0V1sFbDwCgg=",
		LocalURL:    func() string { return "HTTP://192.168.1.20:8080/" },
	}
	h := NewHandler(deps)
	reply, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	replyKey := reply.EncapsulationKey()
	challenge := make([]byte, appkeys.ChallengeSize)
	user := &models.User{ID: 4}
	tokens := &handlers.TokenPairView{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 28800,
		User: handlers.UserView{ID: 4, Username: "sam", Email: "sam@example.test", Role: "user", DownloadAllowed: true,
			PolicyPermissions: []string{"marker_edit", "metadata_curation"}, CreatedAt: fixtureAccountCreatedAt}}
	const (
		deviceID = "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11"
		ownUser  = `"user":{"id":"4","username":"sam","email":"sam@example.test","role":"user","permissions":["marker_edit","metadata_curation"],"download_allowed":true,"password_change_required":false},"account_created_at":"2025-03-14T09:26:53.589793Z"}`
		appUser  = `"user":{"id":"4","username":"sam","email":"","role":"user","permissions":[],"download_allowed":true,"password_change_required":false}}`
		pair     = `"tokens":{"access_token":"access","refresh_token":"refresh","expires_in":28800,`
		route    = `"local_route":{"spki_sha256":"n4bQgYhMfWWaL+qgxVrQFaO/TxsrC4Is0V1sFbDwCgg=","url":"http://192.168.1.20:8080"}}`
		signedIn = `{"status":"signed_in","device_id":"` + deviceID + `","account_id":"4",`
	)
	for _, tc := range []struct {
		name   string
		result auth.KeySignInResult
		tokens *handlers.TokenPairView
		want   string
	}{
		{name: "signed in", tokens: tokens,
			result: auth.KeySignInResult{Status: appkeys.ReplySignedIn, DeviceID: deviceID, User: user, PersonKeyReported: true, PersonKeyID: "PgujdSfBbNNyXngLWCsOgw"},
			want:   signedIn + pair + ownUser + `,"person_key_id":"PgujdSfBbNNyXngLWCsOgw",` + route},
		{name: "signed in, no person key", tokens: tokens,
			result: auth.KeySignInResult{Status: appkeys.ReplySignedIn, DeviceID: deviceID, User: user, PersonKeyReported: true},
			want:   signedIn + pair + ownUser + `,"person_key_id":null,` + route},
		{name: "another app's key", tokens: tokens,
			result: auth.KeySignInResult{Status: appkeys.ReplySignedIn, DeviceID: deviceID, User: user, GrantedApp: true},
			want:   signedIn + pair + appUser + `,` + route},
		{name: "approval required",
			result: auth.KeySignInResult{Status: appkeys.ReplyApprovalRequired, DeviceID: deviceID, User: user, PersonKeyReported: true, PersonKeyID: "PgujdSfBbNNyXngLWCsOgw"},
			want:   `{"status":"approval_required","device_id":"` + deviceID + `","account_id":"4"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.result
			result.ReplyKey, result.Challenge = replyKey, challenge
			*keys = fakeAppKeys{enabled: true, answer: &handlers.AppKeyAnswer{Result: &result, Tokens: tc.tokens}}
			rec := do(t, h, http.MethodPost, Prefix+"/auth/keys/sign-in", testEnvelope, nil)
			if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status = %d, cache %q: %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
			}
			var sealed appkeys.SealedReply
			if err := json.Unmarshal(rec.Body.Bytes(), &sealed); err != nil {
				t.Fatal(err)
			}
			plaintext, err := appkeys.Open(reply.Bytes(), challenge, sealed)
			if err != nil || string(plaintext) != tc.want {
				t.Fatalf("opened %s, %v", plaintext, err)
			}
			other, _ := mlkem.GenerateKey768()
			if _, err := appkeys.Open(other.Bytes(), challenge, sealed); err == nil {
				t.Fatal("another private key opened the reply")
			}
		})
	}
}

// Clients branch on the problem identifier, so each refusal must keep its
// type: a bad key or signature can't look like a spent challenge, and a
// malformed message once signed must not look like a bad signature.
func TestAppKeyProblems(t *testing.T) {
	keys := &fakeAppKeys{}
	h := NewHandler(appKeyDeps(keys))
	for _, tc := range []struct {
		err   error
		want  ProblemType
		retry string
	}{
		{err: auth.ErrKeySignatureInvalid, want: TypeSignatureInvalid},
		{err: &appkeys.Error{Code: appkeys.CodeSignatureInvalid}, want: TypeSignatureInvalid},
		{err: &appkeys.Error{Code: appkeys.CodeEnvelopeMalformed}, want: TypeValidationFailed},
		{err: auth.ErrKeyChallengeInvalid, want: TypeChallengeInvalid},
		{err: auth.ErrKeyOriginMismatch, want: TypeOriginMismatch},
		{err: auth.ErrAppKeyDenied, want: TypeKeyDenied},
		{err: auth.ErrAppKeyAlreadyEnrolled, want: TypeConflict},
		{err: auth.ErrPendingKeyLimit, want: TypeConflict},
		{err: auth.ErrLocalLoginDisabled, want: TypeLocalLoginDisabled},
		{err: auth.ErrNotPermitted, want: TypeNotPermitted},
		{err: auth.ErrProviderSignInRequired, want: TypeProviderSignInRequired},
		{err: &auth.KeyRetryError{RetryAfter: 3 * time.Second}, want: TypeRateLimited, retry: "3"},
		{err: fmt.Errorf("getting session: %w", auth.ErrSessionCheckUnavailable), want: TypeDependencyUnavailable, retry: strconv.Itoa(apimw.CredentialCheckRetryAfterSeconds)},
		{err: auth.ErrProviderCheckIncomplete, want: TypeDependencyUnavailable},
		{err: auth.ErrProviderUnavailable, want: TypeProviderUnavailable},
		// An app tells a used or wrong grant apart from an expired one,
		// which a wrong clock where it was signed causes.
		{err: auth.ErrGrantInvalid, want: TypeAppGrantInvalid},
		{err: &appkeys.Error{Code: appkeys.CodeGrantInvalid}, want: TypeAppGrantInvalid},
		{err: &appkeys.Error{Code: appkeys.CodeGrantExpired}, want: TypeAppGrantExpired},
	} {
		t.Run(tc.want.ID+" "+tc.err.Error(), func(t *testing.T) {
			*keys = fakeAppKeys{enabled: true, err: tc.err}
			rec := do(t, h, http.MethodPost, Prefix+"/auth/keys/sign-in", testEnvelope, nil)
			requireProblem(t, rec, tc.want)
			if got := rec.Header().Get("Retry-After"); got != tc.retry {
				t.Fatalf("Retry-After = %q, want %q", got, tc.retry)
			}
		})
	}
}

// Enrolling keys gives lasting access to the account, so an API key and an
// administrator acting as the account are refused before anything is
// verified.
func TestEnrollAppKeysNeedsOwnSession(t *testing.T) {
	body := `{"person_key":"` + testPersonKey + `","message":` + testEnvelope + `}`
	for _, token := range []string{apiKeyToken, impersonatedToken} {
		keys := &fakeAppKeys{enabled: true}
		rec := do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+"/auth/keys/enroll", body, bearer(token))
		requireProblem(t, rec, TypePermissionDenied)
		if keys.calls != 0 {
			t.Fatalf("%s: service ran", token)
		}
	}
}

// The server refuses a signed origin only where it can judge the address:
// through a network access provider (its ingress token) and on the public
// address. Elsewhere (a LAN address, a reverse proxy) it accepts, and the
// sealed reply protects the answer.
func TestAppKeyOriginRule(t *testing.T) {
	cache := netaccess.NewStatusCache()
	cache.Report(netaccess.Status{InstallationID: 7, Provider: "stub", State: netaccess.StateConnected, Origin: "HTTPS://Silo.Overlay.Example.Test/"})
	// A second installation of the same provider, on another overlay.
	cache.Report(netaccess.Status{InstallationID: 8, Provider: "stub", State: netaccess.StateConnected, Origin: "https://other.overlay.example.test"})
	reg := &Registry{deps: Dependencies{ServerConnections: ServerConnections{
		PublicURL: func() string { return "https://media.example.test/silo/" },
		Providers: cache,
	}}}
	for _, tc := range []struct {
		name, host, signed string
		provider           string
		installation       int
		refused            bool
	}{
		{name: "public address, its origin", host: "media.example.test", signed: "https://media.example.test"},
		{name: "public address, another origin", host: "media.example.test", signed: "https://evil.example.test", refused: true},
		{name: "provider path, its origin", host: "anything.example.test", provider: "stub", signed: "https://silo.overlay.example.test"},
		{name: "provider path, the public origin", host: "media.example.test", provider: "stub", signed: "https://media.example.test", refused: true},
		{name: "LAN address", host: "192.168.1.20:8080", signed: "https://evil.example.test"},
		{name: "second installation, its origin", host: "anything.example.test", provider: "stub", installation: 8, signed: "https://other.overlay.example.test"},
		{name: "second installation, the first one's origin", host: "anything.example.test", provider: "stub", installation: 8, signed: "https://silo.overlay.example.test", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "https://"+tc.host+"/api/v2/auth/keys/sign-in", nil)
			ctx := context.WithValue(r.Context(), requestKey{}, r)
			if tc.provider != "" {
				installation := tc.installation
				if installation == 0 {
					installation = 7
				}
				ctx = netaccess.WithPath(ctx, netaccess.Path{Provider: tc.provider, InstallationID: installation})
			}
			err := judgeSignedOrigin(reg.appKeyKnownOrigins(ctx), tc.signed)
			if (err != nil) != tc.refused {
				t.Fatalf("judge(%q) = %v, refused want %v", tc.signed, err, tc.refused)
			}
		})
	}
}

// An envelope has exactly its fields, and the route refuses anything else
// before a key is looked up: an extra field is 422 validation_failed, and a
// body that isn't JSON is 400 malformed_request.
func TestAppKeyEnvelopeIsStrict(t *testing.T) {
	keys := &fakeAppKeys{}
	h := NewHandler(appKeyDeps(keys))
	for _, tc := range []struct {
		body string
		want ProblemType
	}{
		{body: `{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9","sig":"c2ln","alg":"ES256"}`, want: TypeValidationFailed},
		{body: `{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9"}`, want: TypeValidationFailed},
		{body: `not json`, want: TypeMalformedRequest},
		{body: `{"KID":"zT321tSgcB7emUH9k0B0oA","Payload":"eyJ9","Sig":"c2ln"}`, want: TypeValidationFailed},
		{body: `{"kid":"zT321tSgcB7emUH9k0B0oA","payload":"eyJ9","sig":"c2ln","kid":"PgujdSfBbNNyXngLWCsOgw"}`, want: TypeValidationFailed},
	} {
		*keys = fakeAppKeys{enabled: true}
		rec := do(t, h, http.MethodPost, Prefix+"/auth/keys/sign-in", tc.body, nil)
		requireProblem(t, rec, tc.want)
		if keys.calls != 0 {
			t.Fatalf("%s: service ran", tc.body)
		}
	}
}

func (f *fakeAppKeys) VerifyProfileSet(context.Context, auth.KeyRequest) (*auth.ProfileSetAuthority, error) {
	return nil, f.err
}

func (f *fakeAppKeys) SessionMayManageKeys(context.Context, *auth.Claims) error { return f.manageErr }

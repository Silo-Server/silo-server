package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/golang-jwt/jwt/v5"
)

// The fakes below stand in for the stores the real gates read; the gates
// themselves are the production middleware from internal/api/middleware.

type fakeTokens struct{ claims map[string]*auth.Claims }

func (f fakeTokens) ValidateToken(tok string) (*auth.Claims, error) {
	if c, ok := f.claims[tok]; ok {
		if c == nil {
			return nil, nil
		}
		cp := *c
		return &cp, nil
	}
	return nil, errors.New("bad token")
}

// fakeSessions maps each active login session to its account's current role;
// a session it does not list is revoked or expired. storeDownSession is one
// the store cannot look up.
type fakeSessions struct{ roles map[string]string }

const storeDownSession = "s-store-down"

// remotePlaybackSession is a remote-playback handoff session bound to p-owner.
const remotePlaybackSession = "s-remote-playback"

// grantedAppSessionID is member 1's session another app's key opened.
const grantedAppSessionID = "s-granted-app"

func (f fakeSessions) ActiveSession(_ context.Context, id string, _ int) (auth.SessionAuthority, bool, error) {
	if id == storeDownSession {
		return auth.SessionAuthority{}, false, errors.New("checking session validity: dial tcp: connection refused")
	}
	if id == remotePlaybackSession {
		return auth.SessionAuthority{Role: "user", Purpose: models.SessionPurposeRemotePlayback, BoundProfileID: "p-owner"}, true, nil
	}
	if id == "s-granted-app-without-key" {
		return auth.SessionAuthority{Role: "user", Purpose: models.SessionPurposeAccount, Kind: auth.SessionKindGrantedApp}, true, nil
	}
	if id == grantedAppSessionID {
		return auth.SessionAuthority{Role: "user", Purpose: models.SessionPurposeAccount, Kind: auth.SessionKindGrantedApp, GrantedAppKeyID: "c4204763-b629-4e49-82b3-e7a472ad4f78", GrantedAppName: "Example Player"}, true, nil
	}
	role, ok := f.roles[id]
	return auth.SessionAuthority{Role: role, Purpose: models.SessionPurposeAccount}, ok, nil
}

type fakeUsers struct{ users map[int]*models.User }

// GetByID reports a missing account the way the repository does, as
// auth.ErrNotFound: the auth gate tells it from a store failure.
func (f fakeUsers) GetByID(_ context.Context, id int) (*models.User, error) {
	if u, ok := f.users[id]; ok {
		return u, nil
	}
	return nil, auth.ErrNotFound
}

type fakeResolver struct{}

// Resolve mimics the production resolver's outcomes: no declared profile
// resolves to the account scope; an unknown profile is not found; a locked
// profile without a token is unverified.
func (fakeResolver) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	switch in.ProfileID {
	case "":
		return access.Scope{UserID: in.UserID, ProfileVerified: true}, nil
	case "p-owner", "p-primary", "p-kid":
		return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, ProfileVerified: true}, nil
	case "p-locked", "p-primary-locked":
		// An API-key credential is exempt from the PIN at the gate, and the
		// scope records that the verification was skipped rather than proved.
		if in.SkipPINVerification {
			return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, ProfileVerified: true, PINVerificationSkipped: true}, nil
		}
		if in.ProfileToken == "" {
			return access.Scope{}, access.ErrProfileUnverified
		}
		return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, ProfileVerified: true}, nil
	}
	return access.Scope{}, access.ErrProfileNotFound
}

type fakeSettings struct {
	demo bool
	// err fails every read.
	err error
}

func (f fakeSettings) Get(_ context.Context, key string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if key == "demo.enabled" && f.demo {
		return "true", nil
	}
	return "", nil
}
func (f fakeSettings) Set(context.Context, string, string) error { return nil }
func (f fakeSettings) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{
		"ratelimit.ip.requests_per_second": "1", "ratelimit.ip.requests_per_minute": "1", "ratelimit.ip.burst": "1",
		"ratelimit.auth.item_poster.requests_per_minute": "2", "ratelimit.auth.item_poster.burst": "2",
	}, nil
}

const (
	memberToken = "tok-member"
	adminToken  = "tok-admin"
	// otherAdminToken is a second admin account, for cursors that must not
	// cross accounts.
	otherAdminToken = "tok-admin-other"
	expiredToken    = "tok-expired"
	// impersonatedToken is member 1's session opened by admin 2.
	impersonatedToken = "tok-impersonated"
	// apiKeyToken is an unscoped API key owned by the member account: no
	// login session, exempt from profile PIN verification at the gate.
	apiKeyToken = "sa_member"
	// temporaryPasswordToken is member 1's session opened with a temporary
	// password: it may only change the password.
	temporaryPasswordToken = "tok-temporary-password"
	// demotedToken is member 1's session token minted while the account was
	// an admin: the session is valid but the role changed since.
	demotedToken = "tok-demoted"
	// householdToken is account 4's session. Account 4's household has a
	// PIN-protected primary profile and a TV-Y7 child profile, so the
	// household profile gate refuses its requests without X-Profile-Id.
	householdToken = "tok-household"
	// householdAPIKeyToken is an API key owned by account 4.
	householdAPIKeyToken = "sa_household"
	// remotePlaybackToken is member 1's remote-playback handoff session.
	remotePlaybackToken = "tok-remote-playback"
	// grantedAppToken is member 1's session another app's key opened.
	grantedAppToken = "tok-granted-app"
	keylessAppToken = "tok-granted-app-without-key"
	// liveMemberToken and liveGrantedAppToken are memberToken's and
	// grantedAppToken's sessions with an access expiry, which a capability
	// read that answers for the login session (capabilityLoginAllowed) needs.
	liveMemberToken     = "tok-events"
	liveGrantedAppToken = "tok-granted-app-live"
	// deviceLoginToken is member 1's session a device signed in by code
	// opened: no kind of its own, so it passes like a password session.
	deviceLoginToken = "tok-device-login"
	// storeDownToken is member 1's token for a session the store cannot
	// look up (the database is unreachable).
	storeDownToken = "tok-store-down"
)

// householdUserID is the account whose household has limited profiles.
const householdUserID = 4

// fakeHouseholdStore answers only ListProfiles and GetProfile; any other store call panics
// on the embedded nil interface.
type fakeHouseholdStore struct {
	userstore.UserStore
	profiles []userstore.Profile
}

func (s fakeHouseholdStore) ListProfiles(context.Context) ([]userstore.Profile, error) {
	return s.profiles, nil
}

// GetProfile finds one of the household's profiles, or nil.
func (s fakeHouseholdStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	for i := range s.profiles {
		if s.profiles[i].ID == id {
			return &s.profiles[i], nil
		}
	}
	return nil, nil
}

// fakeHouseholds lists each account's profiles for the household profile
// gate. Only householdUserID has a limited profile; every other account's
// profiles are unrestricted, so it keeps account scope without a header.
type fakeHouseholds struct{}

func (fakeHouseholds) ForUser(_ context.Context, userID int) (userstore.UserStore, error) {
	if userID == householdUserID {
		return fakeHouseholdStore{profiles: []userstore.Profile{
			{ID: "p-primary-locked", IsPrimary: true, PINHash: "hash"},
			{ID: "p-kid", MaxContentRating: "TV-Y7"},
		}}, nil
	}
	return fakeHouseholdStore{profiles: []userstore.Profile{{ID: "p-owner", IsPrimary: true}}}, nil
}

func (fakeHouseholds) Close() error { return nil }

type fakeAPIKeys struct{ keys map[string]*models.APIKey }

func (f fakeAPIKeys) GetByKey(_ context.Context, key string) (*models.APIKey, error) {
	if k, ok := f.keys[key]; ok {
		return k, nil
	}
	return nil, auth.ErrAPIKeyNotFound
}
func (f fakeAPIKeys) UpdateLastUsed(context.Context, int64) error { return nil }

func fakeAuth(users map[int]*models.User) *apimw.AuthMiddleware {
	claims := map[string]*auth.Claims{
		"tok-events":           {UserID: 1, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))}},
		memberToken:            {UserID: 1, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess},
		adminToken:             {UserID: 2, Role: "admin", SessionID: "s2", TokenType: auth.TokenTypeAccess},
		otherAdminToken:        {UserID: 3, Role: "admin", SessionID: "s3", TokenType: auth.TokenTypeAccess},
		expiredToken:           {UserID: 1, Role: "user", SessionID: "s-gone", TokenType: auth.TokenTypeAccess},
		impersonatedToken:      {UserID: 1, Role: "user", SessionID: "s4", TokenType: auth.TokenTypeAccess, ImpersonatorUserID: ptr(2)},
		temporaryPasswordToken: {UserID: 1, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess, PasswordChangeRequired: true},
		demotedToken:           {UserID: 1, Role: "admin", SessionID: "s1", TokenType: auth.TokenTypeAccess},
		householdToken:         {UserID: householdUserID, Role: "user", SessionID: "s5", TokenType: auth.TokenTypeAccess},
		storeDownToken:         {UserID: 1, Role: "user", SessionID: storeDownSession, TokenType: auth.TokenTypeAccess},
		keylessAppToken:        {UserID: 1, Role: "user", SessionID: "s-granted-app-without-key", TokenType: auth.TokenTypeAccess},
		grantedAppToken:        {UserID: 1, Role: "user", SessionID: grantedAppSessionID, TokenType: auth.TokenTypeAccess},
		liveGrantedAppToken:    {UserID: 1, Role: "user", SessionID: grantedAppSessionID, TokenType: auth.TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))}},
		deviceLoginToken:       {UserID: 1, Role: "user", SessionID: "s6", TokenType: auth.TokenTypeAccess},
		remotePlaybackToken:    {UserID: 1, Role: "user", SessionID: remotePlaybackSession, TokenType: auth.TokenTypeAccess, SessionPurpose: models.SessionPurposeRemotePlayback, ProfileID: "p-owner"},
		directLoginToken:       {UserID: 1, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))}},
		directLoginOtherToken:  {UserID: 3, Role: "admin", SessionID: "s3", TokenType: auth.TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))}},
		directViewAsToken:      {UserID: 1, Role: "user", SessionID: "s4", TokenType: auth.TokenTypeAccess, ImpersonatorUserID: ptr(3), RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))}},
	}
	keys := fakeAPIKeys{map[string]*models.APIKey{apiKeyToken: {ID: 7, UserID: 1}, householdAPIKeyToken: {ID: 11, UserID: householdUserID}}}
	return apimw.NewAuthMiddleware(fakeTokens{claims}, fakeSessions{map[string]string{"s1": "user", "s2": "admin", "s3": "admin", "s4": "user", "s5": "user", "s6": "user"}}, keys, fakeUsers{users})
}

func parityDeps(demo bool) Dependencies {
	users := map[int]*models.User{
		1: {ID: 1, Role: "user", Enabled: true, Permissions: []string{}},
		2: {ID: 2, Role: "admin", Enabled: true},
		3: {ID: 3, Role: "admin", Enabled: true},
		4: {ID: 4, Role: "user", Enabled: true, Permissions: []string{"marker_edit"}},
	}
	primary := func(_ context.Context, userID int, profileID string) (bool, bool, error) {
		switch profileID {
		case "p-primary", "p-primary-locked":
			return true, userID == 2, nil
		case "p-owner":
			return false, true, nil
		}
		return false, false, nil
	}
	actingAdmin := apimw.NewActingAdminDecider(primary, nil)
	return Dependencies{
		CursorSecret:     []byte("synthetic-test-cursor-key"),
		Auth:             fakeAuth(users),
		ViewerAccess:     apimw.NewViewerAccessMiddleware(fakeResolver{}),
		HouseholdProfile: apimw.NewHouseholdProfileGate(fakeHouseholds{}).Require,
		ActingAdmin:      actingAdmin,
		PermissionGates: map[string]func(http.Handler) http.Handler{
			"marker_edit": apimw.NewPermissionMiddleware(fakeUsers{users}, nil, primary, nil).RequireMarkerEdit,
		},
		DemoSettings: fakeSettings{demo: demo},
	}
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func with(h map[string]string, k, v string) map[string]string {
	out := map[string]string{}
	for kk, vv := range h {
		out[kk] = vv
	}
	out[k] = v
	return out
}

// TestMiddlewareParity drives every operation class through the real router
// with the production gates and checks each denial's problem type and status.
func TestMiddlewareParity(t *testing.T) {
	h := newTestHandler(t, parityDeps(false))
	body := `{"name":"x","cleared":null}`
	cases := []struct {
		name    string
		class   Class
		headers map[string]string
		want    ProblemType
		ok      bool
	}{
		{"public: no credential", ClassPublic, nil, ProblemType{}, true},
		{"authenticated: no credential", ClassAuthenticated, nil, TypeAuthenticationRequired, false},
		{"authenticated: bad token", ClassAuthenticated, bearer("nope"), TypeInvalidToken, false},
		{"authenticated: expired session", ClassAuthenticated, bearer(expiredToken), TypeSessionExpired, false},
		// The store could not look the session up: retry, do not sign out.
		{"authenticated: session store down", ClassAuthenticated, bearer(storeDownToken), TypeDependencyUnavailable, false},
		{"profile: session store down", ClassProfileScoped, with(bearer(storeDownToken), "X-Profile-Id", "p-owner"), TypeDependencyUnavailable, false},
		// The session is valid but the account's role changed after the
		// token was minted; the client refreshes instead of signing out.
		{"authenticated: role changed", ClassAuthenticated, bearer(demotedToken), TypeTokenRefreshRequired, false},
		{"acting admin: role changed", ClassActingAdmin, with(bearer(demotedToken), "X-Profile-Id", "p-owner"), TypeTokenRefreshRequired, false},
		{"authenticated: ok", ClassAuthenticated, bearer(memberToken), ProblemType{}, true},
		{"profile: missing header", ClassProfileScoped, bearer(memberToken), TypeValidationFailed, false},
		{"profile: wrong account", ClassProfileScoped, with(bearer(memberToken), "X-Profile-Id", "p-other"), TypeNotFound, false},
		{"profile: locked", ClassProfileScoped, with(bearer(memberToken), "X-Profile-Id", "p-locked"), TypeProfileVerificationRequired, false},
		{"profile: unlocked with token", ClassProfileScoped, with(with(bearer(memberToken), "X-Profile-Id", "p-locked"), "X-Profile-Token", "t"), ProblemType{}, true},
		{"profile: ok", ClassProfileScoped, with(bearer(memberToken), "X-Profile-Id", "p-owner"), ProblemType{}, true},
		// An API key is exempt from the profile PIN at the gate, in v1 and v2
		// alike; the household verifier, not the gate, refuses it (see
		// TestUpdateProfileDecisions).
		{"profile: locked with api key", ClassProfileScoped, with(bearer(apiKeyToken), "X-Profile-Id", "p-locked"), ProblemType{}, true},
		{"authenticated: api key", ClassAuthenticated, bearer(apiKeyToken), ProblemType{}, true},
		{"acting admin: member", ClassActingAdmin, bearer(memberToken), TypePermissionDenied, false},
		{"acting admin: non-primary profile", ClassActingAdmin, with(bearer(adminToken), "X-Profile-Id", "p-owner"), TypePermissionDenied, false},
		{"acting admin: primary", ClassActingAdmin, with(bearer(adminToken), "X-Profile-Id", "p-primary"), ProblemType{}, true},
		{"acting admin: unauthenticated", ClassActingAdmin, nil, TypeAuthenticationRequired, false},
		// Viewer access runs before the acting-admin gate, exactly as in the
		// v1 authenticated group: a locked profile is refused before the
		// admin check, and an unknown one is the viewer gate's 404.
		{"acting admin: locked primary profile", ClassActingAdmin, with(bearer(adminToken), "X-Profile-Id", "p-primary-locked"), TypeProfileVerificationRequired, false},
		{"acting admin: unlocked primary profile", ClassActingAdmin, with(with(bearer(adminToken), "X-Profile-Id", "p-primary-locked"), "X-Profile-Token", "t"), ProblemType{}, true},
		{"acting admin: unknown profile", ClassActingAdmin, with(bearer(adminToken), "X-Profile-Id", "p-other"), TypeNotFound, false},
		{"permission: member without it", ClassPermissionGated, bearer(memberToken), TypePermissionDenied, false},
		{"permission: admin", ClassPermissionGated, bearer(adminToken), ProblemType{}, true},
		{"permission: locked primary profile", ClassPermissionGated, with(bearer(adminToken), "X-Profile-Id", "p-primary-locked"), TypeProfileVerificationRequired, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPost, "/api/v2/probe/"+string(tc.class), body, tc.headers)
			if tc.ok {
				if rec.Code != 200 {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				return
			}
			p := requireProblem(t, rec, tc.want)
			if tc.want == TypeValidationFailed && (len(p.Errors) != 1 || p.Errors[0].Location != "header.x-profile-id") {
				t.Fatalf("profile header error: %+v", p.Errors)
			}
		})
	}
}

// TestAPIKeyDenialProblems exercises RequireAuth's early exits through a
// production v2 operation, including the reason recorded before a 401 write.
func TestAPIKeyDenialProblems(t *testing.T) {
	authMiddleware := apimw.NewAuthMiddleware(
		fakeTokens{}, fakeSessions{},
		fakeAPIKeys{keys: map[string]*models.APIKey{
			"sa_disabled": {ID: 8, UserID: 2},
			"sa_orphaned": {ID: 9, UserID: 3},
			"sa_scoped":   {ID: 10, UserID: 1, Scopes: []string{auth.ScopeAdminUsers}},
		}},
		fakeUsers{users: map[int]*models.User{
			1: {ID: 1, Role: "admin", Enabled: true},
			2: {ID: 2, Role: "admin", Enabled: false},
		}},
	)
	h := NewHandler(Dependencies{Auth: authMiddleware})
	for _, tc := range []struct {
		name   string
		key    string
		want   ProblemType
		detail string
	}{
		{"unknown key", "sa_missing", TypeInvalidToken, "The credential is invalid or expired."},
		{"disabled account", "sa_disabled", TypeInvalidToken, "The credential is invalid or expired."},
		{"missing owner", "sa_orphaned", TypeInvalidToken, "The credential is invalid or expired."},
		{"scope denial", "sa_scoped", TypePermissionDenied, "API key scopes do not permit this route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodGet, Prefix+"/account/me", "", bearer(tc.key))
			p := requireProblem(t, rec, tc.want)
			if p.Detail != tc.detail {
				t.Fatalf("detail = %q, want %q", p.Detail, tc.detail)
			}
			if strings.Contains(rec.Body.String(), `"error":`) || strings.Contains(rec.Body.String(), `"message":`) {
				t.Fatalf("v2 denial contains legacy fields: %s", rec.Body.String())
			}
		})
	}
}

// TestSessionStoreOutageIsRetryable: a login session the store could not look
// up is a 503 dependency_unavailable with the gate's Retry-After, never the
// 401 session_expired that makes a client sign out.
func TestSessionStoreOutageIsRetryable(t *testing.T) {
	h := newTestHandler(t, parityDeps(false))
	rec := do(t, h, http.MethodGet, Prefix+"/account/me", "", bearer(storeDownToken))
	requireProblem(t, rec, TypeDependencyUnavailable)
	if got := rec.Header().Get("Retry-After"); got != strconv.Itoa(apimw.CredentialCheckRetryAfterSeconds) {
		t.Fatalf("Retry-After = %q", got)
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("problem leaks the store error: %s", rec.Body.String())
	}
}

// TestHandlersReadIdentityFromContext: claims, profile and viewer scope reach
// the handler through the context the gates set, not through headers.
func TestHandlersReadIdentityFromContext(t *testing.T) {
	h := newTestHandler(t, parityDeps(false))
	rec := do(t, h, http.MethodPost, "/api/v2/probe/profile_scoped", `{"name":"x","cleared":null}`, with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	for _, want := range []string{`"user_id":1`, `"profile_id":"p-owner"`, `"has_scope":true`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %s in %s", want, rec.Body.String())
		}
	}
	// A profile header on a public operation is not an identity.
	rec = do(t, h, http.MethodPost, "/api/v2/probe/public", `{"name":"x","cleared":null}`, with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if !strings.Contains(rec.Body.String(), `"user_id":0`) || !strings.Contains(rec.Body.String(), `"profile_id":""`) || !strings.Contains(rec.Body.String(), `"has_scope":false`) {
		t.Fatalf("public op saw an identity: %s", rec.Body.String())
	}
}

func TestDemoModeDenial(t *testing.T) {
	h := newTestHandler(t, parityDeps(true))
	body := `{"name":"x","cleared":null}`
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/probe/authenticated", body, bearer(memberToken)), TypePermissionDenied)
	if rec := do(t, h, http.MethodPost, "/api/v2/probe/authenticated", body, bearer(adminToken)); rec.Code != 200 {
		t.Fatalf("admin blocked in demo mode: %d %s", rec.Code, rec.Body.String())
	}
	off := newTestHandler(t, parityDeps(false))
	if rec := do(t, off, http.MethodPost, "/api/v2/probe/authenticated", body, bearer(memberToken)); rec.Code != 200 {
		t.Fatalf("demo off: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRateLimitExceeded(t *testing.T) {
	deps := parityDeps(false)
	mw := ratelimit.NewMiddleware(ratelimit.NewMemoryLimiter(), ratelimit.NewMemoryLimiter(), fakeSettings{}, true)
	if err := mw.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The limiter keys on the resolved client IP the API listener's clientip
	// middleware stores; stand in for it here.
	deps.RateLimit = func(next http.Handler) http.Handler {
		return mw.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) }))
	}
	h := newTestHandler(t, deps)
	body := `{"name":"x","cleared":null}`
	var last ProblemType
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/probe/authenticated", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+memberToken)
		r = r.WithContext(clientip.SetContext(r.Context(), "203.0.113.9"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			requireProblem(t, rec, TypeRateLimited)
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("no Retry-After on 429")
			}
			if rec.Header().Get("X-RateLimit-Limit") != "" {
				t.Fatal("legacy X-RateLimit-* field on a v2 problem")
			}
			last = TypeRateLimited
			break
		}
	}
	if last != TypeRateLimited {
		t.Fatal("limiter never fired")
	}
}

// The poster budget admits a burst larger than the ordinary address budget,
// then returns the v2 problem before looking up the item. Another address
// still has its own allowance.
func TestItemPosterAddressBudget(t *testing.T) {
	perKey, global := ratelimit.NewMemoryLimiter(), ratelimit.NewMemoryLimiter()
	t.Cleanup(perKey.Close)
	t.Cleanup(global.Close)
	mw := ratelimit.NewMiddleware(perKey, global, fakeSettings{}, true)
	if err := mw.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	posters := newTestItemPosters(&posterPresignFake{})
	source := &posterSourceFake{paths: map[string]string{"movie": "tmdb/movies/1/poster.jpg"}}
	store := blobstoretest.New()
	if err := store.Put(t.Context(), "tmdb/movies/1/poster.jpg", []byte("\x89PNG\r\n\x1a\nrest")); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Dependencies{
		BucketRateLimit: mw.AuthEndpointHandler, ItemPosters: posters, ItemPosterSource: source,
		ArtworkStore: store,
	})
	link := posters.Link("movie", time.Now())
	get := func(ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(clientip.SetContext(t.Context(), ip), http.MethodGet, link, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const ip = "203.0.113.9"
	for range 2 {
		if rec := get(ip); rec.Code != http.StatusOK {
			t.Fatalf("poster burst: %d %s", rec.Code, rec.Body.String())
		}
	}
	limited := get(ip)
	requireProblem(t, limited, TypeRateLimited)
	if limited.Header().Get("Retry-After") == "" || source.reads.Load() != 2 {
		t.Fatalf("refusal: headers %v, catalog reads %d", limited.Header(), source.reads.Load())
	}
	if rec := get("203.0.113.10"); rec.Code != http.StatusOK {
		t.Fatalf("second address: %d %s", rec.Code, rec.Body.String())
	}
}

// TestGateOrderMatchesV1 pins the order the v1 authenticated group runs its
// gates in: auth, demo, rate limit, viewer access, class gate. Demo mode
// denies before the limiter, so a refused request never spends budget — four
// refusals under a 1 rps / burst 1 limiter are all 403, never 429.
func TestGateOrderMatchesV1(t *testing.T) {
	deps := parityDeps(true)
	mw := ratelimit.NewMiddleware(ratelimit.NewMemoryLimiter(), ratelimit.NewMemoryLimiter(), fakeSettings{}, true)
	if err := mw.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	deps.RateLimit = mw.Handler
	h := newTestHandler(t, deps)
	for i := 0; i < 4; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/probe/authenticated", strings.NewReader(`{"name":"x","cleared":null}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+memberToken)
		r = r.WithContext(clientip.SetContext(r.Context(), "203.0.113.10"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("request %d: status %d, want 403 (demo denies before the limiter): %s", i, rec.Code, rec.Body.String())
		}
		requireProblem(t, rec, TypePermissionDenied)
	}
}

// TestGatesFailClosedWithoutViewerAccess: every class v1 runs viewer access
// for fails closed when it is unwired, rather than serving the operation.
func TestGatesFailClosedWithoutViewerAccess(t *testing.T) {
	deps := parityDeps(false)
	deps.ViewerAccess = nil
	h := newTestHandler(t, deps)
	for _, class := range []Class{ClassProfileScoped, ClassActingAdmin, ClassPermissionGated} {
		rec := do(t, h, http.MethodPost, "/api/v2/probe/"+string(class), `{"name":"x","cleared":null}`, bearer(adminToken))
		requireProblem(t, rec, TypeDependencyUnavailable)
	}
}

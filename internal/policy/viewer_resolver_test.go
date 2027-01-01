package policy

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestViewerResolverParityWithLegacyResolver(t *testing.T) {
	ctx := context.Background()
	pdp := newViewerResolverTestPDP(t, ctx)

	tests := []struct {
		name             string
		user             *models.User
		profile          *userstore.Profile
		settingValues    []userstore.SettingValue
		input            access.ResolveInput
		tokens           access.ProfileTokenValidator
		wantNilAllowed   bool
		wantEmptyAllowed bool
		wantAllowed      []int
		wantHidden       []int
		wantDisabled     []int
		// wantMaxAdvisoryAge pins the limit on the policy scope, so a case
		// cannot pass by both resolvers dropping it.
		wantMaxAdvisoryAge int
		// wantRequireAdvisory pins the strict flag the same way.
		wantRequireAdvisory bool
		// wantExcludedTags pins the excluded tags, normalized and sorted, the same way.
		wantExcludedTags []string
	}{
		{
			name: "profile excludes custom tags",
			user: &models.User{ID: 1, AccessPolicyRevision: 5},
			profile: &userstore.Profile{
				ID:           "prof-1",
				ExcludedTags: []string{"Late night", "Gore"},
			},
			input:            access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantNilAllowed:   true,
			wantExcludedTags: []string{"gore", "late night"},
		},
		{
			name: "profile requires an advisory age",
			user: &models.User{ID: 1, AccessPolicyRevision: 5},
			profile: &userstore.Profile{
				ID:                 "prof-1",
				MaxAdvisoryAge:     10,
				RequireAdvisoryAge: true,
			},
			input:               access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantNilAllowed:      true,
			wantMaxAdvisoryAge:  10,
			wantRequireAdvisory: true,
		},
		{
			name: "account and profile restrictions intersect",
			user: &models.User{
				ID:                   1,
				LibraryIDs:           []int{1, 2, 3},
				AccessPolicyRevision: 5,
			},
			profile: &userstore.Profile{
				ID:                         "prof-1",
				LibraryRestrictionsEnabled: true,
				AllowedLibraryIDs:          []int{2, 3, 4},
			},
			input: access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
		},
		{
			name: "restricted scope subtracts disabled libraries",
			user: &models.User{
				ID:                   1,
				LibraryIDs:           []int{1, 2, 3, 4},
				AccessPolicyRevision: 5,
			},
			profile:       &userstore.Profile{ID: "prof-1"},
			settingValues: []userstore.SettingValue{hiddenLibrariesRow("prof-1", `[2,4,9]`)},
			input:         access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantAllowed:   []int{1, 3},
			// 9 is outside the account's libraries, so hiding it hid nothing.
			wantHidden: []int{2, 4},
		},
		{
			// The primary profile inherits the account's libraries. A library
			// limit stored on it (an older server, a restored backup) neither
			// narrows nor widens them; only the libraries it hid do, and it can
			// show those again.
			name: "primary profile ignores a stored library limit",
			user: &models.User{
				ID:                   1,
				LibraryIDs:           []int{1, 2, 3, 4, 5, 6, 7},
				AccessPolicyRevision: 5,
			},
			profile: &userstore.Profile{
				ID:                         "prof-1",
				IsPrimary:                  true,
				LibraryRestrictionsEnabled: true,
				AllowedLibraryIDs:          []int{6, 7},
			},
			settingValues: []userstore.SettingValue{hiddenLibrariesRow("prof-1", `[6,7]`)},
			input:         access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantAllowed:   []int{1, 2, 3, 4, 5},
			wantHidden:    []int{6, 7},
		},
		{
			name: "unrestricted scope carries disabled libraries",
			user: &models.User{
				ID:                   1,
				AccessPolicyRevision: 5,
			},
			profile:        &userstore.Profile{ID: "prof-1"},
			settingValues:  []userstore.SettingValue{hiddenLibrariesRow("prof-1", `[3,5]`)},
			input:          access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantNilAllowed: true,
			wantDisabled:   []int{3, 5},
		},
		{
			name: "empty restricted library set stays non nil",
			user: &models.User{
				ID:                   1,
				LibraryIDs:           []int{1},
				AccessPolicyRevision: 5,
			},
			profile: &userstore.Profile{
				ID:                         "prof-1",
				LibraryRestrictionsEnabled: true,
				AllowedLibraryIDs:          []int{2},
			},
			input:            access.ResolveInput{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1"},
			wantEmptyAllowed: true,
		},
		{
			name: "pin profile with valid token",
			user: &models.User{
				ID:                   1,
				AccessPolicyRevision: 5,
			},
			profile: &userstore.Profile{
				ID:          "prof-1",
				PINHash:     "pin-hash",
				PINRevision: 3,
			},
			input: access.ResolveInput{
				UserID:       1,
				SessionID:    "sess-1",
				ProfileID:    "prof-1",
				ProfileToken: "valid",
			},
			tokens: stubProfileTokenValidator{
				// The account revision moved on since minting; only the
				// profile's PIN revision binds the token.
				claims: &access.ProfileTokenClaims{
					UserID:         1,
					SessionID:      "sess-1",
					ProfileID:      "prof-1",
					PINRevision:    3,
					PolicyRevision: 4,
				},
			},
			wantNilAllowed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := viewerResolverTestStore{
				profile:       tt.profile,
				settingValues: tt.settingValues,
			}
			users := viewerResolverUserRepo{user: tt.user}
			stores := viewerResolverStoreProvider{store: store}
			legacyResolver := access.NewResolver(users, stores, tt.tokens)
			viewerResolver := NewViewerResolver(users, stores, tt.tokens, pdp)

			legacyScope, legacyErr := legacyResolver.Resolve(ctx, tt.input)
			policyScope, policyErr := viewerResolver.Resolve(ctx, tt.input)
			if legacyErr != nil || policyErr != nil {
				t.Fatalf("Resolve() errors: legacy=%v policy=%v", legacyErr, policyErr)
			}
			if !reflect.DeepEqual(policyScope, legacyScope) {
				t.Fatalf("scope mismatch\npolicy: %#v\nlegacy: %#v", policyScope, legacyScope)
			}
			if tt.wantNilAllowed && policyScope.AllowedLibraryIDs != nil {
				t.Fatalf("AllowedLibraryIDs = %#v, want nil", policyScope.AllowedLibraryIDs)
			}
			if tt.wantEmptyAllowed {
				if policyScope.AllowedLibraryIDs == nil || len(policyScope.AllowedLibraryIDs) != 0 {
					t.Fatalf("AllowedLibraryIDs = %#v, want non-nil empty slice", policyScope.AllowedLibraryIDs)
				}
			}
			if tt.wantAllowed != nil && !reflect.DeepEqual(policyScope.AllowedLibraryIDs, tt.wantAllowed) {
				t.Fatalf("AllowedLibraryIDs = %#v, want %#v", policyScope.AllowedLibraryIDs, tt.wantAllowed)
			}
			if !reflect.DeepEqual(policyScope.HiddenLibraryIDs, tt.wantHidden) {
				t.Fatalf("HiddenLibraryIDs = %#v, want %#v", policyScope.HiddenLibraryIDs, tt.wantHidden)
			}
			if tt.wantDisabled != nil && !reflect.DeepEqual(policyScope.DisabledLibraryIDs, tt.wantDisabled) {
				t.Fatalf("DisabledLibraryIDs = %#v, want %#v", policyScope.DisabledLibraryIDs, tt.wantDisabled)
			}

			if policyScope.MaxAdvisoryAge != tt.wantMaxAdvisoryAge {
				t.Fatalf("MaxAdvisoryAge = %d, want %d", policyScope.MaxAdvisoryAge, tt.wantMaxAdvisoryAge)
			}
			if policyScope.RequireAdvisoryAge != tt.wantRequireAdvisory {
				t.Fatalf("RequireAdvisoryAge = %v, want %v", policyScope.RequireAdvisoryAge, tt.wantRequireAdvisory)
			}
			if !slices.Equal(policyScope.ExcludedTags, tt.wantExcludedTags) {
				t.Fatalf("ExcludedTags = %v, want %v", policyScope.ExcludedTags, tt.wantExcludedTags)
			}

		})
	}
}

func TestViewerResolverPINErrorsMatchLegacy(t *testing.T) {
	ctx := context.Background()
	user := &models.User{
		ID:                   1,
		AccessPolicyRevision: 5,
	}
	profile := &userstore.Profile{
		ID:          "prof-1",
		PINHash:     "pin-hash",
		PINRevision: 2,
	}
	pdp := newViewerResolverTestPDP(t, ctx)

	tests := []struct {
		name   string
		input  access.ResolveInput
		tokens access.ProfileTokenValidator
	}{
		{
			name: "no token validator",
			input: access.ResolveInput{
				UserID:    1,
				SessionID: "sess-1",
				ProfileID: "prof-1",
			},
		},
		{
			// The PIN changed since minting. A matching account revision
			// does not rescue the token.
			name: "pin revision mismatch",
			input: access.ResolveInput{
				UserID:       1,
				SessionID:    "sess-1",
				ProfileID:    "prof-1",
				ProfileToken: "valid",
			},
			tokens: stubProfileTokenValidator{
				claims: &access.ProfileTokenClaims{
					UserID:         1,
					SessionID:      "sess-1",
					ProfileID:      "prof-1",
					PINRevision:    1,
					PolicyRevision: 5,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			users := viewerResolverUserRepo{user: user}
			stores := viewerResolverStoreProvider{store: viewerResolverTestStore{profile: profile}}
			legacyResolver := access.NewResolver(users, stores, tt.tokens)
			viewerResolver := NewViewerResolver(users, stores, tt.tokens, pdp)

			_, legacyErr := legacyResolver.Resolve(ctx, tt.input)
			policyScope, policyErr := viewerResolver.Resolve(ctx, tt.input)
			if !errors.Is(legacyErr, access.ErrProfileUnverified) {
				t.Fatalf("legacy error = %v, want ErrProfileUnverified", legacyErr)
			}
			if !errors.Is(policyErr, access.ErrProfileUnverified) {
				t.Fatalf("policy error = %v, want ErrProfileUnverified", policyErr)
			}
			assertZeroScope(t, policyScope)
		})
	}
}

func TestViewerResolverEvalFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	users := viewerResolverUserRepo{user: &models.User{ID: 1, AccessPolicyRevision: 5}}
	stores := viewerResolverStoreProvider{store: viewerResolverTestStore{}}
	resolver := NewViewerResolver(users, stores, nil, NewPDP(newEngine()))

	scope, err := resolver.Resolve(ctx, access.ResolveInput{UserID: 1, SessionID: "sess-1"})
	if err == nil {
		t.Fatal("Resolve() error = nil, want policy evaluation error")
	}
	if errors.Is(err, access.ErrProfileNotFound) || errors.Is(err, access.ErrProfileUnverified) {
		t.Fatalf("Resolve() error = %v, want wrapped internal policy error", err)
	}
	assertZeroScope(t, scope)
}

type stubProfileTokenValidator struct {
	claims *access.ProfileTokenClaims
	err    error
}

func (v stubProfileTokenValidator) Validate(string) (*access.ProfileTokenClaims, error) {
	if v.err != nil {
		return nil, v.err
	}
	return v.claims, nil
}

type viewerResolverUserRepo struct {
	user *models.User
	err  error
}

func (r viewerResolverUserRepo) GetByID(_ context.Context, id int) (*models.User, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.user == nil || r.user.ID != id {
		return nil, errors.New("user not found")
	}
	return r.user, nil
}

type viewerResolverStoreProvider struct {
	store userstore.UserStore
	err   error
}

func (p viewerResolverStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, p.err
}

func (p viewerResolverStoreProvider) Close() error {
	return nil
}

// hiddenLibrariesRow is a stored profile-scope ui.disabled_library_ids row.
func hiddenLibrariesRow(profileID, ids string) userstore.SettingValue {
	return userstore.SettingValue{
		SettingIdentity: userstore.SettingIdentity{
			Key: settingskeys.UiDisabledLibraryIds, Scope: settingscontract.ScopeProfile, ProfileID: profileID,
		},
		Value: json.RawMessage(ids),
	}
}

type viewerResolverTestStore struct {
	userstore.UserStore
	profile *userstore.Profile
	err     error
	// settingValues are the canonical setting rows the resolver may read
	// through ListSettingValuesForResolution. Scope matching is the
	// resolver's job, so the store returns them unfiltered.
	settingValues []userstore.SettingValue
}

func (s viewerResolverTestStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.profile == nil || s.profile.ID != id {
		return nil, nil
	}
	return s.profile, nil
}

func (s viewerResolverTestStore) GetSetting(context.Context, string) (string, error) {
	return "", nil
}

func (s viewerResolverTestStore) ListSettingValuesForResolution(context.Context, userstore.SettingResolutionQuery) ([]userstore.SettingValue, error) {
	return s.settingValues, nil
}

func newViewerResolverTestPDP(t *testing.T, ctx context.Context) *PDP {
	t.Helper()
	engine, err := NewEngine(ctx, WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	return NewPDP(engine)
}

func assertZeroScope(t *testing.T, scope access.Scope) {
	t.Helper()
	if scope.UserID != 0 ||
		scope.ProfileID != "" ||
		scope.AllowedLibraryIDs != nil ||
		scope.DisabledLibraryIDs != nil ||
		scope.LibrariesRestricted ||
		scope.MaxContentRating != "" ||
		scope.MaxPlaybackQuality != "" ||
		scope.PreferredMetadataLanguage != "" ||
		scope.PolicyRevision != 0 ||
		scope.ProfileVerified {
		t.Fatalf("scope = %#v, want zero Scope", scope)
	}
}

// A household's allowances lift only the profile's own limits: a custom scope
// policy that sets a rating override or a different advisory-age limit wins.
func TestMaturityOverriddenRejectsAllowancesUnderPolicyLimits(t *testing.T) {
	profile := &userstore.Profile{MaxContentRating: "PG", MaxAdvisoryAge: 10}
	for _, tc := range []struct {
		name     string
		decision ScopeDecision
		want     bool
	}{
		{"profile limits only", ScopeDecision{MaxContentRating: "PG", MaxAdvisoryAge: 10}, false},
		{"rating override", ScopeDecision{MaxContentRating: "PG", MaxContentRatingOverride: "G", MaxAdvisoryAge: 10}, true},
		{"advisory age lowered", ScopeDecision{MaxContentRating: "PG", MaxAdvisoryAge: 7}, true},
	} {
		if got := maturityOverridden(tc.decision, profile); got != tc.want {
			t.Errorf("%s: maturityOverridden = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A credential exempt from the PIN (an API key, a view-as session) that still
// sends a valid profile token proved the PIN: household management, which
// refuses a skipped verification, must accept it. Without a valid token the
// scope stays skipped: still browsable, never enough to manage the household.
func TestViewerResolverExemptCredentialWithProfileTokenCountsAsVerified(t *testing.T) {
	ctx := context.Background()
	pdp := newViewerResolverTestPDP(t, ctx)
	user := &models.User{ID: 1, AccessPolicyRevision: 5}
	profile := &userstore.Profile{ID: "prof-1", PINHash: "pin-hash", PINRevision: 3}
	valid := stubProfileTokenValidator{claims: &access.ProfileTokenClaims{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1", PINRevision: 3}}
	// Minted before the PIN last changed.
	stale := stubProfileTokenValidator{claims: &access.ProfileTokenClaims{UserID: 1, SessionID: "sess-1", ProfileID: "prof-1", PINRevision: 2}}

	// An API key has no login session; verify-pin mints its token for "".
	sessionless := stubProfileTokenValidator{claims: &access.ProfileTokenClaims{UserID: 1, ProfileID: "prof-1", PINRevision: 3}}

	for _, tc := range []struct {
		name        string
		sessionID   string
		token       string
		tokens      stubProfileTokenValidator
		wantSkipped bool
	}{
		{"valid token", "sess-1", "valid", valid, false},
		{"no token", "sess-1", "", valid, true},
		{"stale token", "sess-1", "stale", stale, true},
		{"API key with a sessionless token", "", "valid", sessionless, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := viewerResolverStoreProvider{store: viewerResolverTestStore{profile: profile}}
			users := viewerResolverUserRepo{user: user}
			input := access.ResolveInput{UserID: 1, SessionID: tc.sessionID, ProfileID: "prof-1", ProfileToken: tc.token, SkipPINVerification: true}
			for name, resolver := range map[string]interface {
				Resolve(context.Context, access.ResolveInput) (access.Scope, error)
			}{
				"legacy": access.NewResolver(users, stores, tc.tokens),
				"policy": NewViewerResolver(users, stores, tc.tokens, pdp),
			} {
				scope, err := resolver.Resolve(ctx, input)
				if err != nil {
					t.Fatalf("%s Resolve() error: %v", name, err)
				}
				if !scope.ProfileVerified || scope.PINVerificationSkipped != tc.wantSkipped {
					t.Fatalf("%s: verified=%v skipped=%v, want verified skipped=%v", name, scope.ProfileVerified, scope.PINVerificationSkipped, tc.wantSkipped)
				}
				if err := scope.CheckProfileVerification(profile); (err == nil) == tc.wantSkipped {
					t.Fatalf("%s: household check error = %v, want refused=%v", name, err, tc.wantSkipped)
				}
			}
		})
	}
}

type sharedTablesStubProvider struct {
	viewerResolverStoreProvider
	sharedPool *pgxpool.Pool
}

func (p sharedTablesStubProvider) StoresAccountsIn(pool *pgxpool.Pool) bool {
	return p.sharedPool != nil && pool == p.sharedPool
}

func TestViewerResolverWithSharedTables(t *testing.T) {
	poolA := new(pgxpool.Pool)
	poolB := new(pgxpool.Pool)

	var nilResolver *ViewerResolver
	if got := nilResolver.WithSharedTables(poolA); got != nil {
		t.Fatalf("nil receiver WithSharedTables = %v, want nil", got)
	}

	r := NewViewerResolver(nil, sharedTablesStubProvider{sharedPool: poolA}, nil, nil)
	if got := r.WithSharedTables(nil); got != r || r.shared != nil {
		t.Fatalf("nil pool set shared = %p, want nil", r.shared)
	}

	unshared := NewViewerResolver(nil, viewerResolverStoreProvider{}, nil, nil).WithSharedTables(poolA)
	if unshared.shared != nil {
		t.Fatalf("unshared store set shared = %p, want nil", unshared.shared)
	}

	differentPool := NewViewerResolver(nil, sharedTablesStubProvider{sharedPool: poolA}, nil, nil).WithSharedTables(poolB)
	if differentPool.shared != nil {
		t.Fatalf("different pool set shared = %p, want nil", differentPool.shared)
	}

	matched := NewViewerResolver(nil, sharedTablesStubProvider{sharedPool: poolA}, nil, nil).WithSharedTables(poolA)
	if matched.shared != poolA {
		t.Fatalf("matching shared store set shared = %p, want %p", matched.shared, poolA)
	}
}

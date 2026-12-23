package apiv2

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
)

// fakeRequestPermissions holds one request system's settings by scope.
type fakeRequestPermissions struct {
	catalog permissions.Catalog
	saved   map[permissions.Scope]permissions.Settings
	manager auth.ActingProfile
	// overtaken makes the next save lose to another one.
	overtaken bool
}

func fixtureRequestPermissions() *fakeRequestPermissions {
	return &fakeRequestPermissions{
		catalog: permissions.Catalog{
			Owner:      requestsystem.Owner{PluginID: "silo.requests.example", CapabilityID: "requests"},
			MediaTypes: []string{"movie", "series"}, Revision: 4,
			Permissions: []permissions.Declared{
				{Key: "request.approve", Name: "Approve requests", Description: "Approve and decline other people’s requests.", MediaTypes: []string{"movie", "series"}, Suggested: permissions.LevelOff},
				{Key: "request.4k", Name: "Request in 4K", Description: "Ask for the 4K version of a title.", MediaTypes: []string{"movie", "series"}, Suggested: permissions.LevelApproval},
				{Key: "dubbed", Name: "Dubbed versions", Description: "", MediaTypes: []string{"movie"}, Suggested: permissions.LevelAllowed},
			},
		},
		saved: map[permissions.Scope]permissions.Settings{
			{AccountID: 1}: {Revision: 7, Settings: []permissions.Setting{
				{Permission: "request.4k", MediaType: "movie", Level: permissions.LevelOff, LimitMode: mediarequests.LimitModeInherit},
				{Permission: "dubbed", MediaType: "movie", Level: permissions.LevelInherit, LimitMode: mediarequests.LimitModeCustom, MaxRequests: new(2), WindowDays: new(30)},
			}},
			{AccountID: 1, ProfileID: "p-kid"}: {Revision: 9, Settings: []permissions.Setting{
				{Permission: "dubbed", MediaType: "movie", Level: permissions.LevelApproval, LimitMode: mediarequests.LimitModeInherit},
			}},
		},
	}
}

func (f *fakeRequestPermissions) Catalog(_ context.Context, owner requestsystem.Owner) (*permissions.Catalog, error) {
	if owner != f.catalog.Owner {
		return nil, mediarequests.ErrNotFound
	}
	out := f.catalog
	return &out, nil
}

func (f *fakeRequestPermissions) AcceptSuggestions(ctx context.Context, owner requestsystem.Owner, _ int64) (*permissions.Catalog, error) {
	if f.catalog.SuggestionsAccepted {
		return nil, permissions.ErrAlreadyAccepted
	}
	f.catalog.SuggestionsAccepted, f.catalog.Revision = true, f.catalog.Revision+1
	return f.Catalog(ctx, owner)
}

func (f *fakeRequestPermissions) Settings(_ context.Context, _ requestsystem.Owner, scope permissions.Scope) (*permissions.Settings, error) {
	out := f.saved[scope]
	return &out, nil
}

func (f *fakeRequestPermissions) ReplaceSettings(_ context.Context, _ requestsystem.Owner, scope permissions.Scope, settings []permissions.Setting, revision int64, manager auth.ActingProfile) (*permissions.Settings, error) {
	current := f.saved[scope]
	if f.overtaken {
		current.Revision++
		f.saved[scope], f.overtaken = current, false
	}
	if revision != permissions.AnyRevision && revision != current.Revision {
		return nil, mediarequests.ErrStaleRevision
	}
	f.manager = manager
	out := permissions.Settings{Revision: current.Revision + 1, Settings: slices.Clone(settings)}
	f.saved[scope] = out
	return &out, nil
}

const (
	requestPermissionFixturePath = Prefix + "/admin/request-permissions/silo.requests.example/requests"
	only1080pBody                = `{"settings":[{"permission":"request.4k","media_type":"movie","level":"off","limit_mode":"inherit","max_requests":null,"window_days":null}]}`
)

func requestPermissionDeps() (Dependencies, *fakeRequestPermissions) {
	deps, fake := fixtureDeps(), fixtureRequestPermissions()
	deps.RequestPermissions = fake
	return deps, fake
}

// Every save names the version it was made against, and a save that lost to
// another one says so and changes nothing.
func TestRequestPermissionSavesAreGuarded(t *testing.T) {
	deps, fake := requestPermissionDeps()
	h := NewHandler(deps)
	path := requestPermissionFixturePath + "/settings/users/1"
	tag := do(t, h, http.MethodGet, path, "", actingRequestAdmin).Header().Get("ETag")
	requireProblem(t, do(t, h, http.MethodPut, path, only1080pBody, actingRequestAdmin), TypePreconditionRequired)
	fake.overtaken = true
	lost := do(t, h, http.MethodPut, path, only1080pBody, with(actingRequestAdmin, "If-Match", tag))
	requireProblem(t, lost, TypePreconditionFailed)
	if len(fake.saved[permissions.Scope{AccountID: 1}].Settings) != 2 || lost.Header().Get("ETag") == tag {
		t.Fatalf("a save that lost changed %+v, or answered the old tag", fake.saved)
	}
	saved := do(t, h, http.MethodPut, path, only1080pBody, with(actingRequestAdmin, "If-Match", lost.Header().Get("ETag")))
	if saved.Code != http.StatusOK || len(fake.saved[permissions.Scope{AccountID: 1}].Settings) != 1 {
		t.Fatalf("save = %d %s", saved.Code, saved.Body)
	}

	accept := requestPermissionFixturePath + "/suggestions"
	requireProblem(t, do(t, h, http.MethodPut, accept, "", actingRequestAdmin), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodPut, accept, "", with(actingRequestAdmin, "If-Match", tag)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/request-permissions/other/requests", "", actingRequestAdmin), TypeNotFound)
}

// Only the household's main profile narrows a profile, and it reaches its own
// household alone.
func TestHouseholdNarrowsItsOwnProfiles(t *testing.T) {
	deps, fake := requestPermissionDeps()
	h := NewHandler(deps)
	path := Prefix + "/profiles/p-kid/request-permissions/silo.requests.example/requests"
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		body := ""
		if method == http.MethodPut {
			body = only1080pBody
		}
		requireProblem(t, do(t, h, method, path, body, with(with(bearer(memberToken), "X-Profile-Id", "p-kid"), "If-Match", "*")), TypeMainProfileRequired)
	}
	if fake.manager.ID != "" {
		t.Fatal("a refused save reached the store")
	}
	read := do(t, h, http.MethodGet, path, "", owner)
	saved := do(t, h, http.MethodPut, path, only1080pBody, with(owner, "If-Match", read.Header().Get("ETag")))
	if saved.Code != http.StatusOK || fake.manager.ID != "p-owner" {
		t.Fatalf("the main profile's save = %d %s, by %+v", saved.Code, saved.Body, fake.manager)
	}
	if got := fake.saved[permissions.Scope{AccountID: 1, ProfileID: "p-kid"}].Settings; len(got) != 1 || got[0].Level != permissions.LevelOff {
		t.Fatalf("saved %+v, want the signed-in account's profile changed", fake.saved)
	}
}

// Another administrator's profiles are the server Owner's to change.
func TestRequestPermissionsOfProfilesFollowTheOwnerRule(t *testing.T) {
	deps, fake := requestPermissionDeps()
	accounts := fixtureAdminAccounts()
	accounts.snapshot.User.Role = models.RoleAdmin
	deps.AdminAccounts = accounts
	h := NewHandler(deps)
	before := len(fake.saved)
	path := requestPermissionFixturePath + "/settings/users/7/profiles/p-kid"
	requireProblem(t, do(t, h, http.MethodPut, path, only1080pBody, with(actingRequestAdmin, "If-Match", "*")), TypePermissionDenied)
	if len(fake.saved) != before {
		t.Fatal("a refused save reached the store")
	}
}

func TestRequestPermissionsWithoutTheServiceAreUnavailable(t *testing.T) {
	deps := fixtureDeps()
	deps.RequestPermissions = nil
	h := NewHandler(deps)
	requireProblem(t, do(t, h, http.MethodGet, requestPermissionFixturePath, "", actingRequestAdmin), TypeDependencyUnavailable)
	requireProblem(t, do(t, h, http.MethodPut, requestPermissionFixturePath+"/settings/server", only1080pBody, with(actingRequestAdmin, "If-Match", "*")), TypeDependencyUnavailable)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/profiles/p-kid/request-permissions/silo.requests.example/requests", "",
		with(bearer(memberToken), "X-Profile-Id", "p-owner")), TypeDependencyUnavailable)
}

func adminRequestPermissionFixtureCases() []fixtureCase {
	household := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	cases := []fixtureCase{
		{name: "admin_request_permission_capabilities_ok", operationID: opGetAdminRequestPermissionCapabilities, scenario: "Whether request permissions can be managed.",
			path: Prefix + "/admin/request-permissions/capabilities", schema: "AdminRequestPermissionCapabilities"},
		{name: "admin_request_permission_catalog_ok", operationID: opGetAdminRequestPermissionCatalog, scenario: "What a request system declares before its suggestions are accepted.",
			path: requestPermissionFixturePath, schema: "AdminRequestPermissionCatalog", assertHeaders: []string{"ETag"}},
		{name: "admin_request_permission_account_ok", operationID: opGetAdminRequestPermissionAccountSettings, scenario: "An account limited to 1080p movies, with a limit on the plugin's own permission.",
			path: requestPermissionFixturePath + "/settings/users/1", schema: "RequestPermissionSettings", assertHeaders: []string{"ETag"}},
		{name: "admin_request_permission_account_precondition_required", operationID: opUpdateAdminRequestPermissionAccount, scenario: "A save that does not name the version it replaces.",
			method: http.MethodPut, path: requestPermissionFixturePath + "/settings/users/1", body: only1080pBody, status: http.StatusPreconditionRequired, schema: "Problem"},
		{name: "profile_request_permissions_ok", operationID: opGetProfileRequestPermissions, scenario: "What the main profile narrowed for a child, with the permissions it can narrow.",
			path: Prefix + "/profiles/p-kid/request-permissions/silo.requests.example/requests", headers: household, schema: "ProfileRequestPermissions", assertHeaders: []string{"ETag"}},
	}
	for i := range cases {
		c := &cases[i]
		if c.method == "" {
			c.method, c.status = http.MethodGet, http.StatusOK
		}
		if c.headers == nil {
			c.headers = actingRequestAdmin
		}
		c.schema = "#/components/schemas/" + c.schema
		c.assertHeaders = append([]string{"Content-Type", "Cache-Control"}, c.assertHeaders...)
	}
	return cases
}

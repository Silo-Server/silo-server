package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type fakePersonalAPIKeys struct {
	*fakeAdminAPIKeys
	account int
	deleted int64
	reads   int
	// userKeys is the server setting; only narrows list and revoke to one
	// profile; mayCreate answers MayCreateProfileAPIKey.
	userKeys  bool
	only      string
	listedFor string
}

func (f *fakePersonalAPIKeys) PersonalAPIKeyView(context.Context, int, string) (string, bool, error) {
	return f.only, true, nil
}
func (f *fakePersonalAPIKeys) UserAPIKeysEnabled(context.Context) (bool, error) {
	return f.userKeys, nil
}
func (f *fakePersonalAPIKeys) MayCreateProfileAPIKey(_ context.Context, _ int, acting, target string, _ func(*userstore.Profile) error) (bool, auth.APIKeyActingProfile, error) {
	panic("unused")
}
func (f *fakePersonalAPIKeys) CreatePersonalAPIKey(_ context.Context, user int, verified auth.APIKeyActingProfile, profile, label string, scopes []string) (*models.APIKey, error) {
	panic("unused")
}
func (f *fakePersonalAPIKeys) ListPersonalAPIKeysPage(_ context.Context, user int, only string, after *auth.APIKeyPageKey, _ int) ([]handlers.APIKeyListItem, bool, error) {
	f.listedFor = only
	f.account = user
	f.after = after
	f.reads++
	row := f.row
	row.UserID = user
	return []handlers.APIKeyListItem{{APIKeyConfiguration: row}}, after == nil, nil
}
func (f *fakePersonalAPIKeys) RevokePersonalAPIKey(_ context.Context, user int, _ string, id int64) error {
	f.account = user
	f.deleted = id
	f.writes++
	if user != f.row.UserID || id != f.row.ID {
		return auth.ErrAPIKeyNotFound
	}
	return nil
}
func (f *fakePersonalAPIKeys) MayCreatePersonalAPIKey(context.Context, int, string, func(*userstore.Profile) error) (bool, error) {
	return true, nil
}
func personalKeyHandler() (http.Handler, *fakePersonalAPIKeys) {
	f := &fakePersonalAPIKeys{fakeAdminAPIKeys: fixtureAdminAPIKeys()}
	deps := pilotDeps(nil, nil)
	deps.PersonalAPIKeys = f
	return NewHandler(deps), f
}

func TestPersonalChannelAPIKeyDiscovery(t *testing.T) {
	h, _ := personalKeyHandler()
	var catalog PersonalAPIKeyScopesOutput
	decodeBody(t, do(t, h, http.MethodGet, Prefix+"/api-keys/scopes", "", bearer(memberToken)).Body, &catalog.Body)
	want := map[string]string{"tv:channels:read": "", "tv:channels:write": "tv:channels:read"}
	for _, scope := range catalog.Body.Scopes {
		if requires, ok := want[scope.Name]; ok {
			if scope.Audience != "user" || !scope.ProfileOnly || scope.RequiresScope != requires {
				t.Errorf("wrong personal key requirements: %+v", scope)
			}
			delete(want, scope.Name)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing personal channel scopes: %v", want)
	}
}

// A session another app opened with a grant is handed no API key: the key
// would outlive revoking the app. Listing and revoking stay open.
func TestGrantSessionCreatesNoPersonalAPIKey(t *testing.T) {
	f := &fakePersonalAPIKeys{fakeAdminAPIKeys: fixtureAdminAPIKeys()}
	deps := pilotDeps(nil, nil)
	deps.PersonalAPIKeys = f
	deps.AppKeys = &fakeAppKeys{enabled: true, credentialErr: auth.ErrSessionNotAllowed}
	h := NewHandler(deps)
	requireProblem(t, do(t, h, "POST", Prefix+"/api-keys", `{"label":"Script"}`, bearer(adminToken)), TypePermissionDenied)
	if f.writes != 0 {
		t.Fatal("a refused session created a key")
	}
	if listed := do(t, h, "GET", Prefix+"/api-keys", "", bearer(adminToken)); listed.Code != 200 {
		t.Fatal(listed.Code, listed.Body.String())
	}
}

func TestPersonalAPIKeysAccountAndSecrets(t *testing.T) {
	h, f := personalKeyHandler()
	created := do(t, h, "POST", Prefix+"/api-keys", `{"label":"Script"}`, bearer(adminToken))
	if created.Code != 201 || f.createUser != 2 || !strings.Contains(created.Body.String(), `"key":"creation-secret"`) {
		t.Fatal(created.Code, created.Body.String(), f.createUser)
	}
	listed := do(t, h, "GET", Prefix+"/api-keys", "", bearer(adminToken))
	if listed.Code != 200 || f.account != 2 {
		t.Fatal(listed.Code, listed.Body.String(), f.account)
	}
	for _, secret := range []string{`"key":`, `"revision":`, `"username":`} {
		if strings.Contains(listed.Body.String(), secret) {
			t.Fatal(listed.Body.String())
		}
	}
	requireProblem(t, do(t, h, "DELETE", Prefix+"/api-keys/7", "", bearer(memberToken)), TypeNotFound)
	if f.account != 1 || f.deleted != 7 {
		t.Fatal(f.account, f.deleted)
	}
	deleted := do(t, h, "DELETE", Prefix+"/api-keys/7", "", bearer(adminToken))
	if deleted.Code != 204 {
		t.Fatal(deleted.Code, deleted.Body.String())
	}
}

// TestPersonalAPIKeysCreationRequiresAdmin covers #1361: a regular account's
// login session must not mint an API key through the personal route, while
// listing and revoking the keys it already owns keep working.
func TestPersonalAPIKeysCreationRequiresAdmin(t *testing.T) {
	h, f := personalKeyHandler()
	requireProblem(t, do(t, h, "POST", Prefix+"/api-keys", `{"label":"Script","scopes":[]}`, bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, "POST", Prefix+"/api-keys", `{"label":"Script"}`, bearer(impersonatedToken)), TypePermissionDenied)
	if f.writes != 0 {
		t.Fatal("a non-admin create reached the service")
	}
	if listed := do(t, h, "GET", Prefix+"/api-keys", "", bearer(memberToken)); listed.Code != 200 {
		t.Fatal(listed.Code, listed.Body.String())
	}
	f.row.UserID = 1
	if deleted := do(t, h, "DELETE", Prefix+"/api-keys/7", "", bearer(memberToken)); deleted.Code != 204 {
		t.Fatal(deleted.Code, deleted.Body.String())
	}
}

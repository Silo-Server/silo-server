package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const adminSettingsBase = Prefix + "/admin/users/7/settings"

// fakeAdminSettingsMore records what the admin settings operations hand the
// settings service.
type fakeAdminSettingsMore struct {
	fakeAdminAccountSettings
	userID    int
	filter    *userstore.AdminSettingValueFilter
	effective *handlers.AdminEffectiveSettingsQuery
	contexts  []handlers.EffectiveContextRequest
	batch     []handlers.AdminSettingBatchEntry
	batchErr  error
	// writeErr, when set, is what the single write and delete answer.
	writeErr error
}

func (f *fakeAdminSettingsMore) SetAdminAccountSetting(ctx context.Context, userID int, in handlers.SettingIdentityRequest, value json.RawMessage) (handlers.SettingValueView, error) {
	if f.writeErr != nil {
		return handlers.SettingValueView{}, f.writeErr
	}
	return f.fakeAdminAccountSettings.SetAdminAccountSetting(ctx, userID, in, value)
}

func (f *fakeAdminSettingsMore) DeleteAdminAccountSetting(ctx context.Context, userID int, in handlers.SettingIdentityRequest) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	return f.fakeAdminAccountSettings.DeleteAdminAccountSetting(ctx, userID, in)
}

func (f *fakeAdminSettingsMore) reached() bool {
	return f.userID != 0 || f.writes != 0
}

func (f *fakeAdminSettingsMore) ListAdminAccountSettingsFiltered(ctx context.Context, userID int, filter userstore.AdminSettingValueFilter, after userstore.SettingIdentity, limit int) ([]handlers.SettingValueView, bool, error) {
	f.userID, f.filter = userID, &filter
	return f.ListAdminAccountSettings(ctx, userID, after, limit)
}

func (f *fakeAdminSettingsMore) ResolveAdminEffectiveSettings(_ context.Context, userID int, q handlers.AdminEffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	f.userID, f.effective = userID, &q
	return []handlers.EffectiveSettingValueView{{Key: "ui.theme", Value: json.RawMessage(`"midnight-cinema"`), Source: "default", DefinitionRevision: 1}}, nil
}

func (f *fakeAdminSettingsMore) ResolveAdminEffectiveSettingContexts(_ context.Context, userID int, q handlers.AdminEffectiveSettingsQuery, contexts []handlers.EffectiveContextRequest) ([]handlers.EffectiveSettingContextView, error) {
	f.userID, f.effective, f.contexts = userID, &q, contexts
	return []handlers.EffectiveSettingContextView{{ContextID: contexts[0].ContextID, Settings: []handlers.EffectiveSettingValueView{{Key: "ui.theme", Value: json.RawMessage(`"midnight-cinema"`), Source: "default", DefinitionRevision: 1}}}}, nil
}

func (f *fakeAdminSettingsMore) BatchAdminAccountSettings(_ context.Context, userID int, entries []handlers.AdminSettingBatchEntry) ([]handlers.ExplicitSettingValueView, error) {
	f.userID, f.batch = userID, entries
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	views := make([]handlers.ExplicitSettingValueView, 0, len(entries))
	for _, e := range entries {
		views = append(views, handlers.ExplicitSettingValueView{Key: e.Identity.Key, Scope: e.Identity.Scope, ProfileID: e.Identity.ProfileID, IsSet: !e.Delete, Value: e.Value, Revision: 1})
	}
	return views, nil
}

// fakeAdminPluginSettings records the account plugin settings are read and
// written for, and the last write.
type fakeAdminPluginSettings struct {
	fakePluginSettingsSeam
	users      []int
	write      handlers.AdminPluginSettingsWrite
	writeErr   error
	configured []string
}

func (f *fakeAdminPluginSettings) GetAdminUserPluginSettings(ctx context.Context, userID, id int) (handlers.AdminPluginSettingsView, error) {
	f.users = append(f.users, userID)
	view, err := f.GetUserPluginSettings(ctx, userID, id)
	return handlers.AdminPluginSettingsView{PluginUserSettingsDetailView: view, ConfiguredSecrets: f.configured}, err
}

func (f *fakeAdminPluginSettings) SetAdminUserPluginSettings(ctx context.Context, userID, id int, write handlers.AdminPluginSettingsWrite) error {
	f.users = append(f.users, userID)
	f.write = write
	if f.writeErr != nil {
		return f.writeErr
	}
	return f.SetUserPluginSettings(ctx, userID, id, write.Values)
}

// adminSettingsResolver gives account 7's p-kid a playback ceiling the
// administrator's own scope lacks, so a test can tell which scope reached the
// service.
type adminSettingsResolver struct{}

func (adminSettingsResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err == nil && in.UserID == 7 && in.ProfileID == "p-kid" {
		scope.MaxPlaybackQuality = "720p"
	}
	if err == nil && in.UserID == 7 && in.ProfileID == "" {
		scope.MaxPlaybackQuality = "1080p"
	}
	return scope, err
}

func adminSettingsFixture(t *testing.T) (http.Handler, *fakeAdminSettingsMore, *fakeAdminPluginSettings, *fakeAdminAccounts) {
	t.Helper()
	settings := &fakeAdminSettingsMore{}
	_, _, seam, values := settingsFakes()
	plugins := &fakeAdminPluginSettings{fakePluginSettingsSeam: *seam}
	accounts := fixtureAdminAccounts()
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accounts
	deps.AdminAccountSettings = settings
	deps.SettingValues = values
	deps.PluginSettings = plugins
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(adminSettingsResolver{})
	return NewHandler(deps), settings, plugins, accounts
}

const adminBatchBody = `{"entries":[{"key":"ui.theme","scope":"profile","profile_id":"p-kid","value":"cinema-light"},{"key":"playback.preferred_quality","scope":"profile","profile_id":"p-kid","delete":true}]}`

func TestAdminSettingsOperationsRequireAnAdministrator(t *testing.T) {
	h, settings, plugins, _ := adminSettingsFixture(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, adminSettingsBase + "/values?scope=profile", ""},
		{http.MethodGet, adminSettingsBase + "/values/effective?profile_id=p-kid", ""},
		{http.MethodPost, adminSettingsBase + "/values/effective?profile_id=p-kid", `{"keys":["ui.theme"],"contexts":[{"context_id":"a","library_id":"3"}]}`},
		{http.MethodPut, adminSettingsBase + "/values/batch", adminBatchBody},
		{http.MethodPut, Prefix + "/admin/users/7/profiles/p-kid/settings/values/nav.shortcuts/item", `{"item":{"type":"home","label":"Home"},"present":true}`},
		{http.MethodGet, adminSettingsBase + "/plugins", ""},
		{http.MethodGet, adminSettingsBase + "/plugins/3", ""},
		{http.MethodPut, adminSettingsBase + "/plugins/3", `{"values":{"region":"gb"}}`},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, bearer(memberToken)), TypePermissionDenied)
	}
	if settings.reached() || len(plugins.users) != 0 {
		t.Fatal("a member reached the settings service")
	}
}

// The effective reads resolve for the addressed account and profile under
// that profile's own scope, not the administrator's.
func TestAdminEffectiveSettingsResolveForTheTarget(t *testing.T) {
	h, settings, _, _ := adminSettingsFixture(t)

	rec := do(t, h, http.MethodGet, adminSettingsBase+"/values/effective?profile_id=p-kid&device_id=tv-1&client_family=tv&keys=ui.theme&library_ids=3&series_ids=tv:1", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	q := settings.effective
	if settings.userID != 7 || q.ProfileID != "p-kid" || q.DeviceID != "tv-1" || q.ClientFamily != "tv" ||
		!slices.Equal(q.Keys, []string{"ui.theme"}) || !slices.Equal(q.LibraryIDs, []int{3}) || !slices.Equal(q.SeriesIDs, []string{"tv:1"}) {
		t.Fatalf("user %d, query %+v", settings.userID, q)
	}
	if q.Scope == nil || q.Scope.UserID != 7 || q.Scope.ProfileID != "p-kid" || q.Scope.MaxPlaybackQuality != "720p" {
		t.Fatalf("scope = %+v, want account 7's p-kid", q.Scope)
	}

	rec = do(t, h, http.MethodPost, adminSettingsBase+"/values/effective?profile_id=p-kid", `{"keys":["ui.theme"],"contexts":[{"context_id":"row","library_id":"3"}]}`, actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", rec.Code, rec.Body)
	}
	if q := settings.effective; settings.userID != 7 || q.ProfileID != "p-kid" || q.Scope == nil || q.Scope.MaxPlaybackQuality != "720p" ||
		len(settings.contexts) != 1 || string(settings.contexts[0].LibraryID) != `"3"` {
		t.Fatalf("batch user %d, query %+v, contexts %+v", settings.userID, q, settings.contexts)
	}

	// Without a profile, only the account scope takes part, under the
	// account's own policy rather than none.
	if rec := do(t, h, http.MethodGet, adminSettingsBase+"/values/effective", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("account only: %d %s", rec.Code, rec.Body)
	}
	if q := settings.effective; q.ProfileID != "" || q.Scope == nil || q.Scope.UserID != 7 || q.Scope.ProfileID != "" || q.Scope.MaxPlaybackQuality != "1080p" {
		t.Fatalf("account-only query = %+v, scope %+v", q, q.Scope)
	}
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodGet, adminSettingsBase+"/values/effective?device_id=tv-1", "", actingRequestAdmin), TypeValidationFailed), "query.device_id", codeInvalid)

	settings.userID = 0
	requireProblem(t, do(t, h, http.MethodGet, adminSettingsBase+"/values/effective?profile_id=p-elsewhere", "", actingRequestAdmin), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodPost, adminSettingsBase+"/values/effective?profile_id=p-elsewhere", `{"keys":["ui.theme"],"contexts":[{"context_id":"a","library_id":"3"}]}`, actingRequestAdmin), TypeNotFound)
	if settings.reached() {
		t.Fatal("a profile off the account reached the service")
	}
}

func TestAdminSettingBatch(t *testing.T) {
	h, settings, _, _ := adminSettingsFixture(t)
	rec := do(t, h, http.MethodPut, adminSettingsBase+"/values/batch", adminBatchBody, actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", rec.Code, rec.Body)
	}
	if settings.userID != 7 || len(settings.batch) != 2 || settings.batch[0].Identity.ProfileID != "p-kid" ||
		string(settings.batch[0].Value) != `"cinema-light"` || !settings.batch[1].Delete || len(settings.batch[1].Value) != 0 {
		t.Fatalf("user %d, entries %+v", settings.userID, settings.batch)
	}

	// A refused entry is located at its index, whatever the single write's
	// status would be.
	settings.batchErr = &handlers.SettingBatchEntryError{Index: 1, Err: &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Target profile not found", Field: "profile_id"}}
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/values/batch", adminBatchBody, actingRequestAdmin), TypeValidationFailed), "body.entries[1].profile_id", codeInvalid)

	settings.batchErr = &handlers.APIError{Status: http.StatusNotImplemented, Code: "capability_unsupported", Message: "no transactions"}
	requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/values/batch", adminBatchBody, actingRequestAdmin), TypeCapabilityUnsupported)
}

// A filter reaches the store's pager, and a cursor works only under the
// filter it was minted with.
func TestAdminSettingValuesFilters(t *testing.T) {
	h, settings, _, _ := adminSettingsFixture(t)
	// page lists one row under query, leaving the filter the pager saw in
	// settings.filter, and answers the next cursor.
	page := func(query string) string {
		t.Helper()
		settings.filter = nil
		rec := do(t, h, http.MethodGet, adminSettingsBase+"/values?limit=1&"+query, "", actingRequestAdmin)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		var body struct {
			Page *PageInfo `json:"page"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Page == nil {
			t.Fatalf("%s: page %s", query, rec.Body)
		}
		return body.Page.NextCursor
	}

	next := page("scope=profile&profile_id=p-kid&keys=ui.theme&keys=playback.audio_language&keys=ui.theme")
	if f := settings.filter; f == nil || f.Scope != "profile" || f.ProfileID != "p-kid" || !slices.Equal(f.Keys, []string{"playback.audio_language", "ui.theme"}) {
		t.Fatalf("filter = %+v", settings.filter)
	}
	if next == "" {
		t.Fatal("first filtered page minted no cursor")
	}
	// The same filter, keys in another order, continues the walk.
	page("profile_id=p-kid&keys=playback.audio_language&keys=ui.theme&scope=profile&cursor=" + url.QueryEscape(next))
	if settings.filter == nil {
		t.Fatal("the filtered cursor did not reach the filtered pager")
	}
	for _, other := range []string{"", "scope=profile&profile_id=p-kid", "scope=profile&profile_id=p-kid&keys=ui.theme"} {
		requireProblem(t, do(t, h, http.MethodGet, adminSettingsBase+"/values?limit=1&"+other+"&cursor="+url.QueryEscape(next), "", actingRequestAdmin), TypeInvalidCursor)
	}

	// No filter keeps the unfiltered pager.
	page("")
	if settings.filter != nil {
		t.Fatalf("an unfiltered list was filtered: %+v", settings.filter)
	}
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodGet, adminSettingsBase+"/values?scope=account&profile_id=p-kid", "", actingRequestAdmin), TypeValidationFailed), "query.profile_id", codeInvalid)
}

// Only the server Owner may change another admin account's settings; reads
// stay open to every administrator.
func TestAdminSettingsWritesFollowTheOwnerRules(t *testing.T) {
	h, settings, plugins, accounts := adminSettingsFixture(t)
	accounts.snapshot.User.Role = "admin"
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, adminSettingsBase + "/values/ui.theme?scope=profile&profile_id=p-kid", `{"value":"cinema-light"}`},
		{http.MethodDelete, adminSettingsBase + "/values/ui.theme?scope=profile&profile_id=p-kid", ""},
		{http.MethodPut, adminSettingsBase + "/values/batch", adminBatchBody},
		{http.MethodPut, Prefix + "/admin/users/7/profiles/p-kid/settings/values/nav.shortcuts/item", `{"item":{"type":"home","label":"Home"},"present":true}`},
		{http.MethodPut, adminSettingsBase + "/plugins/3", `{"values":{"region":"gb"}}`},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, actingRequestAdmin), TypePermissionDenied)
	}
	if settings.reached() || len(plugins.users) != 0 {
		t.Fatal("a refused write reached the settings service")
	}
	for _, path := range []string{"/values", "/values/effective?profile_id=p-kid", "/plugins/3"} {
		if rec := do(t, h, http.MethodGet, adminSettingsBase+path, "", actingRequestAdmin); rec.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestAdminProfileShortcutsAndPluginSettingsActOnTheTarget(t *testing.T) {
	h, _, plugins, _ := adminSettingsFixture(t)
	rec := do(t, h, http.MethodPut, Prefix+"/admin/users/7/profiles/p-kid/settings/values/nav.shortcuts/item", `{"item":{"type":"home","label":"Home"},"present":true}`, actingRequestAdmin)
	var shortcut SettingValue
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &shortcut) != nil || shortcut.ProfileID != "p-kid" {
		t.Fatalf("shortcut: %d %s", rec.Code, rec.Body)
	}
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/admin/users/7/profiles/p-elsewhere/settings/values/nav.shortcuts/item", `{"item":{"type":"home","label":"Home"},"present":true}`, actingRequestAdmin), TypeNotFound)

	if rec := do(t, h, http.MethodPut, adminSettingsBase+"/plugins/3", `{"values":{"region":"gb"}}`, actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("plugin write: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodGet, adminSettingsBase+"/plugins/3", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("plugin read: %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(plugins.users, []int{7, 7, 7}) {
		t.Fatalf("plugin settings users = %v, want account 7 each time", plugins.users)
	}
}

// Each identity member the seam refused is its own validation error at the
// member's location: the query on the single write and delete, the entry's
// member in a batch.
func TestAdminSettingIdentityRefusalsLocateEachMember(t *testing.T) {
	h, settings, _, _ := adminSettingsFixture(t)
	refused := (&handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "profile_id is not part of an account value's identity", Field: "profile_id"}).
		WithCause(handlers.SettingMemberErrors{
			{Status: http.StatusBadRequest, Code: "bad_request", Message: "profile_id is not part of an account value's identity", Field: "profile_id"},
			{Status: http.StatusBadRequest, Code: "bad_request", Message: "client_family is required for a client override", Field: "client_family"},
		})
	settings.writeErr = refused
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		body := ""
		if method == http.MethodPut {
			body = `{"value":"en"}`
		}
		p := requireProblem(t, do(t, h, method, adminSettingsBase+"/values/ui.theme?scope=account&profile_id=p-kid", body, actingRequestAdmin), TypeValidationFailed)
		if len(p.Errors) != 2 || p.Errors[0].Location != "query.profile_id" || p.Errors[1].Location != "query.client_family" {
			t.Fatalf("%s errors = %+v", method, p.Errors)
		}
	}

	settings.batchErr = &handlers.SettingBatchEntryError{Index: 1, Err: refused}
	p := requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/values/batch", adminBatchBody, actingRequestAdmin), TypeValidationFailed)
	if len(p.Errors) != 2 || p.Errors[0].Location != "body.entries[1].profile_id" || p.Errors[1].Location != "body.entries[1].client_family" {
		t.Fatalf("batch errors = %+v", p.Errors)
	}
}

// The admin plugin settings read says which secrets are set; the write hands
// clear_secrets to the service, locates a refused value at its key, and
// answers a store failure as a 500, not a validation failure.
func TestAdminPluginSettingsSecretsAndFailures(t *testing.T) {
	h, _, plugins, _ := adminSettingsFixture(t)
	plugins.configured = []string{"token"}
	rec := do(t, h, http.MethodGet, adminSettingsBase+"/plugins/3", "", actingRequestAdmin)
	var read AdminPluginSettings
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &read) != nil || !slices.Equal(read.ConfiguredSecrets, []string{"token"}) || read.Values["region"] != "us" {
		t.Fatalf("read: %d %s", rec.Code, rec.Body)
	}
	plugins.configured = nil
	if rec := do(t, h, http.MethodGet, adminSettingsBase+"/plugins/3", "", actingRequestAdmin); !strings.Contains(rec.Body.String(), `"configured_secrets":[]`) {
		t.Fatalf("no configured secrets: %s", rec.Body)
	}

	if rec := do(t, h, http.MethodPut, adminSettingsBase+"/plugins/3", `{"values":{"region":"gb"},"clear_secrets":["login"]}`, actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("write: %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(plugins.write.ClearSecrets, []string{"login"}) || plugins.write.Values["region"] != "gb" {
		t.Fatalf("write = %+v", plugins.write)
	}

	plugins.writeErr = &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: `plugin user config key "token" is required`, Field: "values.token"}
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/plugins/3", `{"values":{}}`, actingRequestAdmin), TypeValidationFailed), "body.values.token", codeInvalid)
	plugins.writeErr = &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "token is required and cannot be cleared", Field: "clear_secrets[0]"}
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/plugins/3", `{"values":{},"clear_secrets":["token"]}`, actingRequestAdmin), TypeValidationFailed), "body.clear_secrets[0]", codeInvalid)
	plugins.writeErr = &handlers.APIError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Failed to store plugin settings"}
	requireProblem(t, do(t, h, http.MethodPut, adminSettingsBase+"/plugins/3", `{"values":{"region":"gb"}}`, actingRequestAdmin), TypeInternalError)
}

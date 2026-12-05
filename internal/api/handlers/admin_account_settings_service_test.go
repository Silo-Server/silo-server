package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A batch either lands whole or not at all: an entry refused after valid ones
// leaves nothing written, and the refusal names that entry.
func TestBatchAdminAccountSettingsIsAllOrNothing(t *testing.T) {
	handler, store := newValuesTestHandler(t)
	ctx := t.Context()
	set := func(key, value string) AdminSettingBatchEntry {
		return AdminSettingBatchEntry{Identity: SettingIdentityRequest{Key: key, Scope: "profile", ProfileID: "profile-1"}, Value: json.RawMessage(value)}
	}
	stored := func(key string) *userstore.SettingValue {
		t.Helper()
		value, err := store.GetSettingValue(ctx, userstore.SettingIdentity{Key: key, Scope: settingscontract.ScopeProfile, ProfileID: "profile-1"})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	offAccount := set(settingskeys.PlaybackPreferredQuality, `"720p"`)
	offAccount.Identity.ProfileID = "nobody"

	for name, c := range map[string]struct {
		entries []AdminSettingBatchEntry
		index   int
		field   string
	}{
		"invalid value":           {[]AdminSettingBatchEntry{set(settingskeys.UiTheme, `"cinema-light"`), set(settingskeys.PlaybackPreferredQuality, `"720p"`), set(settingskeys.PlaybackAutoSkipIntro, `"yes"`)}, 2, settingFieldValue},
		"profile off the account": {[]AdminSettingBatchEntry{set(settingskeys.UiTheme, `"cinema-light"`), offAccount}, 1, settingFieldProfileID},
		"one preference twice":    {[]AdminSettingBatchEntry{set(settingskeys.UiTheme, `"cinema-light"`), set(settingskeys.PlaybackAutoSkipIntro, `true`), set(settingskeys.PlaybackIntroSkipMode, `"always"`)}, 2, settingFieldKey},
	} {
		_, err := handler.BatchAdminAccountSettings(ctx, seamUserID, c.entries)
		var entryErr *SettingBatchEntryError
		if !errors.As(err, &entryErr) || entryErr.Index != c.index || entryErr.Err.Field != c.field {
			t.Fatalf("%s: err = %v, want entry %d field %s", name, err, c.index, c.field)
		}
		for _, entry := range c.entries {
			if stored(entry.Identity.Key) != nil {
				t.Fatalf("%s: %s was written by a refused batch", name, entry.Identity.Key)
			}
		}
	}

	// A valid batch lands whole, the mirrored companion included, and clearing
	// a value that is not stored changes nothing.
	views, err := handler.BatchAdminAccountSettings(ctx, seamUserID, []AdminSettingBatchEntry{
		set(settingskeys.UiTheme, `"cinema-light"`),
		set(settingskeys.PlaybackIntroSkipMode, `"always"`),
		{Identity: SettingIdentityRequest{Key: settingskeys.PlaybackPreferredQuality, Scope: "profile", ProfileID: "profile-1"}, Delete: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 3 || !views[0].IsSet || string(views[0].Value) != `"cinema-light"` || !views[1].IsSet || views[2].IsSet {
		t.Fatalf("views = %+v", views)
	}
	if stored(settingskeys.UiTheme) == nil || stored(settingskeys.PlaybackAutoSkipIntro) == nil {
		t.Fatal("the batch did not land whole")
	}
}

// An administrator's effective read applies the target profile's policy, not
// the one on the request context, and does not demand a device.
func TestResolveAdminEffectiveSettingsUsesTheTargetScope(t *testing.T) {
	handler, _ := newValuesTestHandler(t)
	ctx := access.SetScope(t.Context(), access.Scope{MaxPlaybackQuality: "480p"})
	if _, err := handler.SetAdminAccountSetting(ctx, seamUserID, SettingIdentityRequest{Key: settingskeys.PlaybackPreferredQuality, Scope: "profile", ProfileID: "profile-1"}, json.RawMessage(`"1080p"`)); err != nil {
		t.Fatal(err)
	}
	views, err := handler.ResolveAdminEffectiveSettings(ctx, seamUserID, AdminEffectiveSettingsQuery{
		Keys: []string{settingskeys.PlaybackPreferredQuality}, ProfileID: "profile-1",
		Scope: &access.Scope{MaxPlaybackQuality: "720p"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || string(views[0].Value) != `"720p"` || !views[0].Constrained {
		t.Fatalf("views = %+v, want the target's 720p ceiling", views)
	}
}

// An administrator sees only declared, non-secret plugin values, and which
// secret settings hold one.
func TestAdminPluginSettingsWithholdSecrets(t *testing.T) {
	manifest := &pluginv1.PluginManifest{UserConfigSchema: []*pluginv1.ConfigSchema{
		{Key: "region", JsonSchema: `{"type":"string"}`},
		{Key: "note"},
		{Key: "token", JsonSchema: `{"type":"string","format":"password"}`},
		{Key: "login", JsonSchema: `{"type":"string","writeOnly":true}`},
		{Key: "opaque", JsonSchema: `{"type":`},
		{Key: "login", JsonSchema: `{"type":"string"}`},
	}}
	public, secrets := plugins.UserConfigKeySets(manifest)
	if !slices.Equal(public, []string{"region", "note"}) || !slices.Equal(secrets, []string{"token", "login", "opaque"}) {
		t.Fatalf("public %v, secret %v", public, secrets)
	}
	stored := map[string]string{"region": "us", "token": "t-1", "login": "l-1", "opaque": " ", "renamed_token": "r-1"}
	if got := visibleUserConfig(stored, public); !maps.Equal(got, map[string]string{"region": "us"}) {
		t.Fatalf("visible = %v", got)
	}
	if got := configuredSecrets(stored, secrets); !slices.Equal(got, []string{"login", "token"}) {
		t.Fatalf("configured = %v, want the non-blank secrets, sorted", got)
	}
}

// An administrator's identity names exactly the members its scope uses: a
// member the scope does not use is refused at that member instead of being
// dropped (which wrote a narrower value at a broader scope), and a member
// the scope needs is refused at its own field, not at scope. Nothing is
// written.
func TestAdminSettingIdentityRefusesMembersTheScopeDoesNotUse(t *testing.T) {
	handler, store := newValuesTestHandler(t)
	ctx := t.Context()
	fields := func(err error) []string {
		t.Helper()
		var members SettingMemberErrors
		if !errors.As(err, &members) {
			t.Fatalf("err = %v, want member refusals", err)
		}
		var out []string
		for _, m := range members {
			if m.Status != 400 {
				t.Fatalf("member %s status %d", m.Field, m.Status)
			}
			out = append(out, m.Field)
		}
		return out
	}
	for name, c := range map[string]struct {
		req  SettingIdentityRequest
		want []string
	}{
		"account with a profile": {SettingIdentityRequest{Key: settingskeys.PlaybackAudioLanguage, Scope: "account", ProfileID: "profile-1"}, []string{settingFieldProfileID}},
		"profile with content and client members": {SettingIdentityRequest{Key: settingskeys.PlaybackAudioLanguage, Scope: "profile", ProfileID: "profile-1",
			ClientFamily: "tv", DeviceID: "tv-1", LibraryID: "3", SeriesID: "tv:1"}, []string{settingFieldClientFamily, settingFieldDeviceID, settingFieldLibraryID, settingFieldSeriesID}},
		"library with a series":  {SettingIdentityRequest{Key: settingskeys.PlaybackAudioLanguage, Scope: "profile_library", ProfileID: "profile-1", LibraryID: "3", SeriesID: "tv:1"}, []string{settingFieldSeriesID}},
		"client without family":  {SettingIdentityRequest{Key: settingskeys.UiCardPresentation, Scope: "profile_client", ProfileID: "profile-1"}, []string{settingFieldClientFamily}},
		"device without device":  {SettingIdentityRequest{Key: settingskeys.UiTheme, Scope: "profile_device", ProfileID: "profile-1"}, []string{settingFieldDeviceID}},
		"missing and extra both": {SettingIdentityRequest{Key: settingskeys.UiTheme, Scope: "profile_device", LibraryID: "3"}, []string{settingFieldProfileID, settingFieldDeviceID, settingFieldLibraryID}},
	} {
		_, err := handler.SetAdminAccountSetting(ctx, seamUserID, c.req, json.RawMessage(`"en"`))
		if got := fields(err); !slices.Equal(got, c.want) {
			t.Fatalf("%s: set refused %v, want %v", name, got, c.want)
		}
		if got := fields(handler.DeleteAdminAccountSetting(ctx, seamUserID, c.req)); !slices.Equal(got, c.want) {
			t.Fatalf("%s: delete refused %v, want %v", name, got, c.want)
		}
	}

	valid := AdminSettingBatchEntry{Identity: SettingIdentityRequest{Key: settingskeys.UiTheme, Scope: "profile", ProfileID: "profile-1"}, Value: json.RawMessage(`"cinema-light"`)}
	extra := AdminSettingBatchEntry{Identity: SettingIdentityRequest{Key: settingskeys.PlaybackAudioLanguage, Scope: "profile", ProfileID: "profile-1", LibraryID: "3"}, Value: json.RawMessage(`"fr"`)}
	_, err := handler.BatchAdminAccountSettings(ctx, seamUserID, []AdminSettingBatchEntry{valid, extra})
	var entryErr *SettingBatchEntryError
	if !errors.As(err, &entryErr) || entryErr.Index != 1 || !slices.Equal(fields(entryErr.Err), []string{settingFieldLibraryID}) {
		t.Fatalf("batch err = %v, want entry 1 refused at library_id", err)
	}
	for _, key := range []string{settingskeys.UiTheme, settingskeys.PlaybackAudioLanguage} {
		if value, err := store.GetSettingValue(ctx, userstore.SettingIdentity{Key: key, Scope: settingscontract.ScopeProfile, ProfileID: "profile-1"}); err != nil || value != nil {
			t.Fatalf("%s at profile scope = %+v, %v; a refused write landed", key, value, err)
		}
	}
}

// pluginSchemas is a fixed user_config_schema for UserConfigStore.
type pluginSchemas []*pluginv1.ConfigSchema

func (s pluginSchemas) UserConfigSchema(context.Context, int) ([]*pluginv1.ConfigSchema, error) {
	return s, nil
}

// rotatingSettingsStore stands in for a concurrent writer: the first time the
// write reads the account's settings, it rotates token behind the write's
// back. It also fails SetSetting when fail is set. It hides the backend's
// settings transaction, so the write takes its non-transactional path.
type rotatingSettingsStore struct {
	userstore.UserStore
	rotated bool
	fail    error
	writes  []string
}

func (s *rotatingSettingsStore) ListSettings(ctx context.Context) ([]userstore.SettingEntry, error) {
	entries, err := s.UserStore.ListSettings(ctx)
	if err == nil && !s.rotated {
		s.rotated = true
		err = s.UserStore.SetSetting(ctx, "plugin.3.token", "t-rotated")
	}
	return entries, err
}

func (s *rotatingSettingsStore) SetSetting(ctx context.Context, key, value string) error {
	if s.fail != nil {
		return s.fail
	}
	s.writes = append(s.writes, key)
	return s.UserStore.SetSetting(ctx, key, value)
}

// An administrator's plugin write keeps the secrets it leaves out inside the
// store's write: it never writes back a value read earlier, so a secret
// rotated meanwhile keeps its new value. clear_secrets removes an optional
// secret; a required one cannot be cleared or left without a value. A store
// failure is a 500, never a validation failure.
func TestAdminPluginSettingsWriteKeepsAndClearsSecrets(t *testing.T) {
	ctx := t.Context()
	schema := pluginSchemas{
		{Key: "region", JsonSchema: `{"type":"string"}`},
		{Key: "token", Required: true, JsonSchema: `{"type":"string","format":"password"}`},
		{Key: "login", JsonSchema: `{"type":"string","writeOnly":true}`},
	}
	manifest := &pluginv1.PluginManifest{UserConfigSchema: schema}
	_, sqlite := newValuesTestHandler(t)
	stored := func() map[string]string {
		t.Helper()
		values, err := plugins.NewUserConfigStore(testUserStoreProvider{store: sqlite}, schema).Get(ctx, seamUserID, 3)
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	// renamed_token is a value the schema no longer declares, which an
	// administrator is never shown and so must not lose.
	for key, value := range map[string]string{"region": "us", "token": "t-1", "login": "l-1", "renamed_token": "r-1"} {
		if err := sqlite.SetSetting(ctx, "plugin.3."+key, value); err != nil {
			t.Fatal(err)
		}
	}

	rotating := &rotatingSettingsStore{UserStore: sqlite}
	configs := plugins.NewUserConfigStore(testUserStoreProvider{store: rotating}, schema)
	if err := replaceAdminUserConfig(ctx, configs, seamUserID, 3, manifest, AdminPluginSettingsWrite{Values: map[string]string{"region": "gb"}}); err != nil {
		t.Fatal(err)
	}
	if got := stored(); !maps.Equal(got, map[string]string{"region": "gb", "token": "t-rotated", "login": "l-1", "renamed_token": "r-1"}) {
		t.Fatalf("stored = %v, want region replaced and the rotated token and undeclared value kept", got)
	}
	if !slices.Equal(rotating.writes, []string{"plugin.3.region"}) {
		t.Fatalf("the write wrote %v; it must not write a kept secret", rotating.writes)
	}

	// The backend's own transaction path clears an optional secret.
	transactional := plugins.NewUserConfigStore(testUserStoreProvider{store: sqlite}, schema)
	if err := replaceAdminUserConfig(ctx, transactional, seamUserID, 3, manifest, AdminPluginSettingsWrite{Values: map[string]string{"region": "gb"}, ClearSecrets: []string{"login"}}); err != nil {
		t.Fatal(err)
	}
	if got := stored(); !maps.Equal(got, map[string]string{"region": "gb", "token": "t-rotated", "renamed_token": "r-1"}) {
		t.Fatalf("stored = %v, want login cleared", got)
	}

	for name, c := range map[string]struct {
		write AdminPluginSettingsWrite
		field string
	}{
		"clear a required secret":  {AdminPluginSettingsWrite{Values: map[string]string{}, ClearSecrets: []string{"login", "token"}}, "clear_secrets[1]"},
		"clear a public setting":   {AdminPluginSettingsWrite{Values: map[string]string{}, ClearSecrets: []string{"region"}}, "clear_secrets[0]"},
		"clear and set one secret": {AdminPluginSettingsWrite{Values: map[string]string{"login": "l-2"}, ClearSecrets: []string{"login"}}, "clear_secrets[0]"},
		"blank a required secret":  {AdminPluginSettingsWrite{Values: map[string]string{"token": " "}}, "values.token"},
		"an undeclared setting":    {AdminPluginSettingsWrite{Values: map[string]string{"extra": "x"}}, "values.extra"},
	} {
		err := replaceAdminUserConfig(ctx, transactional, seamUserID, 3, manifest, c.write)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Field != c.field {
			t.Fatalf("%s: err = %v, want a 400 at %s", name, err, c.field)
		}
	}
	if got := stored(); !maps.Equal(got, map[string]string{"region": "gb", "token": "t-rotated", "renamed_token": "r-1"}) {
		t.Fatalf("stored = %v after refused writes", got)
	}

	// A required secret that was never stored cannot be kept.
	if err := sqlite.DeleteSetting(ctx, "plugin.3.token"); err != nil {
		t.Fatal(err)
	}
	err := replaceAdminUserConfig(ctx, transactional, seamUserID, 3, manifest, AdminPluginSettingsWrite{Values: map[string]string{"region": "fr"}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Field != "values.token" {
		t.Fatalf("kept missing required secret: err = %v, want a 400 at values.token", err)
	}

	failing := plugins.NewUserConfigStore(testUserStoreProvider{store: &rotatingSettingsStore{UserStore: sqlite, rotated: true, fail: errors.New("connection reset")}}, schema)
	err = replaceAdminUserConfig(ctx, failing, seamUserID, 3, manifest, AdminPluginSettingsWrite{Values: map[string]string{"region": "fr", "token": "t-2"}})
	if !errors.As(err, &apiErr) || apiErr.Status != 500 || apiErr.Field != "" {
		t.Fatalf("store failure: err = %v, want a 500", err)
	}
}

// An administrator's plugin write decides what to keep from the handler's read
// of the plugin's schema. When an upgrade lands before the store's write and
// changes which keys are declared, required or secret, the write is refused as
// a 409 and stores nothing: under the new schema it could delete a value the
// administrator was never shown or did not ask to clear.
func TestAdminPluginSettingsWriteRefusesSchemaChangedByUpgrade(t *testing.T) {
	ctx := t.Context()
	region := &pluginv1.ConfigSchema{Key: "region", JsonSchema: `{"type":"string"}`}
	note := &pluginv1.ConfigSchema{Key: "note", JsonSchema: `{"type":"string"}`}
	token := &pluginv1.ConfigSchema{Key: "token", JsonSchema: `{"type":"string","format":"password"}`}
	requiredToken := &pluginv1.ConfigSchema{Key: "token", Required: true, JsonSchema: `{"type":"string","format":"password"}`}
	for name, c := range map[string]struct {
		before, after pluginSchemas
		write         AdminPluginSettingsWrite
	}{
		"a stored key becomes a secret": {pluginSchemas{region}, pluginSchemas{region, token}, AdminPluginSettingsWrite{Values: map[string]string{"region": "gb"}}},
		"a setting is removed":          {pluginSchemas{region, note, token}, pluginSchemas{region, token}, AdminPluginSettingsWrite{Values: map[string]string{"region": "gb"}}},
		"a cleared secret is required":  {pluginSchemas{region, token}, pluginSchemas{region, requiredToken}, AdminPluginSettingsWrite{Values: map[string]string{"region": "gb"}, ClearSecrets: []string{"token"}}},
		"a schema appears":              {nil, pluginSchemas{token}, AdminPluginSettingsWrite{Values: map[string]string{}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, sqlite := newValuesTestHandler(t)
			want := map[string]string{"region": "us", "note": "n-1", "token": "t-1"}
			for key, value := range want {
				if err := sqlite.SetSetting(ctx, "plugin.3."+key, value); err != nil {
					t.Fatal(err)
				}
			}
			upgraded := plugins.NewUserConfigStore(testUserStoreProvider{store: sqlite}, c.after)
			err := replaceAdminUserConfig(ctx, upgraded, seamUserID, 3, &pluginv1.PluginManifest{UserConfigSchema: c.before}, c.write)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != 409 {
				t.Fatalf("err = %v, want a 409", err)
			}
			got, err := upgraded.Get(ctx, seamUserID, 3)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got, want) {
				t.Fatalf("stored = %v, want %v unchanged", got, want)
			}
		})
	}
}

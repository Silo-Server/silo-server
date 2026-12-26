package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type fakeLifecycle struct {
	viewer     mediarequests.Viewer
	id, reason string
	err        error
	// requestsDisabled turns requests off for the server.
	requestsDisabled bool
	// profileBlocked reports the viewer's profile blocked from requests.
	profileBlocked bool
	// accountRefused reports the viewer's account may not request.
	accountRefused bool
}

func (f *fakeLifecycle) Cancel(_ context.Context, v mediarequests.Viewer, id, reason string) (*mediarequests.Request, error) {
	f.viewer = v
	f.id = id
	f.reason = reason
	return fixtureMediaRequest(id, 949), f.err
}
func (f *fakeLifecycle) RemoveFailed(_ context.Context, v mediarequests.Viewer, id string) error {
	f.viewer = v
	f.id = id
	return f.err
}
func (f *fakeLifecycle) GetFeatureStatus(_ context.Context, v mediarequests.Viewer) (mediarequests.FeatureStatus, error) {
	f.viewer = v
	return mediarequests.FeatureStatus{RequestsEnabled: !f.requestsDisabled, RatingRestrictionsEnforced: true, ProfileRequestsBlocked: f.profileBlocked}, f.err
}

type fakeWatchLifecycle struct {
	version               watchsync.ConnectionVersion
	updateCalls           int
	missingConnection     bool
	credentialsConfigured bool
	displayName           string
	connectionSettings    []watchsync.ConnectionSetting
	settingValues         map[string]any
	lastUpdate            watchsync.ConnectionUpdate
	WatchProviderService
	user         int
	profile, key string
	limit        int
	err          error
}

func (f *fakeWatchLifecycle) ListProviders() []watchsync.ProviderSummary {
	if f.connectionSettings == nil {
		return nil
	}
	return []watchsync.ProviderSummary{{Key: "simkl", DisplayName: "Simkl", ConnectionSettings: f.connectionSettings}}
}
func (f *fakeWatchLifecycle) GetConnectionStatus(_ context.Context, u int, p, key string) (watchsync.ConnectionStatus, error) {
	f.user, f.profile, f.key = u, p, key
	if f.version.ID == "" && !f.missingConnection {
		f.version = watchsync.ConnectionVersion{ID: "connection-1", UpdatedAt: fixedTime()}
	}
	return watchsync.ConnectionStatus{Version: f.version, Provider: key, Connected: !f.missingConnection, CredentialsConfigured: f.credentialsConfigured, DisplayName: f.displayName,
		ConnectionSettings: f.connectionSettings, ConnectionSettingValues: f.settingValues}, f.err
}
func (f *fakeWatchLifecycle) PollDeviceAuth(_ context.Context, u int, p, key, id string) (watchsync.Connection, error) {
	f.user, f.profile, f.key = u, p, key
	return watchsync.Connection{AccessToken: "secret-token"}, f.err
}
func (f *fakeWatchLifecycle) StartDeviceAuth(_ context.Context, u int, p, key string) (watchsync.DeviceAuthSession, error) {
	f.user, f.profile, f.key = u, p, key
	return watchsync.DeviceAuthSession{ID: "auth-1", DeviceCode: "private-code", ExpiresAt: fixedTime(), UserCode: "PUBLIC", Provider: key}, f.err
}
func (f *fakeWatchLifecycle) ListSyncRuns(_ context.Context, u int, p, key string, limit int) ([]watchsync.SyncRun, error) {
	f.user, f.profile, f.key, f.limit = u, p, key, limit
	return nil, f.err
}
func (f *fakeWatchLifecycle) RequestManualSync(_ context.Context, u int, p, key string) (watchsync.ManualSyncResult, error) {
	return watchsync.ManualSyncResult{Run: watchsync.SyncRun{ID: "run-1", ConnectionID: "connection-1", Provider: key, Trigger: "manual", Status: "running", StartedAt: fixedTime(), CreatedAt: fixedTime()}}, f.err
}
func lifecycleHandler(r *fakeLifecycle, w *fakeWatchLifecycle) http.Handler {
	deps := requestDeps(fixtureRequests())
	deps.RequestLifecycle = r
	deps.WatchProviders = w
	return NewHandler(deps)
}

func TestWatchProviderLifecycleScopeAndSecrets(t *testing.T) {
	w := &fakeWatchLifecycle{}
	h := lifecycleHandler(&fakeLifecycle{}, w)
	for _, path := range []string{"/watch-providers", "/watch-providers/trakt/connection", "/watch-providers/trakt/sync-runs"} {
		rec := do(t, h, http.MethodGet, Prefix+path, "", requestOwner)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if w.user != 1 || w.profile != "p-owner" || w.limit != 10 {
		t.Fatalf("scope/window: %+v", w)
	}
	for _, tc := range []struct{ path, body string }{{"device-code", ""}, {"poll", `{"auth_session_id":"00000000-0000-4000-8000-000000000001"}`}} {
		rec := do(t, h, http.MethodPost, Prefix+"/watch-providers/trakt/auth/"+tc.path, tc.body, requestOwner)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "secret-token") || strings.Contains(rec.Body.String(), "private-code") {
			t.Fatal("provider credential exposed")
		}
	}
	rec := do(t, h, http.MethodGet, Prefix+"/watch-providers/trakt/sync-runs?limit=51", "", requestOwner)
	requireProblem(t, rec, TypeValidationFailed)
	rec = do(t, h, http.MethodGet, Prefix+"/watch-providers/trakt/connection", "", nil)
	requireProblem(t, rec, TypeAuthenticationRequired)
}
func (f *fakeWatchLifecycle) UpdateConnection(ctx context.Context, u int, p, key string, update watchsync.ConnectionUpdate) (watchsync.ConnectionStatus, error) {
	panic("unused")
}
func (f *fakeWatchLifecycle) DeleteConnection(_ context.Context, u int, p, key string) error {
	f.user, f.profile, f.key = u, p, key
	return f.err
}
func (f *fakeWatchLifecycle) ConnectAPIKeyWithConfig(_ context.Context, u int, p, key, apiKey string, config watchsync.ConnectionConfigValues) (watchsync.Connection, error) {
	f.user, f.profile, f.key = u, p, key
	return watchsync.Connection{AccessToken: "secret-token"}, f.err
}

func requestLifecycleFixtureCases() []fixtureCase {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	cases := []fixtureCase{
		{name: "watch_providers_ok", operationID: "listWatchProviders", method: http.MethodGet, path: Prefix + "/watch-providers", schema: "CollectionWatchProviderSummary"},
		{name: "watch_provider_runs_ok", operationID: "listWatchProviderSyncRuns", method: http.MethodGet, path: Prefix + "/watch-providers/trakt/sync-runs", schema: "CollectionWatchProviderSyncRun"},
		{name: "watch_provider_sync_ok", operationID: "triggerWatchProviderSync", method: http.MethodPost, path: Prefix + "/watch-providers/trakt/sync", schema: "WatchProviderSyncOutputBody", status: http.StatusAccepted},
		{name: "watch_provider_delete_ok", operationID: "deleteWatchProviderConnection", method: http.MethodDelete, path: Prefix + "/watch-providers/trakt/connection", status: http.StatusNoContent},
		{name: "request_status_ok", operationID: "getRequestStatus", method: http.MethodGet, path: Prefix + "/requests/status", schema: "FeatureStatus"},
		{name: "remove_failed_request_ok", operationID: "removeFailedRequest", method: http.MethodDelete, path: Prefix + "/requests/r-1", status: http.StatusNoContent},
		{name: "cancel_request_ok", operationID: "cancelRequest", method: http.MethodPost, path: Prefix + "/requests/r-1/cancel", body: `{"reason":"No longer needed"}`, schema: "MediaRequest"},
		{name: "watch_provider_connection_ok", operationID: opGetWatchProviderConnection, method: http.MethodGet, path: Prefix + "/watch-providers/trakt/connection", schema: "WatchProviderConnection"},
		{name: "watch_provider_device_auth_ok", operationID: "startWatchProviderDeviceAuth", method: http.MethodPost, path: Prefix + "/watch-providers/trakt/auth/device-code", schema: "WatchProviderDeviceAuth"},
		{name: "watch_provider_poll_ok", operationID: "pollWatchProviderDeviceAuth", method: http.MethodPost, path: Prefix + "/watch-providers/trakt/auth/poll", body: `{"auth_session_id":"00000000-0000-4000-8000-000000000001"}`, schema: "WatchProviderConnection"},
		{name: "watch_provider_api_key_ok", operationID: "connectWatchProviderAPIKey", method: http.MethodPost, path: Prefix + "/watch-providers/trakt/auth/api-key", body: `{"api_key":"synthetic-token"}`, schema: "WatchProviderConnection"},
		{name: "watch_provider_update_ok", operationID: "updateWatchProviderConnection", method: http.MethodPatch, path: Prefix + "/watch-providers/trakt/connection", body: `{"scrobble_enabled":true}`, schema: "WatchProviderSettings"},
		{name: "watch_provider_settings_ok", operationID: "getWatchProviderSettings", method: http.MethodGet, path: Prefix + "/watch-providers/trakt/connection/settings", schema: "WatchProviderSettings"},
	}
	for i := range cases {
		cases[i].headers = viewer
		if cases[i].operationID == "updateWatchProviderConnection" {
			fake := new(fakeWatchLifecycle)
			current, _ := fake.GetConnectionStatus(context.Background(), 1, "p-owner", "trakt")
			cases[i].headers = with(viewer, "If-Match", watchConnectionTag(1, "p-owner", "trakt", current).String())
		}
		if cases[i].operationID == "getWatchProviderSettings" || cases[i].operationID == "updateWatchProviderConnection" {
			cases[i].assertHeaders = []string{"Content-Type", "Cache-Control", "ETag"}
		}

		if cases[i].status == 0 {
			cases[i].status = http.StatusOK
		}
		cases[i].scenario = "Profile-scoped lifecycle response with synthetic provider state."
		if len(cases[i].assertHeaders) == 0 {
			cases[i].assertHeaders = []string{"Content-Type", "Cache-Control"}
		}
		if cases[i].status == http.StatusNoContent {
			cases[i].assertHeaders = []string{"Cache-Control"}
		} else {
			cases[i].schema = "#/components/schemas/" + cases[i].schema
		}
	}
	return cases
}

func (f *fakeWatchLifecycle) UpdateConnectionConditional(ctx context.Context, u int, p, key string, expected watchsync.ConnectionVersion, update watchsync.ConnectionUpdate) (watchsync.ConnectionStatus, error) {
	f.updateCalls++
	f.lastUpdate = update
	f.version.UpdatedAt = f.version.UpdatedAt.Add(time.Microsecond)
	return f.GetConnectionStatus(ctx, u, p, key)
}

func (f *fakeLifecycle) RequestCapabilityAllowed(context.Context, mediarequests.Viewer) (bool, error) {
	return !f.accountRefused && !f.profileBlocked, f.err
}

// The web app tells a blocked profile, which loses request discovery, from an
// account that may not request, which keeps it, by watchlist_titles_supported:
// both answer allowed: false.
func TestRequestStatusTellsProfileBlockFromAccountRefusal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		lifecycle       fakeLifecycle
		allowed, titles bool
	}{
		{name: "allowed", allowed: true, titles: true},
		{name: "account refused", lifecycle: fakeLifecycle{accountRefused: true}, titles: true},
		{name: "profile blocked", lifecycle: fakeLifecycle{profileBlocked: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := requestDeps(fixtureRequests())
			deps.RequestLifecycle = &tc.lifecycle
			deps.WatchlistTitles = &fakeWatchlistTitles{}
			deps.WatchlistRequests = &fakeWatchlistRequests{}
			rec := do(t, NewHandler(deps), http.MethodGet, Prefix+"/requests/status", "", requestOwner)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			var status struct {
				Enabled bool `json:"requests_enabled"`
				Allowed bool `json:"allowed"`
				Titles  bool `json:"watchlist_titles_supported"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
				t.Fatal(err)
			}
			if !status.Enabled || status.Allowed != tc.allowed || status.Titles != tc.titles {
				t.Fatalf("status = %+v, want enabled, allowed %v, titles %v", status, tc.allowed, tc.titles)
			}
		})
	}
}

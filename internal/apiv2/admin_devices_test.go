package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type fakeAdminDevices struct {
	calls        int
	rows         []handlers.AdminDeviceSummaryView // replaces the fixture rows
	user, device string
}

func (f *fakeAdminDevices) ReadAdminDevices(context.Context) ([]handlers.AdminDeviceSummaryView, error) {
	f.calls++
	if f.rows != nil {
		return f.rows, nil
	}
	return []handlers.AdminDeviceSummaryView{{UserID: 2, Username: "same", DeviceID: "shared", DeviceName: "Screen", LastUpdated: "2026-09-01T01:02:03.123456Z"}, {UserID: 1, Username: "same", DeviceID: "shared", DeviceName: "Screen", LastUpdated: "2026-09-01T01:02:03.123456Z"}}, nil
}
func (f *fakeAdminDevices) ReadAdminDevice(_ context.Context, user, device string) (*handlers.AdminDeviceDetailView, error) {
	f.calls++
	f.user = user
	f.device = device
	var view handlers.AdminDeviceDetailView
	err := json.Unmarshal([]byte(`{"user_id":2,"device_id":"screen/one","profiles":[{"profile_id":"child","profile_name":"Child","override_count":1,"last_updated":"2026-09-01T01:02:03Z"}],"settings":[{"user_id":2,"profile_id":"child","key":"legacy","value":"true","updated_at":"2026-09-01T01:02:03Z"}]}`), &view)
	return &view, err
}
func adminDeviceFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_devices", operationID: "listAdminDevices", method: "GET", path: Prefix + "/admin/devices", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/CollectionAdminDeviceMetadata", scenario: "Account/device composite identity distinguishes a shared device ID; absent profile metadata is an empty array."},
		{name: "admin_device", operationID: "getAdminDevice", method: "GET", path: Prefix + "/admin/devices/2/screen%2Fone", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/AdminDeviceDetail", scenario: "Device detail preserves profile identities and legacy compatibility settings; canonical overrides use the settings-values API."},
	}
}

func (f *fakeAdminDevices) AdminDevicesAvailable() bool { return true }

// adminDeviceAccountFixtureCases is apart from adminDeviceFixtureCases because
// a case added before others renumbers their request IDs.
func adminDeviceAccountFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_device_accounts", operationID: "listAdminDeviceAccounts", method: "GET", path: Prefix + "/admin/devices/accounts?summary=true", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/AdminDeviceAccountPage", scenario: "Two accounts share a username and a device ID and stay separate; each totals its own devices."},
	}
}

// Following the cursor lists each account once, two of which share a username,
// and the summary counts every device, not the page's. The web shows these
// counts next to ones it works out itself, so each boundary has to match it.
func TestAdminDeviceAccountsPageAndSummarize(t *testing.T) {
	now := time.Now()
	device := func(user int, name, id, platform string, overrides int, age time.Duration) handlers.AdminDeviceSummaryView {
		return handlers.AdminDeviceSummaryView{UserID: user, Username: name, DeviceID: id, DevicePlatform: platform, OverrideCount: overrides, LastUpdated: now.Add(-age).UTC().Format(time.RFC3339Nano)}
	}
	const day = 24 * time.Hour
	never := device(3, "same", "never", "homebrew", 1, 0)
	never.LastUpdated = ""
	deps := fixtureDeps()
	deps.AdminDevices = &fakeAdminDevices{rows: []handlers.AdminDeviceSummaryView{
		device(1, "Bailey", "a", "tvOS", 6, time.Hour),             // flagged: 6 overrides
		device(1, "Bailey", "b", "android", 4, 2*day),              // flagged: twice the mobile median
		device(1, "Bailey", "c", "iOS", 2, 10*day),                 // the mobile median
		device(2, "same", "d", "iOS", 1, 40*day),                   // flagged: unused, with an override
		device(3, "same", "e", "NVIDIA Shield browser", 0, 40*day), // unused, nothing to flag
		never,
	}}
	h := newTestHandler(t, deps)

	var got []AdminDeviceAccount
	var summary *AdminDevicesSummary
	query := url.Values{"limit": {"1"}, "summary": {"true"}}
	for range 4 {
		req := httptest.NewRequest(http.MethodGet, Prefix+"/admin/devices/accounts?"+query.Encode(), nil)
		for k, v := range bearer(adminToken) {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var page AdminDeviceAccountPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		got, summary = append(got, page.Items...), page.Summary
		if !page.Page.HasMore {
			break
		}
		query.Set("cursor", page.Page.NextCursor)
	}
	want := []AdminDeviceAccount{
		{UserID: "1", Username: "Bailey", DeviceCount: 3, OverrideCount: 12, FlaggedCount: 2},
		{UserID: "2", Username: "same", DeviceCount: 1, OverrideCount: 1, FlaggedCount: 1},
		{UserID: "3", Username: "same", DeviceCount: 2, OverrideCount: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("accounts = %+v\nwant %+v", got, want)
	}
	wantSummary := &AdminDevicesSummary{
		Accounts: 3, Devices: 6, FlaggedDevices: 3, HDRCapable: 2,
		OverrideCounts: []AdminDeviceOverrideCount{{6, 1}, {4, 1}, {2, 1}, {1, 2}, {0, 1}},
		PlatformKinds:  []AdminDevicePlatformKind{{"desktop", 1, 0}, {"mobile", 3, 2}, {"tv", 1, 6}, {"unknown", 1, 1}},
		Activity:       AdminDeviceActivity{Day: 1, Week: 1, Month: 1, Older: 2, Unknown: 1},
	}
	if !reflect.DeepEqual(summary, wantSummary) {
		t.Errorf("summary = %+v\nwant %+v", summary, wantSummary)
	}
}

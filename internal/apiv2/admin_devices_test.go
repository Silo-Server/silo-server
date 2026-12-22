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
		{name: "admin_devices", operationID: "listAdminDevices", method: "GET", path: Prefix + "/admin/devices?summary=true", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/AdminDevicePage", scenario: "Account/device composite identity distinguishes a shared device ID; absent profile metadata is an empty array; summary counts the whole list."},
		{name: "admin_device", operationID: "getAdminDevice", method: "GET", path: Prefix + "/admin/devices/2/screen%2Fone", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/AdminDeviceDetail", scenario: "Device detail preserves profile identities and legacy compatibility settings; canonical overrides use the settings-values API."},
	}
}

func (f *fakeAdminDevices) AdminDevicesAvailable() bool { return true }

// adminDeviceRows is a small fleet: three accounts, one device ID shared by two
// of them, two devices last active at the same moment and one never seen.
func adminDeviceRows(now time.Time) []handlers.AdminDeviceSummaryView {
	ago := func(days int) string { return now.AddDate(0, 0, -days).UTC().Format(time.RFC3339Nano) }
	rows := []handlers.AdminDeviceSummaryView{
		{UserID: 1, Username: "Bailey", DeviceID: "shared", DeviceName: "Living Room", DevicePlatform: "tvOS", OverrideCount: 7, LastUpdated: ago(2)},
		{UserID: 2, Username: "alex", DeviceID: "shared", DeviceName: "Living Room", DevicePlatform: "tvOS", LastUpdated: ago(2)},
		{UserID: 2, Username: "alex", DeviceID: "phone", DeviceName: "Pixel", DevicePlatform: "android", ClientVersion: "1.3.0", ClientBuild: "31", OverrideCount: 1, LastUpdated: ago(40)},
		{UserID: 3, Username: "casey", DeviceID: "browser", DeviceName: "chrome on Linux", DevicePlatform: "web", OverrideCount: 1, LastUpdated: ago(0)},
		{UserID: 3, Username: "casey", DeviceID: "never", DeviceName: "Old box", DevicePlatform: "homebrew"},
	}
	if err := json.Unmarshal([]byte(`[{"profile_id":"p-kids","profile_name":"Kids Room"}]`), &rows[1].Profiles); err != nil {
		panic(err)
	}
	return rows
}

// readAdminDevices follows the list from its first page to its last and returns
// "account/device" for every row, with the first page's summary.
func readAdminDevices(t *testing.T, h http.Handler, query url.Values) ([]string, *AdminDevicesSummary) {
	t.Helper()
	var keys []string
	var summary *AdminDevicesSummary
	query.Set("summary", "true")
	for range 10 {
		rec := getAdminDevices(h, query)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /admin/devices?%s = %d: %s", query.Encode(), rec.Code, rec.Body.String())
		}
		var page AdminDevicePage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if summary == nil {
			summary = page.Summary
		}
		for _, item := range page.Items {
			keys = append(keys, string(item.UserID)+"/"+item.DeviceID)
		}
		if !page.Page.HasMore {
			return keys, summary
		}
		query.Set("cursor", page.Page.NextCursor)
	}
	t.Fatalf("the list never ended: %v", keys)
	return nil, nil
}

func getAdminDevices(h http.Handler, query url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, Prefix+"/admin/devices?"+query.Encode(), nil)
	for k, v := range bearer(adminToken) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Filters and orders apply to every device, not to the page, and following the
// cursor one row at a time returns each selected device once: also where two
// devices tie on the sort field, share a device ID, or were never seen.
func TestAdminDevicesFilterSortAndPageTheWholeList(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminDevices = &fakeAdminDevices{rows: adminDeviceRows(time.Now())}
	h := newTestHandler(t, deps)

	for name, tc := range map[string]struct {
		query    string
		want     []string
		matching int
		kinds    AdminDevicePlatformKinds
	}{
		"default order": {
			"", []string{"3/browser", "2/shared", "1/shared", "2/phone", "3/never"}, 5,
			AdminDevicePlatformKinds{TV: 2, Mobile: 1, Desktop: 1, Unknown: 1},
		},
		"oldest first": {
			"sort=last_updated", []string{"3/never", "2/phone", "2/shared", "1/shared", "3/browser"}, 5,
			AdminDevicePlatformKinds{TV: 2, Mobile: 1, Desktop: 1, Unknown: 1},
		},
		"account names ignore case": {
			"sort=username", []string{"2/shared", "2/phone", "1/shared", "3/browser", "3/never"}, 5,
			AdminDevicePlatformKinds{TV: 2, Mobile: 1, Desktop: 1, Unknown: 1},
		},
		"most overrides, ties by activity": {
			"sort=-override_count", []string{"1/shared", "3/browser", "2/phone", "2/shared", "3/never"}, 5,
			AdminDevicePlatformKinds{TV: 2, Mobile: 1, Desktop: 1, Unknown: 1},
		},
		"every search word, in any field":      {"q=ALEX+kids", []string{"2/shared"}, 1, AdminDevicePlatformKinds{TV: 1}},
		"the app version as the page shows it": {"q=1.3.0+%2831%29", []string{"2/phone"}, 1, AdminDevicePlatformKinds{Mobile: 1}},
		"kind counts ignore the kind filter": {
			"platform_kind=mobile&platform_kind=desktop&min_overrides=1", []string{"3/browser", "2/phone"}, 2,
			AdminDevicePlatformKinds{TV: 1, Mobile: 1, Desktop: 1},
		},
		"active":                         {"active_within_days=7", []string{"3/browser", "2/shared", "1/shared"}, 3, AdminDevicePlatformKinds{TV: 2, Desktop: 1}},
		"inactive includes a never-seen": {"inactive_for_days=30", []string{"2/phone", "3/never"}, 2, AdminDevicePlatformKinds{Mobile: 1, Unknown: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			query, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			query.Set("limit", "1")
			got, summary := readAdminDevices(t, h, query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("devices = %v, want %v", got, tc.want)
			}
			want := AdminDevicesSummary{Devices: 5, Accounts: 3, Matching: tc.matching, PlatformKinds: tc.kinds}
			if summary == nil || *summary != want {
				t.Errorf("summary = %+v, want %+v", summary, want)
			}
		})
	}
}

// A cursor continues the list it came from, at any page size; with another
// filter or order it would skip or repeat devices, so it is refused.
func TestAdminDevicesCursorIsBoundToFilterAndOrder(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminDevices = &fakeAdminDevices{rows: adminDeviceRows(time.Now())}
	h := newTestHandler(t, deps)

	var page AdminDevicePage
	if err := json.Unmarshal(getAdminDevices(h, url.Values{"limit": {"1"}}).Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for query, status := range map[string]int{
		"limit=200":               http.StatusOK,
		"limit=1&sort=username":   http.StatusBadRequest,
		"limit=1&min_overrides=1": http.StatusBadRequest,
	} {
		changed, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		changed.Set("cursor", page.Page.NextCursor)
		if rec := getAdminDevices(h, changed); rec.Code != status {
			t.Errorf("GET ?%s with a cursor = %d, want %d: %s", query, rec.Code, status, rec.Body.String())
		}
	}
}

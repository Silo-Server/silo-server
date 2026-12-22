package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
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
func (f *fakeAdminDevices) ReadAdminUserDevices(_ context.Context, user int) ([]handlers.AdminUserDeviceView, error) {
	var views []handlers.AdminUserDeviceView
	for _, row := range f.rows {
		if row.UserID == user {
			views = append(views, handlers.AdminUserDeviceView{AdminDeviceSummaryView: row})
		}
	}
	if views == nil {
		return nil, auth.ErrNotFound
	}
	return views, nil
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

// adminDeviceAccountFixtureCases is apart from adminDeviceFixtureCases because
// a case added before others renumbers their request IDs.
func adminDeviceAccountFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_device_accounts", operationID: "listAdminDeviceAccounts", method: "GET", path: Prefix + "/admin/devices/accounts?summary=true", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/AdminDeviceAccountPage", scenario: "Two accounts share a username and a device ID and stay separate; each totals its own devices."},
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
		rec := getAdminDevices(h, "", query)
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

func getAdminDevices(h http.Handler, path string, query url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, Prefix+"/admin/devices"+path+"?"+query.Encode(), nil)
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
		"one account":                    {"user_id=2", []string{"2/shared", "2/phone"}, 2, AdminDevicePlatformKinds{TV: 1, Mobile: 1}},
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
			accounts := map[string]bool{}
			for _, key := range tc.want {
				accounts[strings.SplitN(key, "/", 2)[0]] = true
			}
			want := AdminDevicesSummary{Devices: 5, Accounts: 3, Matching: tc.matching, MatchingAccounts: len(accounts), PlatformKinds: tc.kinds}
			if summary == nil || *summary != want {
				t.Errorf("summary = %+v, want %+v", summary, want)
			}
		})
	}
}

// The account list totals the devices the filters select, orders accounts by
// those totals, and returns each account once when followed one at a time.
func TestAdminDeviceAccountsTotalTheSelectedDevices(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminDevices = &fakeAdminDevices{rows: adminDeviceRows(time.Now())}
	h := newTestHandler(t, deps)

	// Each entry is "account devices/overrides".
	for query, want := range map[string][]string{
		"":                                   {"3 2/1", "2 2/1", "1 1/7"},
		"sort=-override_count":               {"1 1/7", "3 2/1", "2 2/1"},
		"sort=device_count":                  {"1 1/7", "3 2/1", "2 2/1"},
		"sort=username":                      {"2 2/1", "1 1/7", "3 2/1"},
		"platform_kind=tv":                   {"2 1/0", "1 1/7"},
		"inactive_for_days=30&sort=username": {"2 1/1", "3 1/0"},
	} {
		params, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		params.Set("limit", "1")
		var got []string
		for range 5 {
			rec := getAdminDevices(h, "/accounts", params)
			var page AdminDeviceAccountPage
			if err := json.Unmarshal(rec.Body.Bytes(), &page); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("GET /admin/devices/accounts?%s = %d, %v: %s", params.Encode(), rec.Code, err, rec.Body.String())
			}
			for _, account := range page.Items {
				got = append(got, fmt.Sprintf("%s %d/%d", account.UserID, account.DeviceCount, account.OverrideCount))
			}
			if !page.Page.HasMore {
				break
			}
			params.Set("cursor", page.Page.NextCursor)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("accounts for %q = %v, want %v", query, got, want)
		}
	}
}

// One account's devices come from that account alone, so opening a user in the
// admin page does not read every account's again.
func TestAdminDevicesOfOneAccountReadOnlyThatAccount(t *testing.T) {
	deps := fixtureDeps()
	devices := &fakeAdminDevices{rows: adminDeviceRows(time.Now())}
	deps.AdminDevices = devices
	h := newTestHandler(t, deps)

	for query, want := range map[string]int{"user_id=2": 2, "user_id=2&min_overrides=1": 1, "user_id=99": 0, "user_id=9999999999": 0} {
		params, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		rec := getAdminDevices(h, "", params)
		var page AdminDevicePage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); rec.Code != http.StatusOK || err != nil || len(page.Items) != want {
			t.Errorf("GET ?%s = %d with %d devices (%v), want 200 with %d", query, rec.Code, len(page.Items), err, want)
		}
	}
	if devices.calls != 0 {
		t.Errorf("read every account's devices %d times, want 0", devices.calls)
	}
}

// A cursor continues the list it came from, at any page size; with another
// filter or order it would skip or repeat devices, so it is refused.
func TestAdminDevicesCursorIsBoundToFilterAndOrder(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminDevices = &fakeAdminDevices{rows: adminDeviceRows(time.Now())}
	h := newTestHandler(t, deps)

	var page AdminDevicePage
	if err := json.Unmarshal(getAdminDevices(h, "", url.Values{"limit": {"1"}}).Body.Bytes(), &page); err != nil {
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
		if rec := getAdminDevices(h, "", changed); rec.Code != status {
			t.Errorf("GET ?%s with a cursor = %d, want %d: %s", query, rec.Code, status, rec.Body.String())
		}
	}
}

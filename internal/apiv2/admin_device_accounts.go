package apiv2

import (
	"cmp"
	"context"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type AdminDeviceAccountsInput struct {
	LimitParam
	Cursor  string `query:"cursor" maxLength:"8192"`
	Summary bool   `query:"summary" doc:"Include summary, which counts every device. A client that pages asks for it with the first page."`
}

// AdminDeviceAccount is one account with at least one device.
type AdminDeviceAccount struct {
	UserID        ID     `json:"user_id"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	DeviceCount   int    `json:"device_count" minimum:"1"`
	ProfileCount  int    `json:"profile_count" minimum:"0" doc:"Profiles on each device, added up across the account's devices"`
	OverrideCount int    `json:"override_count" minimum:"0" doc:"Saved per-device settings across the account's devices"`
	FlaggedCount  int    `json:"flagged_count" minimum:"0" doc:"The account's devices that summary.flagged_devices counts"`
}

// AdminDeviceAccountPage is one page of the account list.
type AdminDeviceAccountPage struct {
	Collection[AdminDeviceAccount]
	Summary *AdminDevicesSummary `json:"summary,omitempty" doc:"Present when the request set summary"`
}
type AdminDeviceAccountsOutput struct{ Body AdminDeviceAccountPage }

// AdminDevicesSummary counts every device of every account, whatever the page.
type AdminDevicesSummary struct {
	Accounts       int                        `json:"accounts" minimum:"0" doc:"Accounts with a device"`
	Devices        int                        `json:"devices" minimum:"0"`
	Profiles       int                        `json:"profiles" minimum:"0" doc:"Profiles on each device, added up"`
	FlaggedDevices int                        `json:"flagged_devices" minimum:"0" doc:"Devices with overrides and no activity for more than 30 days, with 6 or more overrides, or with 4 or more that are at least twice their family's median"`
	HDRCapable     int                        `json:"hdr_capable" minimum:"0" doc:"Devices whose platform or name suggests a TV"`
	OverrideCounts []AdminDeviceOverrideCount `json:"override_counts" doc:"How many devices have each number of overrides, most overrides first"`
	PlatformKinds  []AdminDevicePlatformKind  `json:"platform_kinds" doc:"Device families that have a device"`
	Activity       AdminDeviceActivity        `json:"activity" doc:"Devices by the age of last_updated"`
}
type AdminDeviceOverrideCount struct {
	Overrides int `json:"overrides" minimum:"0"`
	Devices   int `json:"devices" minimum:"1"`
}
type AdminDevicePlatformKind struct {
	Kind            string `json:"kind" enum:"tv,mobile,tablet,desktop,unknown" doc:"Device family, from device_platform; unknown when it names none"`
	Devices         int    `json:"devices" minimum:"1"`
	MedianOverrides int    `json:"median_overrides" minimum:"0" doc:"Upper median of the family's override counts"`
}
type AdminDeviceActivity struct {
	Day     int `json:"day" minimum:"0" doc:"Less than a day"`
	Week    int `json:"week" minimum:"0" doc:"A day or more, less than 7 days"`
	Month   int `json:"month" minimum:"0" doc:"From 7 to 30 days"`
	Older   int `json:"older" minimum:"0" doc:"More than 30 days"`
	Unknown int `json:"unknown" minimum:"0" doc:"No known activity"`
}

var devicePlatformTVWord = regexp.MustCompile(`\btv\b`)

// devicePlatformKind groups the free-form platform a client registered. The web
// app's classifyPlatform (web/src/components/admin/deviceOverrides.tsx) must
// give the same answer: it filters by family what this counts.
func devicePlatformKind(platform string) string {
	p := strings.ToLower(platform)
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(p, part) })
	}
	switch {
	case has("tvos", "apple tv", "androidtv", "android tv", "roku", "firetv", "fire tv", "webos", "tizen"),
		devicePlatformTVWord.MatchString(p):
		return "tv"
	case has("ipad", "tablet"):
		return "tablet"
	case has("ios", "iphone", "android", "mobile", "phone"):
		return "mobile"
	case has("mac", "win", "linux", "desktop", "chrome", "safari", "firefox", "edge", "web", "browser"):
		return "desktop"
	default:
		return "unknown"
	}
}

const (
	deviceDay   = 24 * time.Hour
	deviceMonth = 30 * deviceDay
)

func (a *AdminDeviceActivity) add(at NullableInstant, now time.Time) {
	if !at.Valid {
		a.Unknown++
		return
	}
	switch age := now.Sub(at.Time.Time); {
	case age < deviceDay:
		a.Day++
	case age < 7*deviceDay:
		a.Week++
	case age <= deviceMonth:
		a.Month++
	default:
		a.Older++
	}
}

// deviceFlagged is the rule the web's detectAnomalies applies to a device it
// has loaded, so a user's flagged devices add up to this count.
func deviceFlagged(overrides, familyMedian int, at NullableInstant, now time.Time) bool {
	return overrides >= 6 ||
		familyMedian > 0 && overrides >= 4 && overrides >= 2*familyMedian ||
		overrides > 0 && at.Valid && now.Sub(at.Time.Time) > deviceMonth
}

// summarizeAdminDevices totals the devices of each account and of all of them.
func summarizeAdminDevices(rows []handlers.AdminDeviceSummaryView, now time.Time) ([]AdminDeviceAccount, AdminDevicesSummary) {
	summary := AdminDevicesSummary{Devices: len(rows), OverrideCounts: []AdminDeviceOverrideCount{}, PlatformKinds: []AdminDevicePlatformKind{}}
	overrides := map[int]int{}
	families := map[string][]int{}
	for _, row := range rows {
		overrides[row.OverrideCount]++
		kind := devicePlatformKind(row.DevicePlatform)
		families[kind] = append(families[kind], row.OverrideCount)
	}
	for _, count := range slices.Backward(slices.Sorted(maps.Keys(overrides))) {
		summary.OverrideCounts = append(summary.OverrideCounts, AdminDeviceOverrideCount{Overrides: count, Devices: overrides[count]})
	}
	medians := map[string]int{}
	for _, kind := range slices.Sorted(maps.Keys(families)) {
		counts := families[kind]
		slices.Sort(counts)
		medians[kind] = counts[len(counts)/2]
		summary.PlatformKinds = append(summary.PlatformKinds, AdminDevicePlatformKind{Kind: kind, Devices: len(counts), MedianOverrides: medians[kind]})
	}

	accounts := map[int]*AdminDeviceAccount{}
	for _, row := range rows {
		account := accounts[row.UserID]
		if account == nil {
			account = &AdminDeviceAccount{UserID: IDFromInt(int64(row.UserID)), Username: row.Username, Email: row.Email}
			accounts[row.UserID] = account
		}
		account.DeviceCount++
		account.ProfileCount += len(row.Profiles)
		account.OverrideCount += row.OverrideCount
		summary.Profiles += len(row.Profiles)
		at := deviceMetadataInstant(row.LastUpdated)
		summary.Activity.add(at, now)
		if deviceFlagged(row.OverrideCount, medians[devicePlatformKind(row.DevicePlatform)], at, now) {
			account.FlaggedCount++
			summary.FlaggedDevices++
		}
		if hint := strings.ToLower(row.DevicePlatform + " " + row.DeviceName); strings.Contains(hint, "tv") || strings.Contains(hint, "shield") {
			summary.HDRCapable++
		}
	}
	summary.Accounts = len(accounts)
	list := make([]AdminDeviceAccount, 0, len(accounts))
	for _, account := range accounts {
		list = append(list, *account)
	}
	return list, summary
}

type adminDeviceAccountPosition struct{ Name, User string }

func deviceAccountPosition(a AdminDeviceAccount) adminDeviceAccountPosition {
	return adminDeviceAccountPosition{Name: strings.ToLower(cmp.Or(a.Username, a.Email)), User: string(a.UserID)}
}

func compareDeviceAccounts(a, b adminDeviceAccountPosition) int {
	return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.User, b.User))
}

func registerAdminDeviceAccounts(reg *Registry, cursors *Cursors, op Operation) {
	Register(reg, op, func(ctx context.Context, in *AdminDeviceAccountsInput) (*AdminDeviceAccountsOutput, error) {
		if reg.deps.AdminDevices == nil || !reg.deps.AdminDevices.AdminDevicesAvailable() {
			return nil, unavailable("administrator devices")
		}
		scope := CursorScope{OperationID: "listAdminDeviceAccounts", Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx), Sort: "username", Tiebreaker: "user_id"}
		var after adminDeviceAccountPosition
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminDevices.ReadAdminDevices(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		accounts, summary := summarizeAdminDevices(rows, time.Now())
		if in.Cursor != "" {
			accounts = slices.DeleteFunc(accounts, func(a AdminDeviceAccount) bool {
				return compareDeviceAccounts(deviceAccountPosition(a), after) <= 0
			})
		}
		slices.SortFunc(accounts, func(a, b AdminDeviceAccount) int {
			return compareDeviceAccounts(deviceAccountPosition(a), deviceAccountPosition(b))
		})
		next := ""
		if len(accounts) > in.Limit {
			accounts = accounts[:in.Limit]
			if next, err = cursors.Encode(scope, deviceAccountPosition(accounts[in.Limit-1])); err != nil {
				return nil, serviceProblem(err)
			}
		}
		out := &AdminDeviceAccountsOutput{Body: AdminDeviceAccountPage{Collection: Paginated(accounts, next)}}
		if in.Summary {
			out.Body.Summary = &summary
		}
		return out, nil
	})
}

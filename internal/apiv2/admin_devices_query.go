package apiv2

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// Device families an administrator filters by.
const (
	deviceKindTV      = "tv"
	deviceKindMobile  = "mobile"
	deviceKindTablet  = "tablet"
	deviceKindDesktop = "desktop"
	deviceKindUnknown = "unknown"
)

var devicePlatformTVWord = regexp.MustCompile(`\btv\b`)

// devicePlatformKind groups the free-form platform a client registered. The web
// app's classifyPlatform (web/src/components/admin/deviceOverrides.tsx) gives
// the same answer for the views that have only the raw platform.
func devicePlatformKind(platform string) string {
	p := strings.ToLower(platform)
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(p, part) })
	}
	switch {
	case has("tvos", "apple tv", "androidtv", "android tv", "roku", "firetv", "fire tv", "webos", "tizen"),
		devicePlatformTVWord.MatchString(p):
		return deviceKindTV
	case has("ipad", "tablet"):
		return deviceKindTablet
	case has("ios", "iphone", "android", "mobile", "phone"):
		return deviceKindMobile
	case has("mac", "win", "linux", "desktop", "chrome", "safari", "firefox", "edge", "web", "browser"):
		return deviceKindDesktop
	default:
		return deviceKindUnknown
	}
}

// adminDevicePosition is a device's place in every order the list offers, and
// the keyset a cursor carries.
type adminDevicePosition struct {
	Updated                int64 // last activity in Unix milliseconds; the minimum when unknown
	Overrides              int
	Username, Name, Device string
	User                   int
}

func devicePosition(v handlers.AdminDeviceSummaryView) adminDevicePosition {
	return adminDevicePosition{
		Updated: activityMillis(deviceMetadataInstant(v.LastUpdated)), Overrides: v.OverrideCount,
		Username: strings.ToLower(v.Username), Name: strings.ToLower(v.DeviceName), Device: v.DeviceID, User: v.UserID,
	}
}

func activityMillis(at NullableInstant) int64 {
	if !at.Valid {
		return math.MinInt64
	}
	return at.Time.UnixMilli()
}

// compareDevicePosition orders two devices for one of AdminDevicesInput's sort
// values. Ties fall back to the default order, which ends in the device and
// account IDs, so no two devices compare equal.
func compareDevicePosition(sort string, a, b adminDevicePosition) int {
	field, descending := strings.CutPrefix(sort, "-")
	var order int
	switch field {
	case "username":
		order = cmp.Compare(a.Username, b.Username)
	case "device_name":
		order = cmp.Compare(a.Name, b.Name)
	case "override_count":
		order = cmp.Compare(a.Overrides, b.Overrides)
	default:
		order = cmp.Compare(a.Updated, b.Updated)
	}
	if descending {
		order = -order
	}
	return cmp.Or(order, cmp.Compare(b.Updated, a.Updated), cmp.Compare(a.Username, b.Username),
		cmp.Compare(a.Name, b.Name), cmp.Compare(a.Device, b.Device), cmp.Compare(a.User, b.User))
}

// deviceMatchesSearch reports whether every word of the search is part of the
// device's name, ID, platform or app version, its account, or one of its
// profiles. The version reads as the admin pages show it: "1.3.0 (31)".
func deviceMatchesSearch(v handlers.AdminDeviceSummaryView, words []string) bool {
	if len(words) == 0 {
		return true
	}
	fields := []string{v.DeviceName, v.DeviceID, v.DevicePlatform, v.Username, v.Email}
	if v.ClientVersion != "" {
		fields = append(fields, fmt.Sprintf("%s (%s)", v.ClientVersion, v.ClientBuild))
	}
	for _, profile := range v.Profiles {
		fields = append(fields, profile.ProfileName, profile.ProfileID)
	}
	text := strings.ToLower(strings.Join(fields, "\n"))
	return !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(text, word) })
}

type listedAdminDevice struct {
	view handlers.AdminDeviceSummaryView
	kind string
	pos  adminDevicePosition
}

// selectAdminDevices applies the filters to every device and counts the result.
// It reads no cursor: the summary describes the whole list, not the page.
func selectAdminDevices(rows []handlers.AdminDeviceSummaryView, f AdminDeviceFilters, now time.Time) ([]listedAdminDevice, AdminDevicesSummary) {
	words := strings.Fields(strings.ToLower(f.Query))
	activeSince := now.AddDate(0, 0, -f.ActiveWithinDays).UnixMilli()
	inactiveSince := now.AddDate(0, 0, -f.InactiveForDays).UnixMilli()

	summary := AdminDevicesSummary{Devices: len(rows)}
	accounts := make(map[int]struct{})
	matchingAccounts := make(map[int]struct{})
	selected := make([]listedAdminDevice, 0, len(rows))
	for _, row := range rows {
		accounts[row.UserID] = struct{}{}
		device := listedAdminDevice{view: row, kind: devicePlatformKind(row.DevicePlatform), pos: devicePosition(row)}
		if f.UserID != "" && f.UserID != strconv.Itoa(row.UserID) ||
			row.OverrideCount < f.MinOverrides ||
			f.ActiveWithinDays > 0 && device.pos.Updated < activeSince ||
			f.InactiveForDays > 0 && device.pos.Updated >= inactiveSince ||
			!deviceMatchesSearch(row, words) {
			continue
		}
		summary.PlatformKinds.add(device.kind)
		if len(f.PlatformKinds) == 0 || slices.Contains(f.PlatformKinds, device.kind) {
			selected = append(selected, device)
			matchingAccounts[row.UserID] = struct{}{}
		}
	}
	summary.Accounts = len(accounts)
	summary.Matching = len(selected)
	summary.MatchingAccounts = len(matchingAccounts)
	return selected, summary
}

// groupDevicesByAccount totals the devices of each account.
func groupDevicesByAccount(devices []listedAdminDevice) []AdminDeviceAccount {
	accounts := make([]AdminDeviceAccount, 0)
	index := make(map[int]int)
	for _, device := range devices {
		i, ok := index[device.view.UserID]
		if !ok {
			i = len(accounts)
			index[device.view.UserID] = i
			accounts = append(accounts, AdminDeviceAccount{UserID: IDFromInt(int64(device.view.UserID)), Username: device.view.Username, Email: device.view.Email})
		}
		account := &accounts[i]
		account.DeviceCount++
		account.OverrideCount += device.view.OverrideCount
		account.PlatformKinds.add(device.kind)
		if at := deviceMetadataInstant(device.view.LastUpdated); at.Valid && (!account.LastUpdated.Valid || at.Time.After(account.LastUpdated.Time.Time)) {
			account.LastUpdated = at
		}
	}
	return accounts
}

// adminDeviceAccountPosition is an account's place in every order the account
// list offers, and the keyset a cursor carries.
type adminDeviceAccountPosition struct {
	Updated            int64 // as in adminDevicePosition
	Devices, Overrides int
	Username           string
	User               string
}

func deviceAccountPosition(a AdminDeviceAccount) adminDeviceAccountPosition {
	return adminDeviceAccountPosition{
		Updated: activityMillis(a.LastUpdated), Devices: a.DeviceCount, Overrides: a.OverrideCount,
		Username: strings.ToLower(a.Username), User: string(a.UserID),
	}
}

// compareDeviceAccountPosition orders two accounts for one of
// AdminDeviceAccountsInput's sort values. Ties fall back to the default order,
// which ends in the account ID.
func compareDeviceAccountPosition(sort string, a, b adminDeviceAccountPosition) int {
	field, descending := strings.CutPrefix(sort, "-")
	var order int
	switch field {
	case "username":
		order = cmp.Compare(a.Username, b.Username)
	case "device_count":
		order = cmp.Compare(a.Devices, b.Devices)
	case "override_count":
		order = cmp.Compare(a.Overrides, b.Overrides)
	default:
		order = cmp.Compare(a.Updated, b.Updated)
	}
	if descending {
		order = -order
	}
	return cmp.Or(order, cmp.Compare(b.Updated, a.Updated), cmp.Compare(a.Username, b.Username), cmp.Compare(a.User, b.User))
}

// pageOf sorts rows and returns the page that starts after a position, or at
// the first row without one. last is the page's last position when more rows
// follow it.
func pageOf[T, P any](rows []T, after *P, limit int, position func(T) P, compare func(a, b P) int) (page []T, last *P) {
	slices.SortFunc(rows, func(a, b T) int { return compare(position(a), position(b)) })
	if after != nil {
		start, found := slices.BinarySearchFunc(rows, *after, func(row T, target P) int { return compare(position(row), target) })
		if found {
			start++
		}
		rows = rows[start:]
	}
	if len(rows) > limit {
		rows = rows[:limit]
		end := position(rows[limit-1])
		last = &end
	}
	return rows, last
}

func (c *AdminDevicePlatformKinds) add(kind string) {
	switch kind {
	case deviceKindTV:
		c.TV++
	case deviceKindMobile:
		c.Mobile++
	case deviceKindTablet:
		c.Tablet++
	case deviceKindDesktop:
		c.Desktop++
	default:
		c.Unknown++
	}
}

// cursorFilter is what a cursor is bound to besides its order.
func (f AdminDeviceFilters) cursorFilter() string {
	kinds := slices.Clone(f.PlatformKinds)
	slices.Sort(kinds)
	return fmt.Sprintf("%q %q %d %d %d %q", strings.Fields(strings.ToLower(f.Query)), slices.Compact(kinds), f.ActiveWithinDays, f.InactiveForDays, f.MinOverrides, f.UserID)
}

package apiv2

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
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
	updated := int64(math.MinInt64)
	if at := deviceMetadataInstant(v.LastUpdated); at.Valid {
		updated = at.Time.UnixMilli()
	}
	return adminDevicePosition{
		Updated: updated, Overrides: v.OverrideCount,
		Username: strings.ToLower(v.Username), Name: strings.ToLower(v.DeviceName), Device: v.DeviceID, User: v.UserID,
	}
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

// selectAdminDevices applies the request's filters and order to every device
// and summarizes the result. It reads no cursor: the summary describes the whole
// list, not the page.
func selectAdminDevices(rows []handlers.AdminDeviceSummaryView, in *AdminDevicesInput, now time.Time) ([]listedAdminDevice, AdminDevicesSummary) {
	words := strings.Fields(strings.ToLower(in.Query))
	activeSince := now.AddDate(0, 0, -in.ActiveWithinDays).UnixMilli()
	inactiveSince := now.AddDate(0, 0, -in.InactiveForDays).UnixMilli()

	summary := AdminDevicesSummary{Devices: len(rows)}
	accounts := make(map[int]struct{})
	selected := make([]listedAdminDevice, 0, len(rows))
	for _, row := range rows {
		accounts[row.UserID] = struct{}{}
		device := listedAdminDevice{view: row, kind: devicePlatformKind(row.DevicePlatform), pos: devicePosition(row)}
		if row.OverrideCount < in.MinOverrides ||
			in.ActiveWithinDays > 0 && device.pos.Updated < activeSince ||
			in.InactiveForDays > 0 && device.pos.Updated >= inactiveSince ||
			!deviceMatchesSearch(row, words) {
			continue
		}
		summary.PlatformKinds.add(device.kind)
		if len(in.PlatformKinds) == 0 || slices.Contains(in.PlatformKinds, device.kind) {
			selected = append(selected, device)
		}
	}
	summary.Accounts = len(accounts)
	summary.Matching = len(selected)
	slices.SortFunc(selected, func(a, b listedAdminDevice) int { return compareDevicePosition(in.Sort, a.pos, b.pos) })
	return selected, summary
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

// cursorFilter is the part of the request a cursor is bound to besides its
// order. Limit and Summary are left out: they change the page, not the list.
func (in *AdminDevicesInput) cursorFilter() string {
	kinds := slices.Clone(in.PlatformKinds)
	slices.Sort(kinds)
	return fmt.Sprintf("%q %q %d %d %d", strings.Fields(strings.ToLower(in.Query)), slices.Compact(kinds), in.ActiveWithinDays, in.InactiveForDays, in.MinOverrides)
}

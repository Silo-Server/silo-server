package apiv2

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
)

type AdminDeviceService interface {
	AdminDevicesAvailable() bool
	ReadAdminDevices(context.Context) ([]handlers.AdminDeviceSummaryView, error)
	ReadAdminUserDevices(context.Context, int) ([]handlers.AdminUserDeviceView, error)
	ReadAdminDevice(context.Context, string, string) (*handlers.AdminDeviceDetailView, error)
}
type AdminDeviceProfile struct {
	ProfileID     ID              `json:"profile_id"`
	ProfileName   string          `json:"profile_name"`
	OverrideCount int             `json:"override_count"`
	LastUpdated   NullableInstant `json:"last_updated"`
}
type AdminDeviceMetadata struct {
	UserID         ID                   `json:"user_id"`
	Username       string               `json:"username"`
	Email          string               `json:"email"`
	DeviceID       string               `json:"device_id"`
	DeviceName     string               `json:"device_name"`
	DevicePlatform string               `json:"device_platform"`
	PlatformKind   string               `json:"platform_kind,omitempty" enum:"tv,mobile,tablet,desktop,unknown" doc:"Device family, from device_platform; unknown when it names none. Absent from a server without filters in the device capabilities."`
	ClientVersion  string               `json:"client_version,omitempty" doc:"App version the device last reported; absent when it reported none"`
	ClientBuild    string               `json:"client_build,omitempty" doc:"Build of that version the device last reported, an opaque identifier; absent when unknown"`
	OverrideCount  int                  `json:"override_count"`
	ProfileCount   int                  `json:"profile_count"`
	Profiles       []AdminDeviceProfile `json:"profiles"`
	LastUpdated    NullableInstant      `json:"last_updated"`
}
type AdminLegacyDeviceSetting struct {
	UserID         ID              `json:"user_id"`
	ProfileID      ID              `json:"profile_id"`
	ProfileName    string          `json:"profile_name,omitempty"`
	DeviceID       string          `json:"device_id"`
	DeviceName     string          `json:"device_name"`
	DevicePlatform string          `json:"device_platform"`
	Key            string          `json:"key"`
	Value          string          `json:"value"`
	UpdatedAt      NullableInstant `json:"updated_at"`
}
type AdminDeviceDetail struct {
	Connections []AdminDeviceConnection `json:"connections,omitempty"`
	AdminDeviceMetadata
	Settings []AdminLegacyDeviceSetting `json:"settings" doc:"Legacy compatibility rows only. Read canonical overrides through the administrator settings-values operations."`
}

// AdminDeviceFilters selects devices. The device list and the account list take
// the same filters, and both apply them to every device.
type AdminDeviceFilters struct {
	Query            string   `query:"q" maxLength:"200" doc:"Words that must each appear, in any case, in the device's name, ID, platform or app version, its account's username or email, or a profile's name or ID" example:"living room"`
	PlatformKinds    []string `query:"platform_kind,explode" enum:"tv,mobile,tablet,desktop,unknown" maxItems:"5" doc:"Only devices of these families, one platform_kind parameter per family" example:"[\"tv\"]"`
	ActiveWithinDays int      `query:"active_within_days" minimum:"0" maximum:"3650" doc:"Only devices whose last_updated is within this many days; 0 for any"`
	InactiveForDays  int      `query:"inactive_for_days" minimum:"0" maximum:"3650" doc:"Only devices whose last_updated is older than this many days, or unknown; 0 for any"`
	MinOverrides     int      `query:"min_overrides" minimum:"0" maximum:"1000" doc:"Only devices with at least this many overrides"`
	UserID           string   `query:"user_id" pattern:"^([1-9][0-9]*)?$" maxLength:"10" doc:"Only this account's devices. Without summary the server reads that account alone."`
}
type AdminDevicesInput struct {
	LimitParam
	AdminDeviceFilters
	Cursor  string `query:"cursor" maxLength:"8192"`
	Sort    string `query:"sort" default:"-last_updated" enum:"last_updated,-last_updated,username,-username,device_name,-device_name,override_count,-override_count" doc:"One field, descending with a leading '-'. Names order without regard to case; a device with an unknown last_updated counts as the oldest. Ties order by most recent activity."`
	Summary bool   `query:"summary" doc:"Include summary, which counts the whole list. A client that pages asks for it with the first page."`
}
type AdminDeviceAccountsInput struct {
	LimitParam
	AdminDeviceFilters
	Cursor  string `query:"cursor" maxLength:"8192"`
	Sort    string `query:"sort" default:"-last_updated" enum:"last_updated,-last_updated,username,-username,device_count,-device_count,override_count,-override_count" doc:"One field, descending with a leading '-'. Usernames order without regard to case; an account with an unknown last_updated counts as the oldest. Ties order by most recent activity."`
	Summary bool   `query:"summary" doc:"Include summary, which counts the whole list. A client that pages asks for it with the first page."`
}
type AdminDeviceInput struct {
	UserID   ID     `path:"user_id"`
	DeviceID string `path:"device_id" minLength:"1" maxLength:"256"`
}

// AdminDevicePage is one page of the device list.
type AdminDevicePage struct {
	Collection[AdminDeviceMetadata]
	Summary *AdminDevicesSummary `json:"summary,omitempty" doc:"Present when the request set summary"`
}

// AdminDevicesSummary counts the whole device list, whatever the page.
type AdminDevicesSummary struct {
	Devices          int                      `json:"devices" minimum:"0" doc:"Every device, whatever the filters"`
	Accounts         int                      `json:"accounts" minimum:"0" doc:"Accounts with a device, whatever the filters"`
	Matching         int                      `json:"matching" minimum:"0" doc:"Devices the request's filters select"`
	MatchingAccounts int                      `json:"matching_accounts" minimum:"0" doc:"Accounts with a device the request's filters select"`
	PlatformKinds    AdminDevicePlatformKinds `json:"platform_kinds" doc:"Devices of each family that every filter except platform_kind selects"`
}

// AdminDevicePlatformKinds counts devices by family.
type AdminDevicePlatformKinds struct {
	TV      int `json:"tv" minimum:"0"`
	Mobile  int `json:"mobile" minimum:"0"`
	Tablet  int `json:"tablet" minimum:"0"`
	Desktop int `json:"desktop" minimum:"0"`
	Unknown int `json:"unknown" minimum:"0"`
}
type AdminDevicesOutput struct {
	Body AdminDevicePage
}

// AdminDeviceAccount is one account with the devices the filters select.
type AdminDeviceAccount struct {
	UserID        ID                       `json:"user_id"`
	Username      string                   `json:"username"`
	Email         string                   `json:"email"`
	DeviceCount   int                      `json:"device_count" minimum:"1" doc:"Its devices the filters select"`
	OverrideCount int                      `json:"override_count" minimum:"0" doc:"Overrides on those devices"`
	PlatformKinds AdminDevicePlatformKinds `json:"platform_kinds" doc:"Those devices by family"`
	LastUpdated   NullableInstant          `json:"last_updated" doc:"The most recent last_updated of those devices"`
}

// AdminDeviceAccountPage is one page of the account list.
type AdminDeviceAccountPage struct {
	Collection[AdminDeviceAccount]
	Summary *AdminDevicesSummary `json:"summary,omitempty" doc:"Present when the request set summary"`
}
type AdminDeviceAccountsOutput struct {
	Body AdminDeviceAccountPage
}
type AdminDeviceOutput struct{ Body AdminDeviceDetail }
type AdminDeviceCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminDeviceCapabilitiesOutputBody
}

type AdminDeviceCapabilitiesOutputBody struct {
	Capability
	Available     bool `json:"available"`
	ClientVersion bool `json:"client_version,omitempty" doc:"Devices here and in listAdminUserDevices carry client_version and client_build"`
	Filters       bool `json:"filters,omitempty" doc:"The device list accepts q, platform_kind, active_within_days, inactive_for_days, min_overrides, user_id, sort and summary, and listAdminDeviceAccounts lists the same devices by account"`
}

// postgresTimestampLayouts covers what `timestamptz::text` and `timestamp::text`
// render. Stores normalize device timestamps to RFC 3339 before they reach the
// API; these layouts only keep an older raw value readable instead of dropping
// it on the floor.
var postgresTimestampLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05.999999999",
}

func deviceMetadataInstant(raw string) NullableInstant {
	if at := instantOfRFC3339(&raw); at != nil {
		return NullableInstant{Valid: true, Time: *at}
	}
	for _, layout := range postgresTimestampLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return NullableInstant{Valid: true, Time: NewInstant(t.UTC())}
		}
	}
	return NullableInstant{}
}
func adminDeviceMetadataOf(v handlers.AdminDeviceSummaryView) AdminDeviceMetadata {
	out := AdminDeviceMetadata{UserID: IDFromInt(int64(v.UserID)), Username: v.Username, Email: v.Email, DeviceID: v.DeviceID, DeviceName: v.DeviceName, DevicePlatform: v.DevicePlatform, PlatformKind: devicePlatformKind(v.DevicePlatform), ClientVersion: v.ClientVersion, ClientBuild: v.ClientBuild, OverrideCount: v.OverrideCount, ProfileCount: v.ProfileCount, LastUpdated: deviceMetadataInstant(v.LastUpdated), Profiles: make([]AdminDeviceProfile, 0, len(v.Profiles))}
	for _, p := range v.Profiles {
		out.Profiles = append(out.Profiles, AdminDeviceProfile{ProfileID: ID(p.ProfileID), ProfileName: p.ProfileName, OverrideCount: p.OverrideCount, LastUpdated: deviceMetadataInstant(p.LastUpdated)})
	}
	return out
}

func registerAdminDevices(reg *Registry) {
	registerAdminConnectionReset(reg)
	cursors := NewCursors(reg.deps.CursorSecret)
	op := func(path, id string) Operation {
		return Operation{Operation: humaOp("GET", Prefix+"/admin/devices"+path, id, "admin", "Read device registration and settings metadata across account stores."), Class: ClassActingAdmin, ServiceBacked: true}
	}
	Register(reg, op("/capabilities", "getAdminDeviceCapabilities"), func(_ context.Context, _ *CapabilityInput) (*AdminDeviceCapabilitiesOutput, error) {
		out := new(AdminDeviceCapabilitiesOutput)
		out.Body.Available = reg.deps.AdminDevices != nil && reg.deps.AdminDevices.AdminDevicesAvailable()
		out.Body.ClientVersion = out.Body.Available
		out.Body.Filters = true
		return out, nil
	})
	Register(reg, op("", "listAdminDevices"), func(ctx context.Context, in *AdminDevicesInput) (*AdminDevicesOutput, error) {
		if reg.deps.AdminDevices == nil || !reg.deps.AdminDevices.AdminDevicesAvailable() {
			return nil, unavailable("administrator devices")
		}
		scope := deviceCursorScope(ctx, "listAdminDevices", in.AdminDeviceFilters, in.Sort, "last_updated-desc,username,device_name,device_id,user_id")
		var after *adminDevicePosition
		if in.Cursor != "" {
			after = new(adminDevicePosition)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		rows, err := readDevicesFor(ctx, reg.deps.AdminDevices, in)
		if err != nil {
			return nil, serviceProblem(err)
		}
		selected, summary := selectAdminDevices(rows, in.AdminDeviceFilters, time.Now())
		devices, last := pageOf(selected, after, in.Limit, func(d listedAdminDevice) adminDevicePosition { return d.pos },
			func(a, b adminDevicePosition) int { return compareDevicePosition(in.Sort, a, b) })
		next := ""
		if last != nil {
			if next, err = cursors.Encode(scope, *last); err != nil {
				return nil, serviceProblem(err)
			}
		}
		items := make([]AdminDeviceMetadata, 0, len(devices))
		for _, device := range devices {
			items = append(items, adminDeviceMetadataOf(device.view))
		}
		out := &AdminDevicesOutput{Body: AdminDevicePage{Collection: Paginated(items, next)}}
		if in.Summary {
			out.Body.Summary = &summary
		}
		return out, nil
	})
	Register(reg, op("/accounts", "listAdminDeviceAccounts"), func(ctx context.Context, in *AdminDeviceAccountsInput) (*AdminDeviceAccountsOutput, error) {
		if reg.deps.AdminDevices == nil || !reg.deps.AdminDevices.AdminDevicesAvailable() {
			return nil, unavailable("administrator devices")
		}
		scope := deviceCursorScope(ctx, "listAdminDeviceAccounts", in.AdminDeviceFilters, in.Sort, "last_updated-desc,username,user_id")
		var after *adminDeviceAccountPosition
		if in.Cursor != "" {
			after = new(adminDeviceAccountPosition)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminDevices.ReadAdminDevices(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		selected, summary := selectAdminDevices(rows, in.AdminDeviceFilters, time.Now())
		accounts, last := pageOf(groupDevicesByAccount(selected), after, in.Limit, deviceAccountPosition,
			func(a, b adminDeviceAccountPosition) int { return compareDeviceAccountPosition(in.Sort, a, b) })
		next := ""
		if last != nil {
			if next, err = cursors.Encode(scope, *last); err != nil {
				return nil, serviceProblem(err)
			}
		}
		out := &AdminDeviceAccountsOutput{Body: AdminDeviceAccountPage{Collection: Paginated(accounts, next)}}
		if in.Summary {
			out.Body.Summary = &summary
		}
		return out, nil
	})
	Register(reg, op("/{user_id}/{device_id}", "getAdminDevice"), func(ctx context.Context, in *AdminDeviceInput) (*AdminDeviceOutput, error) {
		if reg.deps.AdminDevices == nil || !reg.deps.AdminDevices.AdminDevicesAvailable() {
			return nil, unavailable("administrator devices")
		}
		if _, p := in.UserID.positive("path.user_id"); p != nil {
			return nil, p
		}
		v, err := reg.deps.AdminDevices.ReadAdminDevice(ctx, string(in.UserID), in.DeviceID)
		if err != nil {
			return nil, serviceProblem(err)
		}
		if v == nil {
			return nil, NewProblem(TypeNotFound, "Device not found")
		}
		out := AdminDeviceDetail{AdminDeviceMetadata: adminDeviceMetadataOf(handlers.AdminDeviceSummaryView{UserID: v.UserID, Username: v.Username, Email: v.Email, DeviceID: v.DeviceID, DeviceName: v.DeviceName, DevicePlatform: v.DevicePlatform, ClientVersion: v.ClientVersion, ClientBuild: v.ClientBuild, OverrideCount: v.OverrideCount, ProfileCount: v.ProfileCount, Profiles: v.Profiles, LastUpdated: v.LastUpdated}), Settings: make([]AdminLegacyDeviceSetting, 0, len(v.Settings))}
		for _, s := range v.Settings {
			out.Settings = append(out.Settings, AdminLegacyDeviceSetting{UserID: IDFromInt(int64(s.UserID)), ProfileID: ID(s.ProfileID), ProfileName: s.ProfileName, DeviceID: s.DeviceID, DeviceName: s.DeviceName, DevicePlatform: s.DevicePlatform, Key: s.Key, Value: s.Value, UpdatedAt: deviceMetadataInstant(s.UpdatedAt)})
		}
		if service, ok := reg.deps.Playback.(adminPlaybackConnectionService); ok {
			connections, err := service.AdminPlaybackConnections(ctx, v.UserID, in.DeviceID)
			if err != nil {
				return nil, serviceProblem(err)
			}
			for _, c := range connections {
				item := AdminDeviceConnection{ID: c.ID, Connection: c.Connection, Probe: NullableObject[PlaybackProbe]{playbackProbeOf(c.Probe)}, PlaybackSample: NullableObject[PlaybackSample]{playbackSampleOf(c.PlaybackSample)}, LearnedLimit: NullableObject[PlaybackLearnedLimit]{playbackLimitOf(c.LearnedLimit)}}
				if c.PlanSummary != nil {
					item.PlanSummary.Value = &PlaybackPlanSummary{PlanID: c.PlanSummary.PlanID, ReportedAt: NewInstant(c.PlanSummary.ReportedAt), Diagnostics: c.PlanSummary.Diagnostics}
				}
				out.Connections = append(out.Connections, item)
			}
		}
		return &AdminDeviceOutput{Body: out}, nil
	})
}

// readDevicesFor reads the devices a request can list: one account's when it
// names one, unless it also wants the summary, which counts every account.
func readDevicesFor(ctx context.Context, service AdminDeviceService, in *AdminDevicesInput) ([]handlers.AdminDeviceSummaryView, error) {
	if in.UserID == "" || in.Summary {
		return service.ReadAdminDevices(ctx)
	}
	userID, err := strconv.ParseInt(in.UserID, 10, 64)
	if err != nil {
		return nil, err
	}
	if userID > math.MaxInt32 { // Larger than any account ID.
		return nil, nil
	}
	views, err := service.ReadAdminUserDevices(ctx, int(userID))
	if errors.Is(err, auth.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows := make([]handlers.AdminDeviceSummaryView, len(views))
	for i, view := range views {
		rows[i] = view.AdminDeviceSummaryView
	}
	return rows, nil
}

func deviceCursorScope(ctx context.Context, operation string, filters AdminDeviceFilters, sort, tiebreaker string) CursorScope {
	return CursorScope{OperationID: operation, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx), Filter: filters.cursorFilter(), Sort: sort, Tiebreaker: tiebreaker}
}

func (c AdminDeviceCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}

type adminPlaybackConnectionService interface {
	AdminPlaybackConnections(context.Context, int, string) ([]connectionstore.AdminConnection, error)
	ClearAdminPlaybackLimit(context.Context, int, string, string) error
}
type AdminConnectionResetInput struct {
	AdminDeviceInput
	ConnectionID string `path:"connection_id" minLength:"1" maxLength:"256"`
}

func registerAdminConnectionReset(reg *Registry) {
	Register(reg, Operation{Operation: humaOp(http.MethodDelete, Prefix+"/admin/devices/{user_id}/{device_id}/connections/{connection_id}/learned-limit", "resetAdminDeviceLearnedLimit", "admin", "Clear a device connection's learned limit, preserving measurements."), Class: ClassActingAdmin, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}, func(ctx context.Context, in *AdminConnectionResetInput) (*PlaybackConnectionResetOutput, error) {
		service, ok := reg.deps.Playback.(adminPlaybackConnectionService)
		if !ok {
			return nil, unavailable("connection observations")
		}
		user, p := in.UserID.positive("path.user_id")
		if p != nil {
			return nil, p
		}
		if err := service.ClearAdminPlaybackLimit(ctx, user, in.DeviceID, in.ConnectionID); err != nil {
			return nil, serviceProblem(err)
		}
		return &PlaybackConnectionResetOutput{Status: http.StatusNoContent}, nil
	})
}

type AdminDeviceConnection struct {
	ID             string                               `json:"id"`
	Connection     string                               `json:"connection"`
	Probe          NullableObject[PlaybackProbe]        `json:"probe"`
	PlaybackSample NullableObject[PlaybackSample]       `json:"playback_sample"`
	LearnedLimit   NullableObject[PlaybackLearnedLimit] `json:"learned_limit"`
	PlanSummary    NullableObject[PlaybackPlanSummary]  `json:"plan_summary"`
}
type PlaybackPlanSummary struct {
	PlanID      string            `json:"plan_id"`
	ReportedAt  Instant           `json:"reported_at"`
	Diagnostics map[string]string `json:"diagnostics"`
}

package apiv2

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

const opGetAdminRequestCapabilities = "getAdminRequestCapabilities"
const opGetAdminRequestSettings = "getAdminRequestSettings"
const opUpdateAdminRequestSettings = "updateAdminRequestSettings"
const opGetAdminRequestUserLimit = "getAdminRequestUserLimit"
const opUpdateAdminRequestUserLimit = "updateAdminRequestUserLimit"
const opListRequestIntegrations = "listRequestIntegrations"

type AdminRequestPreconditions struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

// AdminRequestService manages shared request settings. Legacy connections
// are read only, for other features that can borrow a saved connection.
type AdminRequestService interface {
	GetSettings(context.Context, mediarequests.Viewer) (mediarequests.Settings, error)
	UpdateSettingsConditional(context.Context, mediarequests.Viewer, mediarequests.Settings, int64) (mediarequests.Settings, error)
	GetUserLimit(context.Context, mediarequests.Viewer, int) (*mediarequests.UserLimit, error)
	UpsertUserLimitConditional(context.Context, mediarequests.Viewer, mediarequests.UserLimit, int64) (*mediarequests.UserLimit, error)
	ListIntegrations(context.Context, mediarequests.Viewer) ([]mediarequests.Integration, error)
	SearchRouteTitles(context.Context, mediarequests.Viewer, mediarequests.MediaType, string) ([]tmdb.MediaResult, error)
}

type AdminRequestSettings struct {
	RequestsEnabled           bool `json:"requests_enabled"`
	GlobalMaxRequests         int  `json:"global_max_requests" minimum:"0"`
	GlobalWindowDays          int  `json:"global_window_days" minimum:"1"`
	GlobalAutoApprovalEnabled bool `json:"global_auto_approval_enabled"`
	// WatchlistRequests is optional on update so a client that predates it
	// keeps the stored value; responses always carry it.
	WatchlistRequests *bool `json:"watchlist_requests,omitempty" doc:"Adding a title that is not in the library to a watchlist also requests it; absent on update keeps the stored value" example:"true"`
}
type AdminRequestSettingsOutput struct {
	ETag string `header:"ETag"`
	Body AdminRequestSettings
}
type AdminRequestSettingsInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminRequestSettings
}

type AdminRequestUserLimit struct {
	UserID       ID     `json:"user_id"`
	LimitMode    string `json:"limit_mode" enum:"inherit,custom,unlimited,blocked"`
	MaxRequests  *int   `json:"max_requests" nullable:"true" minimum:"0"`
	WindowDays   *int   `json:"window_days" nullable:"true" minimum:"1"`
	ApprovalMode string `json:"approval_mode" enum:"inherit,manual,auto,blocked"`
}
type AdminRequestLimitBody struct {
	LimitMode    string `json:"limit_mode" enum:"inherit,custom,unlimited,blocked"`
	MaxRequests  *int   `json:"max_requests" nullable:"true" minimum:"0"`
	WindowDays   *int   `json:"window_days" nullable:"true" minimum:"1"`
	ApprovalMode string `json:"approval_mode" enum:"inherit,manual,auto,blocked"`
}
type AdminRequestUserInput struct {
	UserID ID `path:"user_id" pattern:"^[1-9][0-9]*$"`
}
type AdminRequestLimitInput struct {
	AdminRequestUserInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminRequestLimitBody
}
type AdminRequestLimitOutput struct {
	ETag string `header:"ETag"`
	Body AdminRequestUserLimit
}

type AdminRequestIntegration struct {
	ID             ID                `json:"id"`
	Name           string            `json:"name"`
	InstallationID *ID               `json:"installation_id" nullable:"true"`
	PluginConfig   map[string]string `json:"plugin_config"`
	Enabled        bool              `json:"enabled"`
}
type AdminRequestIntegrationCollectionOutput struct {
	Body Collection[AdminRequestIntegration]
}
type AdminRequestCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminRequestCapabilitiesOutputBody
}

type AdminRequestCapabilitiesOutputBody struct {
	Capability
	Available            bool `json:"available"`
	GuardedConfiguration bool `json:"guarded_configuration"`
	DiscoverLayout       bool `json:"discover_layout" doc:"Whether the Requests Discover page's layout can be edited under /admin/request-discover"`
	DiscoverListOrder    bool `json:"discover_list_order" doc:"Whether an mdblist Discover row takes list.order. Send it only when true"`
}

func adminRequestViewer(ctx context.Context) mediarequests.Viewer {
	return mediarequests.Viewer{UserID: claimsFrom(ctx).UserID, ProfileID: profileFrom(ctx), IsAdmin: true}
}
func (reg *Registry) adminRequestService() (AdminRequestService, *Problem) {
	if reg.deps.AdminRequests == nil {
		return nil, unavailable("request administration")
	}
	return reg.deps.AdminRequests, nil
}
func adminRequestTag(ctx context.Context, kind, id string, revision int64) EntityTag {
	return RenderETag("admin-requests/"+strconv.Itoa(claimsFrom(ctx).UserID)+"/"+profileFrom(ctx)+"/"+kind, id, revision)
}
func adminRequestGuard(headers AdminRequestPreconditions, tag EntityTag, revision int64) (int64, *Problem) {
	if p := EvaluateGuardedPreconditions(headers.IfMatch, headers.IfNoneMatch, tag); p != nil {
		return 0, p
	}
	if headers.IfMatch == "*" {
		return -1, nil
	}
	return revision, nil
}
func registerAdminRequests(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	op := func(method, path, id string, guard bool) Operation {
		o := Operation{Operation: humaOp(method, Prefix+path, id, "admin", "Manage media requests and their configuration."), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, Guarded: guard}
		if method != http.MethodGet {
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	Register(reg, op(http.MethodGet, "/admin/requests/capabilities", opGetAdminRequestCapabilities, false), func(_ context.Context, _ *CapabilityInput) (*AdminRequestCapabilitiesOutput, error) {
		out := new(AdminRequestCapabilitiesOutput)
		out.Body.Available = reg.deps.AdminRequests != nil
		out.Body.GuardedConfiguration = out.Body.Available
		_, out.Body.DiscoverLayout = reg.deps.AdminRequests.(adminRequestDiscover)
		out.Body.DiscoverListOrder = out.Body.DiscoverLayout
		return out, nil
	})
	Register(reg, op(http.MethodGet, "/admin/request-settings", opGetAdminRequestSettings, false), reg.getAdminRequestSettings)
	Register(reg, op(http.MethodPut, "/admin/request-settings", opUpdateAdminRequestSettings, true), reg.updateAdminRequestSettings)
	Register(reg, op(http.MethodGet, "/admin/request-users/{user_id}/limit", opGetAdminRequestUserLimit, false), reg.getAdminRequestUserLimit)
	Register(reg, op(http.MethodPut, "/admin/request-users/{user_id}/limit", opUpdateAdminRequestUserLimit, true), reg.updateAdminRequestUserLimit)
	Register(reg, op(http.MethodGet, "/admin/request-integrations", opListRequestIntegrations, false), func(ctx context.Context, in *CursorListInput) (*AdminRequestIntegrationCollectionOutput, error) {
		return reg.listAdminRequestIntegrations(ctx, cursors, in)
	})
}

func adminSettingsOf(s mediarequests.Settings) AdminRequestSettings {
	watchlist := s.WatchlistRequests
	return AdminRequestSettings{
		RequestsEnabled:           s.RequestsEnabled,
		GlobalMaxRequests:         s.GlobalMaxRequests,
		GlobalWindowDays:          s.GlobalWindowDays,
		GlobalAutoApprovalEnabled: s.GlobalAutoApprovalEnabled,
		WatchlistRequests:         &watchlist,
	}
}

// domain converts an update body; current supplies a field the body omits.
func (b AdminRequestSettings) domain(current mediarequests.Settings) mediarequests.Settings {
	watchlist := current.WatchlistRequests
	if b.WatchlistRequests != nil {
		watchlist = *b.WatchlistRequests
	}
	return mediarequests.Settings{RequestsEnabled: b.RequestsEnabled, GlobalMaxRequests: b.GlobalMaxRequests, GlobalWindowDays: b.GlobalWindowDays, GlobalAutoApprovalEnabled: b.GlobalAutoApprovalEnabled, WatchlistRequests: watchlist}
}
func (reg *Registry) getAdminRequestSettings(ctx context.Context, _ *struct{}) (*AdminRequestSettingsOutput, error) {
	s, p := reg.adminRequestService()
	if p != nil {
		return nil, p
	}
	r, err := s.GetSettings(ctx, adminRequestViewer(ctx))
	if err != nil {
		return nil, requestProblem(err)
	}
	return &AdminRequestSettingsOutput{ETag: adminRequestTag(ctx, "settings", "global", r.Revision).String(), Body: adminSettingsOf(r)}, nil
}
func (reg *Registry) updateAdminRequestSettings(ctx context.Context, in *AdminRequestSettingsInput) (*AdminRequestSettingsOutput, error) {
	s, p := reg.adminRequestService()
	if p != nil {
		return nil, p
	}
	v := adminRequestViewer(ctx)
	r, err := s.GetSettings(ctx, v)
	if err != nil {
		return nil, requestProblem(err)
	}
	rev, p := adminRequestGuard(AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, adminRequestTag(ctx, "settings", "global", r.Revision), r.Revision)
	if p != nil {
		return nil, p
	}
	r, err = s.UpdateSettingsConditional(ctx, v, in.Body.domain(r), rev)
	if errors.Is(err, mediarequests.ErrStaleRevision) {
		current, e := reg.getAdminRequestSettings(ctx, &struct{}{})
		if e != nil {
			return nil, e
		}
		return nil, NewProblem(TypePreconditionFailed, "Request settings changed; reload before saving.").WithHeader("ETag", current.ETag)
	}
	if err != nil {
		return nil, requestProblem(err)
	}
	return &AdminRequestSettingsOutput{ETag: adminRequestTag(ctx, "settings", "global", r.Revision).String(), Body: adminSettingsOf(r)}, nil
}
func adminLimitOf(r *mediarequests.UserLimit) AdminRequestUserLimit {
	return AdminRequestUserLimit{ID(strconv.Itoa(r.UserID)), string(r.LimitMode), r.MaxRequests, r.WindowDays, string(r.ApprovalMode)}
}
func (reg *Registry) getAdminRequestUserLimit(ctx context.Context, in *AdminRequestUserInput) (*AdminRequestLimitOutput, error) {
	s, p := reg.adminRequestService()
	if p != nil {
		return nil, p
	}
	id, err := strconv.Atoi(string(in.UserID))
	if err != nil || id <= 0 {
		return nil, NewProblem(TypeValidationFailed, "Invalid account ID.")
	}
	r, err := s.GetUserLimit(ctx, adminRequestViewer(ctx), id)
	if err != nil {
		return nil, requestProblem(err)
	}
	return &AdminRequestLimitOutput{ETag: adminRequestTag(ctx, "limit", string(in.UserID), r.Revision).String(), Body: adminLimitOf(r)}, nil
}
func (reg *Registry) updateAdminRequestUserLimit(ctx context.Context, in *AdminRequestLimitInput) (*AdminRequestLimitOutput, error) {
	s, p := reg.adminRequestService()
	if p != nil {
		return nil, p
	}
	id, err := strconv.Atoi(string(in.UserID))
	if err != nil || id <= 0 {
		return nil, NewProblem(TypeValidationFailed, "Invalid account ID.")
	}
	v := adminRequestViewer(ctx)
	r, err := s.GetUserLimit(ctx, v, id)
	if err != nil {
		return nil, requestProblem(err)
	}
	rev, p := adminRequestGuard(AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, adminRequestTag(ctx, "limit", string(in.UserID), r.Revision), r.Revision)
	if p != nil {
		return nil, p
	}
	b := in.Body
	r, err = s.UpsertUserLimitConditional(ctx, v, mediarequests.UserLimit{UserID: id, LimitMode: mediarequests.LimitMode(b.LimitMode), MaxRequests: b.MaxRequests, WindowDays: b.WindowDays, ApprovalMode: mediarequests.ApprovalMode(b.ApprovalMode)}, rev)
	if errors.Is(err, mediarequests.ErrStaleRevision) {
		current, e := reg.getAdminRequestUserLimit(ctx, &in.AdminRequestUserInput)
		if e != nil {
			return nil, e
		}
		return nil, NewProblem(TypePreconditionFailed, "The account limit changed; reload before saving.").WithHeader("ETag", current.ETag)
	}
	if err != nil {
		return nil, requestProblem(err)
	}
	return &AdminRequestLimitOutput{ETag: adminRequestTag(ctx, "limit", string(in.UserID), r.Revision).String(), Body: adminLimitOf(r)}, nil
}
func adminIntegrationOf(r mediarequests.Integration) AdminRequestIntegration {
	var install *ID
	if r.InstallationID != nil {
		install = new(ID(strconv.Itoa(*r.InstallationID)))
	}
	// Autoscan needs only the kind. Never expose arbitrary plugin settings,
	// connection URLs, or stored credentials in a connection picker.
	config := map[string]string{}
	if kind, ok := r.PluginConfig["service_kind"].(string); ok {
		config["service_kind"] = kind
	}
	return AdminRequestIntegration{ID: ID(r.ID), Name: r.Name, InstallationID: install, PluginConfig: config, Enabled: r.Enabled}
}

func (reg *Registry) listAdminRequestIntegrations(ctx context.Context, cursors *Cursors, in *CursorListInput) (*AdminRequestIntegrationCollectionOutput, error) {
	s, p := reg.adminRequestService()
	if p != nil {
		return nil, p
	}
	v := adminRequestViewer(ctx)
	scope := CursorScope{OperationID: opListRequestIntegrations, Security: strconv.Itoa(v.UserID) + "/" + v.ProfileID, Sort: "id", Tiebreaker: "id"}
	var after string
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
			return nil, p
		}
		if after == "" {
			return nil, NewProblem(TypeInvalidCursor, "Invalid integration cursor.")
		}
	}
	rows, err := s.ListIntegrations(ctx, v)
	if err != nil {
		return nil, requestProblem(err)
	}
	slices.SortFunc(rows, func(a, b mediarequests.Integration) int { return cmp.Compare(a.ID, b.ID) })
	items := make([]AdminRequestIntegration, 0, in.Limit)
	next := ""
	for _, r := range rows {
		if r.ID <= after {
			continue
		}
		if len(items) == in.Limit {
			next, err = cursors.Encode(scope, string(items[len(items)-1].ID))
			if err != nil {
				return nil, NewProblem(TypeInternalError, "Unable to encode cursor.")
			}
			break
		}
		items = append(items, adminIntegrationOf(r))
	}
	return &AdminRequestIntegrationCollectionOutput{Body: Paginated(items, next)}, nil
}
func (c AdminRequestCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}

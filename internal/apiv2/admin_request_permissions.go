package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/auth"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
)

// The request-permissions domain: which permissions a request system plugin
// declares, and who has them. Settings exist for the server, an access group,
// an account and a household profile, each replaced as a whole under If-Match.
// Who may request at all, and how much, comes from the request settings and
// limits; the request permission is for a media type that differs from them.

// RequestPermissionService is the slice of *permissions.Store the request
// permission operations use.
type RequestPermissionService interface {
	Catalog(context.Context, requestsystem.Owner) (*permissions.Catalog, error)
	AcceptSuggestions(context.Context, requestsystem.Owner, int64) (*permissions.Catalog, error)
	Settings(context.Context, requestsystem.Owner, permissions.Scope) (*permissions.Settings, error)
	ReplaceSettings(context.Context, requestsystem.Owner, permissions.Scope, []permissions.Setting, int64, auth.ActingProfile) (*permissions.Settings, error)
}

const (
	opGetAdminRequestPermissionCapabilities    = "getAdminRequestPermissionCapabilities"
	opGetAdminRequestPermissionCatalog         = "getAdminRequestPermissionCatalog"
	opAcceptAdminRequestPermissionSuggestions  = "acceptAdminRequestPermissionSuggestions"
	opGetAdminRequestPermissionServerSettings  = "getAdminRequestPermissionServerSettings"
	opUpdateAdminRequestPermissionServer       = "updateAdminRequestPermissionServerSettings"
	opGetAdminRequestPermissionGroupSettings   = "getAdminRequestPermissionGroupSettings"
	opUpdateAdminRequestPermissionGroup        = "updateAdminRequestPermissionGroupSettings"
	opGetAdminRequestPermissionAccountSettings = "getAdminRequestPermissionAccountSettings"
	opUpdateAdminRequestPermissionAccount      = "updateAdminRequestPermissionAccountSettings"
	opGetAdminRequestPermissionProfileSettings = "getAdminRequestPermissionProfileSettings"
	opUpdateAdminRequestPermissionProfile      = "updateAdminRequestPermissionProfileSettings"
	adminRequestPermissionsPath                = Prefix + "/admin/request-permissions"
	requestPermissionSystemPath                = "/{plugin_id}/{capability_id}"
	requestPermissionReplaceRule               = " The body replaces every setting of the scope for the shared permissions and this plugin's own; settings of other plugins stay. Send back settings of permissions you do not recognize, or they are removed."
	requestPermissionStale                     = "The request permissions changed; reload before saving."
)

// AdminRequestPermissionCapabilitiesOutput is the
// getAdminRequestPermissionCapabilities response.
type AdminRequestPermissionCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminRequestPermissionCapabilities
}

// AdminRequestPermissionCapabilities reports what the request permission
// operations offer.
type AdminRequestPermissionCapabilities struct {
	Capability
	HouseholdProfiles bool `json:"household_profiles" doc:"Whether a household's main profile can narrow its profiles with updateProfileRequestPermissions" example:"true"`
}

// RequestPermissionSystemInput names a request system: a plugin and its
// request_system.v1 capability.
type RequestPermissionSystemInput struct {
	PluginID     string `path:"plugin_id" minLength:"1" maxLength:"200" doc:"The request system's plugin" example:"silo.requests.example"`
	CapabilityID string `path:"capability_id" minLength:"1" maxLength:"200" doc:"The plugin's request_system.v1 capability" example:"requests"`
}

func (in RequestPermissionSystemInput) owner() requestsystem.Owner {
	return requestsystem.Owner{PluginID: in.PluginID, CapabilityID: in.CapabilityID}
}

// RequestPermission is a permission a request system declares, or request or
// request.approve, which every server has.
type RequestPermission struct {
	Key         string   `json:"key" doc:"request, request.approve and request.4k are shared by every request system. Show your own text for them. Any other key belongs to the plugin" example:"request.4k"`
	Shared      bool     `json:"shared" doc:"Whether the settings survive a change of request system" example:"true"`
	Name        string   `json:"name" example:"Request in 4K"`
	Description string   `json:"description" example:"Ask for the 4K version of a title."`
	MediaTypes  []string `json:"media_types" doc:"Media types the permission can be set for, each on its own" example:"[\"movie\",\"series\"]"`
}

// AdminRequestPermission adds what the plugin suggests.
type AdminRequestPermission struct {
	RequestPermission
	Suggested string `json:"suggested" enum:"off,approval,allowed" doc:"The server setting the plugin suggests. It has no effect until acceptAdminRequestPermissionSuggestions" example:"off"`
}

// AdminRequestPermissionCatalog is what one request system declares.
type AdminRequestPermissionCatalog struct {
	PluginID            string                   `json:"plugin_id" example:"silo.requests.example"`
	CapabilityID        string                   `json:"capability_id" example:"requests"`
	MediaTypes          []string                 `json:"media_types" doc:"What it takes requests for: movie, series, or any other type, named by getRequestSystemStatus" example:"[\"movie\",\"series\"]"`
	Permissions         []AdminRequestPermission `json:"permissions"`
	SuggestionsAccepted bool                     `json:"suggestions_accepted" doc:"Whether an administrator accepted the suggested settings. They can be accepted once; a permission added later stays off until someone allows it" example:"false"`
}

// AdminRequestPermissionCatalogOutput carries the catalog and its validator.
type AdminRequestPermissionCatalogOutput struct {
	ETag string `header:"ETag"`
	Body AdminRequestPermissionCatalog
}

// AdminRequestPermissionAcceptInput is the
// acceptAdminRequestPermissionSuggestions request.
type AdminRequestPermissionAcceptInput struct {
	RequestPermissionSystemInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

// RequestPermissionSetting is what a scope says about one permission for one
// media type.
type RequestPermissionSetting struct {
	Permission  string `json:"permission" minLength:"1" maxLength:"64" example:"request.4k"`
	MediaType   string `json:"media_type" pattern:"^[a-z0-9._-]{1,64}$" example:"movie"`
	Level       string `json:"level" enum:"inherit,off,approval,allowed" doc:"inherit defers to the next scope up, and is accepted for the server only with the request permission, which then follows the request settings. approval needs someone to approve each request, and does not apply to request.approve. A profile can only narrow, so allowed is not accepted for one" example:"approval"`
	LimitMode   string `json:"limit_mode" enum:"inherit,custom,unlimited" doc:"custom allows max_requests per window_days. inherit defers to the next scope up, and is accepted for the server only with the request permission. A media type with its own request limit does not count against the one for all types. unlimited is not accepted for a profile. request.approve takes inherit only" example:"custom"`
	MaxRequests *int   `json:"max_requests" nullable:"true" minimum:"0" doc:"With limit_mode custom only" example:"2"`
	WindowDays  *int   `json:"window_days" nullable:"true" minimum:"1" maximum:"3650" doc:"With limit_mode custom only" example:"30"`
}

// RequestPermissionSettings is every setting of one scope for one request
// system. A permission it leaves out inherits. For the server that means off, and for the request permission the request settings.
type RequestPermissionSettings struct {
	Settings []RequestPermissionSetting `json:"settings" maxItems:"200"`
}

// RequestPermissionSettingsOutput carries a scope's settings and validator.
type RequestPermissionSettingsOutput struct {
	ETag string `header:"ETag"`
	Body RequestPermissionSettings
}

// AdminRequestPermissionGroupInput names a request system and an access group.
type AdminRequestPermissionGroupInput struct {
	RequestPermissionSystemInput
	GroupID ID `path:"group_id" pattern:"^[1-9][0-9]*$" doc:"The access group" example:"2"`
}

// AdminRequestPermissionAccountInput names a request system and an account.
type AdminRequestPermissionAccountInput struct {
	RequestPermissionSystemInput
	UserID ID `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
}

// AdminRequestPermissionProfileInput names a request system and a profile of
// an account.
type AdminRequestPermissionProfileInput struct {
	AdminRequestPermissionAccountInput
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
}

// AdminRequestPermissionServerUpdateInput replaces the server's settings.
type AdminRequestPermissionServerUpdateInput struct {
	RequestPermissionSystemInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        RequestPermissionSettings
}

// AdminRequestPermissionGroupUpdateInput replaces an access group's settings.
type AdminRequestPermissionGroupUpdateInput struct {
	AdminRequestPermissionGroupInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        RequestPermissionSettings
}

// AdminRequestPermissionAccountUpdateInput replaces an account's settings.
type AdminRequestPermissionAccountUpdateInput struct {
	AdminRequestPermissionAccountInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        RequestPermissionSettings
}

// AdminRequestPermissionProfileUpdateInput replaces a profile's settings.
type AdminRequestPermissionProfileUpdateInput struct {
	AdminRequestPermissionProfileInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        RequestPermissionSettings
}

func registerAdminRequestPermissions(reg *Registry) {
	op := func(method, path, id, summary, description string) Operation {
		o := Operation{Operation: humaOp(method, adminRequestPermissionsPath+path, id, "admin", summary), Class: ClassActingAdmin,
			DemoRestricted: isMutatingMethod(method), ServiceBacked: true, Guarded: isMutatingMethod(method)}
		o.Description = description
		if path != "/capabilities" {
			o.Errors = []int{http.StatusNotFound}
		}
		if isMutatingMethod(method) {
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	Register(reg, op(http.MethodGet, "/capabilities", opGetAdminRequestPermissionCapabilities,
		"Whether request permissions can be managed.", ""), reg.getAdminRequestPermissionCapabilities)
	Register(reg, op(http.MethodGet, requestPermissionSystemPath, opGetAdminRequestPermissionCatalog,
		"Get the permissions a request system declares.",
		"Declaring a permission grants nothing: it is off until a setting allows it. 404 not_found until the server has heard from the request system."), reg.getAdminRequestPermissionCatalog)
	accept := op(http.MethodPut, requestPermissionSystemPath+"/suggestions", opAcceptAdminRequestPermissionSuggestions,
		"Accept a request system's suggested settings.",
		"Saves each suggested level as the server's setting, except where the server already has one. If-Match takes the ETag of getAdminRequestPermissionCatalog, so nothing is accepted that was not shown. This happens once for each request system (409 conflict afterwards); allow a permission added later through the server's settings.")
	accept.Errors = append(accept.Errors, http.StatusConflict)
	Register(reg, accept, reg.acceptAdminRequestPermissionSuggestions)

	settings := requestPermissionSystemPath + "/settings"
	Register(reg, op(http.MethodGet, settings+"/server", opGetAdminRequestPermissionServerSettings,
		"Get the server's request permission settings.", ""),
		func(ctx context.Context, in *RequestPermissionSystemInput) (*RequestPermissionSettingsOutput, error) {
			return reg.requestPermissionSettings(ctx, in.owner(), permissions.Scope{})
		})
	Register(reg, op(http.MethodPut, settings+"/server", opUpdateAdminRequestPermissionServer,
		"Replace the server's request permission settings.", "They apply to everyone whose access group and account say nothing else."+requestPermissionReplaceRule),
		func(ctx context.Context, in *AdminRequestPermissionServerUpdateInput) (*RequestPermissionSettingsOutput, error) {
			return reg.replaceRequestPermissionSettings(ctx, in.owner(), permissions.Scope{}, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, in.Body, auth.ActingProfile{})
		})
	Register(reg, op(http.MethodGet, settings+"/groups/{group_id}", opGetAdminRequestPermissionGroupSettings,
		"Get an access group's request permission settings.", ""),
		func(ctx context.Context, in *AdminRequestPermissionGroupInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := in.scope()
			if p != nil {
				return nil, p
			}
			return reg.requestPermissionSettings(ctx, in.owner(), scope)
		})
	Register(reg, op(http.MethodPut, settings+"/groups/{group_id}", opUpdateAdminRequestPermissionGroup,
		"Replace an access group's request permission settings.", "They win over the server's settings and give way to an account's own. A server administrator's account has no group."+requestPermissionReplaceRule),
		func(ctx context.Context, in *AdminRequestPermissionGroupUpdateInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := in.scope()
			if p != nil {
				return nil, p
			}
			return reg.replaceRequestPermissionSettings(ctx, in.owner(), scope, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, in.Body, auth.ActingProfile{})
		})
	Register(reg, op(http.MethodGet, settings+"/users/{user_id}", opGetAdminRequestPermissionAccountSettings,
		"Get an account's request permission settings.", ""),
		func(ctx context.Context, in *AdminRequestPermissionAccountInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := in.scope()
			if p != nil {
				return nil, p
			}
			return reg.requestPermissionSettings(ctx, in.owner(), scope)
		})
	Register(reg, op(http.MethodPut, settings+"/users/{user_id}", opUpdateAdminRequestPermissionAccount,
		"Replace an account's request permission settings.", "They win over the access group's and the server's. A server administrator holds every declared permission unless a setting here says otherwise, and always holds request.approve; no limit caps an administrator. request.approve reaches the account's main profile only."+requestPermissionReplaceRule),
		func(ctx context.Context, in *AdminRequestPermissionAccountUpdateInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := in.scope()
			if p != nil {
				return nil, p
			}
			return reg.replaceRequestPermissionSettings(ctx, in.owner(), scope, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, in.Body, auth.ActingProfile{})
		})
	Register(reg, op(http.MethodGet, settings+"/users/{user_id}/profiles/{profile_id}", opGetAdminRequestPermissionProfileSettings,
		"Get a profile's request permission settings.", ""),
		func(ctx context.Context, in *AdminRequestPermissionProfileInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := reg.requestPermissionProfile(ctx, *in, false)
			if p != nil {
				return nil, p
			}
			return reg.requestPermissionSettings(ctx, in.owner(), scope)
		})
	Register(reg, op(http.MethodPut, settings+"/users/{user_id}/profiles/{profile_id}", opUpdateAdminRequestPermissionProfile,
		"Replace a profile's request permission settings.", "A profile can only narrow what its account holds. Its limit counts its own requests, and the account's still applies."+requestPermissionReplaceRule+adminAllowanceOwnerRule),
		func(ctx context.Context, in *AdminRequestPermissionProfileUpdateInput) (*RequestPermissionSettingsOutput, error) {
			scope, p := reg.requestPermissionProfile(ctx, in.AdminRequestPermissionProfileInput, true)
			if p != nil {
				return nil, p
			}
			return reg.replaceRequestPermissionSettings(ctx, in.owner(), scope, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, in.Body, auth.ActingProfile{})
		})
	registerProfileRequestPermissions(reg)
}

func (in AdminRequestPermissionGroupInput) scope() (permissions.Scope, *Problem) {
	id, p := adminRequestGroupID(AdminRequestGroupInput{GroupID: in.GroupID})
	return permissions.Scope{GroupID: id}, p
}

func (in AdminRequestPermissionAccountInput) scope() (permissions.Scope, *Problem) {
	id, p := adminAccountID(in.UserID)
	return permissions.Scope{AccountID: id}, p
}

// requestPermissionProfile resolves a profile an administrator names. A write
// follows the Owner rules, as every administrator's change to another
// account's profiles does.
func (reg *Registry) requestPermissionProfile(ctx context.Context, in AdminRequestPermissionProfileInput, write bool) (permissions.Scope, *Problem) {
	view, p := reg.adminTargetAccount(ctx, in.UserID, write)
	if p != nil {
		return permissions.Scope{}, p
	}
	return permissions.Scope{AccountID: view.User.ID, ProfileID: in.ProfileID}, nil
}

func (reg *Registry) requestPermissionService() (RequestPermissionService, *Problem) {
	if reg.deps.RequestPermissions == nil {
		return nil, unavailable("request permission")
	}
	return reg.deps.RequestPermissions, nil
}

func (reg *Registry) getAdminRequestPermissionCapabilities(context.Context, *CapabilityInput) (*AdminRequestPermissionCapabilitiesOutput, error) {
	out := new(AdminRequestPermissionCapabilitiesOutput)
	out.Body.State = StateNotConfigured
	if reg.deps.RequestPermissions != nil {
		out.Body.State = StateAvailable
		out.Body.HouseholdProfiles = reg.deps.AppKeys != nil
	}
	return out, nil
}

// requestPermissionTag is the validator of a request system's catalog or of
// one scope's settings.
func requestPermissionTag(ctx context.Context, owner requestsystem.Owner, what string, revision int64) EntityTag {
	return adminRequestTag(ctx, "permissions/"+owner.PluginID+"/"+owner.CapabilityID, what, revision)
}

func requestPermissionScopeName(scope permissions.Scope) string {
	switch {
	case scope.GroupID != 0:
		return "group/" + strconv.FormatInt(scope.GroupID, 10)
	case scope.ProfileID != "":
		return "profile/" + strconv.Itoa(scope.AccountID) + "/" + scope.ProfileID
	case scope.AccountID != 0:
		return "account/" + strconv.Itoa(scope.AccountID)
	}
	return "server"
}

func requestPermissionProblem(err error) *Problem {
	switch {
	case errors.Is(err, mediarequests.ErrNotFound):
		return NewProblem(TypeNotFound, "The request system, access group, account or profile was not found.")
	case errors.Is(err, permissions.ErrAlreadyAccepted):
		return NewProblem(TypeConflict, "The suggested settings were already accepted. Set each permission instead.")
	case errors.Is(err, auth.ErrActingProfileChanged):
		return mainProfileChangedProblem()
	}
	return requestProblem(err)
}

func requestPermissionOf(declared permissions.Declared) RequestPermission {
	return RequestPermission{Key: declared.Key, Shared: declared.Shared(), Name: declared.Name, Description: declared.Description, MediaTypes: declared.MediaTypes}
}

func requestPermissionCatalogOutput(ctx context.Context, catalog *permissions.Catalog) *AdminRequestPermissionCatalogOutput {
	body := AdminRequestPermissionCatalog{PluginID: catalog.PluginID, CapabilityID: catalog.CapabilityID, MediaTypes: catalog.MediaTypes,
		Permissions: make([]AdminRequestPermission, len(catalog.Permissions)), SuggestionsAccepted: catalog.SuggestionsAccepted}
	for i, declared := range catalog.Permissions {
		body.Permissions[i] = AdminRequestPermission{RequestPermission: requestPermissionOf(declared), Suggested: string(declared.Suggested)}
	}
	return &AdminRequestPermissionCatalogOutput{ETag: requestPermissionTag(ctx, catalog.Owner, "catalog", catalog.Revision).String(), Body: body}
}

func (reg *Registry) getAdminRequestPermissionCatalog(ctx context.Context, in *RequestPermissionSystemInput) (*AdminRequestPermissionCatalogOutput, error) {
	svc, p := reg.requestPermissionService()
	if p != nil {
		return nil, p
	}
	catalog, err := svc.Catalog(ctx, in.owner())
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	return requestPermissionCatalogOutput(ctx, catalog), nil
}

func (reg *Registry) acceptAdminRequestPermissionSuggestions(ctx context.Context, in *AdminRequestPermissionAcceptInput) (*AdminRequestPermissionCatalogOutput, error) {
	svc, p := reg.requestPermissionService()
	if p != nil {
		return nil, p
	}
	catalog, err := svc.Catalog(ctx, in.owner())
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	revision, p := adminRequestGuard(AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, requestPermissionTag(ctx, in.owner(), "catalog", catalog.Revision), catalog.Revision)
	if p != nil {
		return nil, p
	}
	catalog, err = svc.AcceptSuggestions(ctx, in.owner(), revision)
	if errors.Is(err, mediarequests.ErrStaleRevision) {
		current, e := reg.getAdminRequestPermissionCatalog(ctx, &in.RequestPermissionSystemInput)
		if e != nil {
			return nil, e
		}
		return nil, NewProblem(TypePreconditionFailed, requestPermissionStale).WithHeader("ETag", current.ETag)
	}
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	return requestPermissionCatalogOutput(ctx, catalog), nil
}

func requestPermissionSettingsOf(settings []permissions.Setting) []RequestPermissionSetting {
	out := make([]RequestPermissionSetting, len(settings))
	for i, one := range settings {
		out[i] = RequestPermissionSetting{Permission: one.Permission, MediaType: one.MediaType, Level: string(one.Level),
			LimitMode: string(one.LimitMode), MaxRequests: one.MaxRequests, WindowDays: one.WindowDays}
	}
	return out
}

func (reg *Registry) requestPermissionSettings(ctx context.Context, owner requestsystem.Owner, scope permissions.Scope) (*RequestPermissionSettingsOutput, error) {
	svc, p := reg.requestPermissionService()
	if p != nil {
		return nil, p
	}
	settings, err := svc.Settings(ctx, owner, scope)
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	return requestPermissionSettingsOutput(ctx, owner, scope, settings), nil
}

func requestPermissionSettingsOutput(ctx context.Context, owner requestsystem.Owner, scope permissions.Scope, settings *permissions.Settings) *RequestPermissionSettingsOutput {
	return &RequestPermissionSettingsOutput{ETag: requestPermissionTag(ctx, owner, requestPermissionScopeName(scope), settings.Revision).String(),
		Body: RequestPermissionSettings{Settings: requestPermissionSettingsOf(settings.Settings)}}
}

// replaceRequestPermissionSettings is every replacement of a scope's settings.
// manager is set when a household's main profile makes it.
func (reg *Registry) replaceRequestPermissionSettings(ctx context.Context, owner requestsystem.Owner, scope permissions.Scope, headers AdminRequestPreconditions, body RequestPermissionSettings, manager auth.ActingProfile) (*RequestPermissionSettingsOutput, error) {
	svc, p := reg.requestPermissionService()
	if p != nil {
		return nil, p
	}
	current, err := svc.Settings(ctx, owner, scope)
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	revision, p := adminRequestGuard(headers, requestPermissionTag(ctx, owner, requestPermissionScopeName(scope), current.Revision), current.Revision)
	if p != nil {
		return nil, p
	}
	settings := make([]permissions.Setting, len(body.Settings))
	for i, one := range body.Settings {
		settings[i] = permissions.Setting{Permission: one.Permission, MediaType: one.MediaType, Level: permissions.Level(one.Level),
			LimitMode: mediarequests.LimitMode(one.LimitMode), MaxRequests: one.MaxRequests, WindowDays: one.WindowDays}
	}
	saved, err := svc.ReplaceSettings(ctx, owner, scope, settings, revision, manager)
	if errors.Is(err, mediarequests.ErrStaleRevision) {
		now, e := reg.requestPermissionSettings(ctx, owner, scope)
		if e != nil {
			return nil, e
		}
		return nil, NewProblem(TypePreconditionFailed, requestPermissionStale).WithHeader("ETag", now.ETag)
	}
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	return requestPermissionSettingsOutput(ctx, owner, scope, saved), nil
}

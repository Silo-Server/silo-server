package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
)

// A household's main profile narrows the request permissions of its own
// household's profiles, as it sets their other limits.

const (
	opGetProfileRequestPermissions    = "getProfileRequestPermissions"
	opUpdateProfileRequestPermissions = "updateProfileRequestPermissions"
)

// ProfileRequestPermissionsInput names a request system and a profile of the
// signed-in account.
type ProfileRequestPermissionsInput struct {
	RequestPermissionSystemInput
	ProfileID ID `path:"id" doc:"Profile identifier" example:"1"`
}

// ProfileRequestPermissionsUpdateInput replaces a profile's settings.
type ProfileRequestPermissionsUpdateInput struct {
	ProfileRequestPermissionsInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        RequestPermissionSettings
}

// ProfileRequestPermissions is what a household set for one profile, with the
// permissions it can set.
type ProfileRequestPermissions struct {
	Permissions []RequestPermission        `json:"permissions" doc:"The permissions a household can narrow. The account may not hold all of them"`
	Settings    []RequestPermissionSetting `json:"settings" doc:"A permission that is not listed follows the account"`
}

// ProfileRequestPermissionsOutput carries them and their validator.
type ProfileRequestPermissionsOutput struct {
	ETag string `header:"ETag"`
	Body ProfileRequestPermissions
}

func registerProfileRequestPermissions(reg *Registry) {
	const path = Prefix + "/profiles/{id}/request-permissions" + requestPermissionSystemPath
	const rule = " Household managers only: the request acts as the household's main profile, verified with its PIN when it has one."
	read := withOrigins(viewerOperation(humaOp(http.MethodGet, path, opGetProfileRequestPermissions, "profiles",
		"Get the request permissions a household narrowed for a profile.")), grantedRefusedOtherProfiles)
	read.Description = "404 not_found for a profile of another account and for a request system the server has not heard from." + rule
	read.Errors = []int{http.StatusNotFound}
	Register(reg, read, reg.getProfileRequestPermissions)

	write := withOrigins(viewerOperation(humaOp(http.MethodPut, path, opUpdateProfileRequestPermissions, "profiles",
		"Narrow the request permissions of a household profile.")), grantedRefusedHousehold)
	write.Guarded, write.DemoRestricted, write.Audited, write.RetrySafety = true, true, true, RetrySafetyNonRetryable
	write.Description = "A profile can only narrow what its account holds, so level takes inherit, off or approval and limit_mode takes inherit or custom. Its limit counts its own requests, and the account's still applies." + requestPermissionReplaceRule + rule
	write.Errors = []int{http.StatusNotFound}
	Register(reg, write, reg.updateProfileRequestPermissions)
}

// householdRequestPermissions checks that the request may manage the
// household, and returns the profile it acts as and the scope it addresses.
func (reg *Registry) householdRequestPermissions(ctx context.Context, in ProfileRequestPermissionsInput) (permissions.Scope, auth.ActingProfile, error) {
	none := auth.ActingProfile{}
	if reg.deps.RequestPermissions == nil || reg.deps.AppKeys == nil {
		return permissions.Scope{}, none, unavailable("request permission")
	}
	acting, err := verifiedMainProfile(ctx, reg.deps.AppKeys)
	if err != nil {
		return permissions.Scope{}, none, err
	}
	if in.ProfileID == "" {
		return permissions.Scope{}, none, requestPermissionProblem(mediarequests.ErrNotFound)
	}
	return permissions.Scope{AccountID: claimsFrom(ctx).UserID, ProfileID: string(in.ProfileID)}, acting, nil
}

func (reg *Registry) getProfileRequestPermissions(ctx context.Context, in *ProfileRequestPermissionsInput) (*ProfileRequestPermissionsOutput, error) {
	scope, _, err := reg.householdRequestPermissions(ctx, *in)
	if err != nil {
		return nil, err
	}
	settings, err := reg.requestPermissionSettings(ctx, in.owner(), scope)
	if err != nil {
		return nil, err
	}
	return reg.profileRequestPermissions(ctx, *in, settings)
}

func (reg *Registry) updateProfileRequestPermissions(ctx context.Context, in *ProfileRequestPermissionsUpdateInput) (*ProfileRequestPermissionsOutput, error) {
	scope, acting, err := reg.householdRequestPermissions(ctx, in.ProfileRequestPermissionsInput)
	if err != nil {
		return nil, err
	}
	saved, err := reg.replaceRequestPermissionSettings(ctx, in.owner(), scope, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch}, in.Body, acting)
	if err != nil {
		return nil, err
	}
	return reg.profileRequestPermissions(ctx, in.ProfileRequestPermissionsInput, saved)
}

func (reg *Registry) profileRequestPermissions(ctx context.Context, in ProfileRequestPermissionsInput, settings *RequestPermissionSettingsOutput) (*ProfileRequestPermissionsOutput, error) {
	catalog, err := reg.deps.RequestPermissions.Catalog(ctx, in.owner())
	if err != nil {
		return nil, requestPermissionProblem(err)
	}
	out := &ProfileRequestPermissionsOutput{ETag: settings.ETag, Body: ProfileRequestPermissions{Permissions: []RequestPermission{}, Settings: settings.Body.Settings}}
	for _, declared := range catalog.Permissions {
		if permissions.Narrowable(declared.Key) {
			out.Body.Permissions = append(out.Body.Permissions, requestPermissionOf(declared))
		}
	}
	return out, nil
}

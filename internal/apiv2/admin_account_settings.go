package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type AdminAccountSettingsService interface {
	ListAdminAccountSettings(context.Context, int, userstore.SettingIdentity, int) ([]handlers.SettingValueView, bool, error)
	SetAdminAccountSetting(context.Context, int, handlers.SettingIdentityRequest, json.RawMessage) (handlers.SettingValueView, error)
	DeleteAdminAccountSetting(context.Context, int, handlers.SettingIdentityRequest) error
	ContractRevision() int
}

// adminAccountSettingsFilterer is the filtered page of
// *handlers.SettingValuesHandler, asserted on reg.deps.AdminAccountSettings
// when listAdminUserSettingValues is given a filter.
type adminAccountSettingsFilterer interface {
	ListAdminAccountSettingsFiltered(context.Context, int, userstore.AdminSettingValueFilter, userstore.SettingIdentity, int) ([]handlers.SettingValueView, bool, error)
}

type AdminAccountSettingsInput struct {
	ID ID `path:"id"`
	LimitParam
	Cursor    string   `query:"cursor"`
	Scope     string   `query:"scope" enum:"account,profile,profile_client,profile_device,profile_library,profile_series" doc:"Only values stored at this scope; absent lists every scope" example:"profile"`
	ProfileID ID       `query:"profile_id" doc:"Only values belonging to this profile of the account; absent lists every profile's values and the account's own" example:"p-owner"`
	Keys      []string `query:"keys,explode" maxItems:"200" doc:"Only these setting keys, one keys parameter per key; absent lists every key" example:"[\"ui.theme\"]"`
}

// filter is the request's filter with its keys trimmed, deduplicated and
// sorted, so the same set in another order pages, and cursors, identically.
func (in AdminAccountSettingsInput) filter() (userstore.AdminSettingValueFilter, *Problem) {
	filter := userstore.AdminSettingValueFilter{Scope: settingscontract.Scope(in.Scope), ProfileID: strings.TrimSpace(string(in.ProfileID))}
	if filter.Scope == settingscontract.ScopeAccount && filter.ProfileID != "" {
		return filter, validationProblem("query.profile_id", codeInvalid, "Account-scope values belong to no profile; drop profile_id or choose a profile scope.")
	}
	for _, key := range in.Keys {
		key = strings.TrimSpace(key)
		if key == "" {
			return filter, validationProblem(locationQueryKeys, codeInvalid, "Every keys parameter must name a setting.")
		}
		filter.Keys = append(filter.Keys, key)
	}
	slices.Sort(filter.Keys)
	filter.Keys = slices.Compact(filter.Keys)
	return filter, nil
}

func adminSettingFilterEmpty(f userstore.AdminSettingValueFilter) bool {
	return f.Scope == "" && f.ProfileID == "" && len(f.Keys) == 0
}

// adminSettingListScope is the listAdminUserSettingValues cursor scope. An
// unfiltered list keeps the scope it has always had, so its cursors stay
// valid; a filter is part of the scope, so a cursor minted under one filter
// is refused under another.
func adminSettingListScope(ctx context.Context, id, limit int, filter userstore.AdminSettingValueFilter) CursorScope {
	key := strconv.Itoa(id) + "/" + strconv.Itoa(limit)
	if !adminSettingFilterEmpty(filter) {
		encoded, _ := json.Marshal(struct {
			Scope     string   `json:"s"`
			ProfileID string   `json:"p"`
			Keys      []string `json:"k"`
		}{string(filter.Scope), filter.ProfileID, filter.Keys})
		key += "/" + string(encoded)
	}
	return adminPolicyListScope(ctx, "listAdminUserSettingValues", key, "key,scope,profile,client,device,library,series", "identity")
}

type AdminAccountSettingInput struct {
	ID           ID     `path:"id"`
	Key          string `path:"key" minLength:"1" maxLength:"128"`
	Scope        string `query:"scope" required:"true" enum:"account,profile,profile_client,profile_device,profile_library,profile_series"`
	ProfileID    ID     `query:"profile_id" doc:"The account's profile the value belongs to; required for every scope but account, and refused at account scope" example:"p-owner"`
	ClientFamily string `query:"client_family" enum:"tv,mobile,tablet,desktop,web" doc:"The client family of a profile_client value; required at that scope and refused at every other" example:"tv"`
	DeviceID     string `query:"device_id" maxLength:"128" doc:"The device of a profile_device value; required at that scope and refused at every other" example:"tv-1"`
	LibraryID    ID     `query:"library_id" doc:"The library of a profile_library value; required at that scope and refused at every other" example:"3"`
	SeriesID     string `query:"series_id" maxLength:"128" doc:"The series of a profile_series value; required at that scope and refused at every other" example:"tv:12345"`
}
type AdminAccountSettingWriteInput struct {
	AdminAccountSettingInput
	Body SettingValueWrite
}
type AdminAccountSettingsOutput struct {
	Body struct {
		Collection[SettingValue]
		Revision int `json:"revision"`
	}
}

func (in AdminAccountSettingInput) identity() handlers.SettingIdentityRequest {
	return handlers.SettingIdentityRequest{Key: in.Key, Scope: in.Scope, ProfileID: string(in.ProfileID), ClientFamily: in.ClientFamily, DeviceID: in.DeviceID, LibraryID: string(in.LibraryID), SeriesID: in.SeriesID}
}

// adminAccountSettingTarget resolves the addressed account for an admin
// settings operation. A write applies the Owner rules: only the server Owner
// may change the Owner's account or another admin account.
func (reg *Registry) adminAccountSettingTarget(ctx context.Context, raw ID, write bool) (int, *Problem) {
	if reg.deps.AdminAccountSettings == nil {
		return 0, unavailable("administrator settings")
	}
	view, p := reg.adminTargetAccount(ctx, raw, write)
	if p != nil {
		return 0, p
	}
	return view.User.ID, nil
}

// locationQueryClientFamily is where the admin settings operations take the
// client family.
const locationQueryClientFamily = "query.client_family"

// adminSettingFieldLocations places the seam's refused members where
// setAdminUserSettingValue and deleteAdminUserSettingValue declare them: the
// identity in the query (client_family included, a header on the session
// operations), the key in the path, the value in the body.
var adminSettingFieldLocations = map[string]string{fieldClientFamily: locationQueryClientFamily}

func adminSettingLocation(field string) string {
	if location, ok := adminSettingFieldLocations[field]; ok {
		return location
	}
	if location := settingFieldLocations[field]; location != "" {
		return location
	}
	return locationBody
}

// adminSettingProblem renders a refused single admin write or delete: every
// refused member is a validation failure at its own location, while a
// profile that is not on the account stays 404 not_found.
func adminSettingProblem(err error) *Problem {
	var members handlers.SettingMemberErrors
	if errors.As(err, &members) {
		return settingMemberProblem(members, adminSettingLocation)
	}
	return settingValueProblem(err, adminSettingFieldLocations)
}

// settingMemberProblem is 422 validation_failed with one error per refused
// member, each at the location locate gives its field.
func settingMemberProblem(members handlers.SettingMemberErrors, locate func(field string) string) *Problem {
	p := NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.")
	for _, m := range members {
		p = p.WithErrors(ProblemError{Location: locate(m.Field), Code: codeInvalid, Detail: m.Message})
	}
	return p
}

// adminSettingsOwnerRule is the Owner-rule sentence every admin settings
// write's description carries.
const adminSettingsOwnerRule = " Only the server Owner may change the Owner's or another admin account's settings (403 permission_denied otherwise)."

func registerAdminAccountSettings(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	list := adminAccountOperation(http.MethodGet, "/{id}/settings/values", "listAdminUserSettingValues", false)
	list.Summary = "List the setting values stored on an account."
	list.Description = "Every explicit value stored on the account and its profiles, at every scope, in a stable keyset order. scope, profile_id and keys narrow the list; a cursor works only with the filter it was issued under. profile_id naming a profile that is not on the account is 404 not_found."
	Register(reg, list, func(ctx context.Context, in *AdminAccountSettingsInput) (*AdminAccountSettingsOutput, error) {
		id, p := reg.adminAccountSettingTarget(ctx, in.ID, false)
		if p != nil {
			return nil, p
		}
		filter, p := in.filter()
		if p != nil {
			return nil, p
		}
		scope := adminSettingListScope(ctx, id, in.Limit, filter)
		var after userstore.SettingIdentity
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		var rows []handlers.SettingValueView
		var more bool
		var err error
		if adminSettingFilterEmpty(filter) {
			rows, more, err = reg.deps.AdminAccountSettings.ListAdminAccountSettings(ctx, id, after, in.Limit)
		} else {
			filterer, ok := reg.deps.AdminAccountSettings.(adminAccountSettingsFilterer)
			if !ok {
				return nil, unavailable("filtered administrator settings")
			}
			rows, more, err = filterer.ListAdminAccountSettingsFiltered(ctx, id, filter, after, in.Limit)
		}
		if err != nil {
			return nil, serviceProblem(err)
		}
		values := make([]SettingValue, 0, len(rows))
		for _, row := range rows {
			value, p := settingValueOf(row)
			if p != nil {
				return nil, p
			}
			values = append(values, value)
		}
		next := ""
		if more && len(rows) > 0 {
			r := rows[len(rows)-1]
			next, err = cursors.Encode(scope, userstore.SettingIdentity{Key: r.Key, Scope: settingscontract.Scope(r.Scope), ProfileID: r.ProfileID, ClientFamily: settingscontract.ClientFamily(r.ClientFamily), DeviceID: r.DeviceID, LibraryID: r.LibraryID, SeriesID: r.SeriesID})
			if err != nil {
				return nil, serviceProblem(err)
			}
		}
		out := new(AdminAccountSettingsOutput)
		out.Body.Collection = Paginated(values, next)
		out.Body.Revision = reg.deps.AdminAccountSettings.ContractRevision()
		return out, nil
	})
	put := adminAccountOperation(http.MethodPut, "/{id}/settings/values/{key}", "setAdminUserSettingValue", false)
	put.RetrySafety = RetrySafetyNaturalIdempotent
	put.Summary = "Store one setting value on an account."
	put.Description = "Stores the value at the scope and identity the query names, validated and normalized as updateSettingValue does. The query names exactly the identity the scope uses: profile_id for every scope but account, plus client_family, device_id, library_id or series_id for profile_client, profile_device, profile_library or profile_series. A member the scope does not use, or one it needs and lacks, is 422 validation_failed at that member. A profile that is not on the account is 404 not_found." + adminSettingsOwnerRule
	Register(reg, put, func(ctx context.Context, in *AdminAccountSettingWriteInput) (*SettingValueOutput, error) {
		id, p := reg.adminAccountSettingTarget(ctx, in.ID, true)
		if p != nil {
			return nil, p
		}
		value, err := reg.deps.AdminAccountSettings.SetAdminAccountSetting(ctx, id, in.identity(), json.RawMessage(in.Body.Value))
		if err != nil {
			return nil, adminSettingProblem(err)
		}
		body, p := settingValueOf(value)
		if p != nil {
			return nil, p
		}
		return &SettingValueOutput{Body: body}, nil
	})
	del := adminAccountOperation(http.MethodDelete, "/{id}/settings/values/{key}", "deleteAdminUserSettingValue", false)
	del.RetrySafety = RetrySafetyNaturalIdempotent
	del.DefaultStatus = 204
	del.Summary = "Remove one setting value from an account."
	del.Description = "Clears the value at the scope and identity the query names so it inherits again, as deleteSettingValue does. The query names the identity as setAdminUserSettingValue's does, refused the same way. 404 not_found when no value is stored there or the profile is not on the account." + adminSettingsOwnerRule
	Register(reg, del, func(ctx context.Context, in *AdminAccountSettingInput) (*struct{}, error) {
		id, p := reg.adminAccountSettingTarget(ctx, in.ID, true)
		if p != nil {
			return nil, p
		}
		if err := reg.deps.AdminAccountSettings.DeleteAdminAccountSetting(ctx, id, in.identity()); err != nil {
			return nil, adminSettingProblem(err)
		}
		return &struct{}{}, nil
	})
	registerAdminAccountSettingsEffective(reg)
	registerAdminAccountSettingsBatch(reg)
	registerAdminProfileNavigationShortcut(reg)
	registerAdminAccountPluginSettings(reg)
}

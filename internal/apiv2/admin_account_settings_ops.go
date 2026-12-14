package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// The administrator's view of an account's settings beyond the stored rows:
// what each setting resolves to for the account or one of its profiles, a
// many-value write that lands as one transaction, and a profile's navigation
// shortcuts. Each resolves the account (and profile) from the path and hands
// the service the target's identity and access scope explicitly; nothing
// here changes the request's claims, profile or scope.

// adminAccountSettingsMore is the rest of *handlers.SettingValuesHandler
// these operations use, asserted on reg.deps.AdminAccountSettings.
type adminAccountSettingsMore interface {
	ResolveAdminEffectiveSettings(context.Context, int, handlers.AdminEffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error)
	ResolveAdminEffectiveSettingContexts(context.Context, int, handlers.AdminEffectiveSettingsQuery, []handlers.EffectiveContextRequest) ([]handlers.EffectiveSettingContextView, error)
	BatchAdminAccountSettings(context.Context, int, []handlers.AdminSettingBatchEntry) ([]handlers.ExplicitSettingValueView, error)
}

func (reg *Registry) adminAccountSettingsMore() (adminAccountSettingsMore, *Problem) {
	svc, ok := reg.deps.AdminAccountSettings.(adminAccountSettingsMore)
	if !ok {
		return nil, unavailable("administrator settings")
	}
	return svc, nil
}

// AdminEffectiveSettingsTarget is whose settings an administrator resolves:
// the account alone, or one of its profiles with a device and client family.
// It takes as query parameters what the session operations read from the
// acting profile and the X-Silo-* headers.
type AdminEffectiveSettingsTarget struct {
	ProfileID    ID     `query:"profile_id" doc:"The account's profile to resolve for, under that profile's own access policy; absent resolves the account scope and the defaults only, under the account's own access policy" example:"p-owner"`
	DeviceID     string `query:"device_id" maxLength:"128" doc:"A registered device of the profile whose profile_device values take part; absent leaves that layer out. Needs profile_id" example:"tv-1"`
	ClientFamily string `query:"client_family" enum:"tv,mobile,tablet,desktop,web" doc:"The client family whose profile_client values take part; absent leaves that layer out" example:"tv"`
}

// AdminEffectiveSettingsInput is the listAdminUserEffectiveSettings request.
type AdminEffectiveSettingsInput struct {
	ID         ID       `path:"id" doc:"The account" example:"7"`
	Keys       []string `query:"keys,explode" maxItems:"200" doc:"The setting keys to resolve, one keys parameter per key; absent resolves every server-stored setting" example:"[\"ui.theme\"]"`
	LibraryIDs []ID     `query:"library_ids,explode" maxItems:"200" doc:"Libraries whose profile_library values take part, one library_ids parameter per id" example:"[\"3\"]"`
	SeriesIDs  []string `query:"series_ids,explode" maxItems:"200" doc:"Series whose profile_series values take part, one series_ids parameter per id" example:"[\"tv:12345\"]"`
	AdminEffectiveSettingsTarget
}

// AdminEffectiveSettingsBatchInput is the resolveAdminUserEffectiveSettings
// request.
type AdminEffectiveSettingsBatchInput struct {
	ID ID `path:"id" doc:"The account" example:"7"`
	AdminEffectiveSettingsTarget
	Body EffectiveSettingsBatch
}

// adminEffectiveQuery resolves the target an admin effective read names: the
// account with its own access scope, and when profile_id is present that
// profile with its scope (404 not_found when it is not on the account).
func (reg *Registry) adminEffectiveQuery(ctx context.Context, rawID ID, t AdminEffectiveSettingsTarget) (int, handlers.AdminEffectiveSettingsQuery, *Problem) {
	q := handlers.AdminEffectiveSettingsQuery{DeviceID: strings.TrimSpace(t.DeviceID), ClientFamily: t.ClientFamily}
	if t.ProfileID == "" {
		view, p := reg.adminTargetAccount(ctx, rawID, false)
		if p != nil {
			return 0, q, p
		}
		if q.DeviceID != "" {
			return 0, q, validationProblem("query.device_id", codeInvalid, "A device belongs to a profile; name the profile with profile_id.")
		}
		// The account's own policy (its access group and overrides) still
		// constrains values, as it does for a request that names no profile.
		scope, p := reg.adminResolveAccountScope(ctx, view.User.ID)
		if p != nil {
			return 0, q, p
		}
		q.Scope = &scope
		return view.User.ID, q, nil
	}
	target, p := reg.adminProfileTarget(ctx, rawID, string(t.ProfileID), adminTargetOptions{})
	if p != nil {
		return 0, q, p
	}
	q.ProfileID = target.ProfileID
	q.Scope = &target.Scope
	return target.UserID, q, nil
}

// The seam's names for the scope and client family members.
const (
	fieldScope        = "scope"
	fieldClientFamily = "client_family"
)

// adminEffectiveFieldLocations places the seam's rejected members where the
// admin effective operations declare them: query parameters, not headers.
var adminEffectiveFieldLocations = map[string]string{
	fieldClientFamily: locationQueryClientFamily,
	fieldLibraryID:    locationQueryLibraryIDs,
	fieldSeriesID:     locationQuerySeriesIDs,
}

func registerAdminAccountSettingsEffective(reg *Registry) {
	list := adminAccountOperation(http.MethodGet, "/{id}/settings/values/effective", "listAdminUserEffectiveSettings", false)
	list.Summary = "Resolve an account's effective settings."
	list.Description = "The value each setting resolves to for the account, or for one of its profiles, through the contract's resolution order (default, account, profile, profile_client, profile_device, profile_library, profile_series), with the profile's own access policy applied (constrained, constrained_by, permitted_values): the body listEffectiveSettings answers that profile. A layer takes part only when its identity is named: profile_id for the profile layers, device_id, client_family, library_ids and series_ids for theirs. Unlike listEffectiveSettings, an absent device is not refused; profile_device values then take no part. 404 not_found when the account does not exist, the profile is not on it, or the device is not registered to the profile."
	Register(reg, list, func(ctx context.Context, in *AdminEffectiveSettingsInput) (*EffectiveSettingCollectionOutput, error) {
		svc, p := reg.adminAccountSettingsMore()
		if p != nil {
			return nil, p
		}
		userID, q, p := reg.adminEffectiveQuery(ctx, in.ID, in.AdminEffectiveSettingsTarget)
		if p != nil {
			return nil, p
		}
		q.Keys, q.SeriesIDs = in.Keys, in.SeriesIDs
		for _, id := range in.LibraryIDs {
			n, err := intOfID(id)
			if err != nil || n <= 0 {
				return nil, validationProblem(locationQueryLibraryIDs, codeInvalid, "library_ids must name libraries by id")
			}
			q.LibraryIDs = append(q.LibraryIDs, n)
		}
		views, err := svc.ResolveAdminEffectiveSettings(ctx, userID, q)
		if err != nil {
			return nil, settingValueProblem(err, adminEffectiveFieldLocations)
		}
		items, p := effectiveSettingValuesOf(views)
		if p != nil {
			return nil, p
		}
		return &EffectiveSettingCollectionOutput{Body: EffectiveSettingCollection{
			Collection: NewCollection(items), Revision: reg.deps.AdminAccountSettings.ContractRevision(),
		}}, nil
	})

	batch := adminAccountOperation(http.MethodPost, "/{id}/settings/values/effective", "resolveAdminUserEffectiveSettings", false)
	batch.Summary = "Resolve an account's effective settings under several content contexts."
	batch.Description = "Takes the resolveEffectiveSettings body and answers its body, resolved for the account or the profile profile_id names, under that profile's own access policy, as listAdminUserEffectiveSettings does. A read: it changes nothing. 404 not_found when the account does not exist, the profile is not on it, or the device is not registered to the profile."
	// A read sent as POST for its body, as resolveEffectiveSettings is.
	batch.RetrySafety = RetrySafetyNaturalIdempotent
	batch.DemoRestricted = false
	Register(reg, batch, func(ctx context.Context, in *AdminEffectiveSettingsBatchInput) (*EffectiveSettingContextCollectionOutput, error) {
		svc, p := reg.adminAccountSettingsMore()
		if p != nil {
			return nil, p
		}
		userID, q, p := reg.adminEffectiveQuery(ctx, in.ID, in.AdminEffectiveSettingsTarget)
		if p != nil {
			return nil, p
		}
		q.Keys = in.Body.Keys
		views, err := svc.ResolveAdminEffectiveSettingContexts(ctx, userID, q, effectiveContextRequests(in.Body.Contexts))
		if err != nil {
			return nil, settingValueProblem(err, map[string]string{fieldKeys: locationBodyKeys, fieldClientFamily: locationQueryClientFamily})
		}
		items := make([]EffectiveSettingContext, 0, len(views))
		for _, v := range views {
			settings, p := effectiveSettingValuesOf(v.Settings)
			if p != nil {
				return nil, p
			}
			items = append(items, EffectiveSettingContext{ContextID: v.ContextID, Settings: settings})
		}
		return &EffectiveSettingContextCollectionOutput{Body: EffectiveSettingContextCollection{
			Collection: NewCollection(items), Revision: reg.deps.AdminAccountSettings.ContractRevision(),
		}}, nil
	})
}

// effectiveContextRequests converts a batch body's contexts for the seam,
// which accepts a numeric string library id, as resolveEffectiveSettings
// sends it.
func effectiveContextRequests(in []SettingContextRequest) []handlers.EffectiveContextRequest {
	out := make([]handlers.EffectiveContextRequest, 0, len(in))
	for _, c := range in {
		req := handlers.EffectiveContextRequest{ContextID: c.ContextID, SeriesID: c.SeriesID}
		if c.LibraryID != "" {
			raw, _ := json.Marshal(string(c.LibraryID))
			req.LibraryID = raw
		}
		out = append(out, req)
	}
	return out
}

// AdminSettingBatchEntry is one entry of an administrator settings batch: the
// identity setAdminUserSettingValue takes in its path and query, and either
// the value to store there or delete.
type AdminSettingBatchEntry struct {
	Key          string    `json:"key" required:"true" minLength:"1" maxLength:"128" doc:"The setting key, as defined in the settings contract" example:"ui.theme"`
	Scope        string    `json:"scope" required:"true" enum:"account,profile,profile_client,profile_device,profile_library,profile_series" doc:"The scope the value is stored at" example:"profile"`
	ProfileID    ID        `json:"profile_id,omitempty" doc:"The account's profile the value belongs to; required for every scope but account, and refused at account scope" example:"p-owner"`
	ClientFamily string    `json:"client_family,omitempty" enum:"tv,mobile,tablet,desktop,web" doc:"The client family of a profile_client value; required at that scope and refused at every other" example:"tv"`
	DeviceID     string    `json:"device_id,omitempty" maxLength:"128" doc:"The device of a profile_device value; required at that scope and refused at every other" example:"tv-1"`
	LibraryID    ID        `json:"library_id,omitempty" doc:"The library of a profile_library value; required at that scope and refused at every other" example:"3"`
	SeriesID     string    `json:"series_id,omitempty" maxLength:"128" doc:"The series of a profile_series value; required at that scope and refused at every other" example:"tv:12345"`
	Value        JSONValue `json:"value,omitempty" doc:"The value to store, validated and normalized against the key's value_schema; required unless delete is true, and absent when it is"`
	Delete       bool      `json:"delete,omitempty" doc:"true clears the value at this identity so it inherits again; clearing a value that is not stored changes nothing" example:"false"`
}

// AdminSettingBatch is the updateAdminUserSettingValues request body.
type AdminSettingBatch struct {
	Entries []AdminSettingBatchEntry `json:"entries" required:"true" minItems:"1" maxItems:"200" doc:"The values to store or clear, applied together or not at all; no two entries may change the same stored value"`
}

// AdminSettingBatchInput is the updateAdminUserSettingValues request.
type AdminSettingBatchInput struct {
	ID   ID `path:"id" doc:"The account" example:"7"`
	Body AdminSettingBatch
}

// adminBatchEntryFields are the seam's field names that are members of a
// batch entry, so a refusal locates at body.entries[i].<member>.
var adminBatchEntryFields = map[string]bool{
	fieldKey: true, fieldScope: true, "profile_id": true, fieldClientFamily: true, fieldDeviceID: true,
	fieldLibraryID: true, fieldSeriesID: true, "value": true,
}

// adminSettingBatchProblem renders the batch's refusal. A refused entry is a
// validation failure located at that entry, whatever status a single write of
// it would answer (an unknown key, profile or library included): the account
// the path names exists, and the entry is request input. Every member of the
// entry the seam refused gets its own error at body.entries[i].<member>.
func adminSettingBatchProblem(err error) *Problem {
	var entryErr *handlers.SettingBatchEntryError
	if errors.As(err, &entryErr) && entryErr.Err.Status < http.StatusInternalServerError {
		entry := "body.entries[" + strconv.Itoa(entryErr.Index) + "]"
		locate := func(field string) string {
			if adminBatchEntryFields[field] {
				return entry + "." + field
			}
			return entry
		}
		var members handlers.SettingMemberErrors
		if !errors.As(entryErr.Err, &members) {
			members = handlers.SettingMemberErrors{entryErr.Err}
		}
		return settingMemberProblem(members, locate)
	}
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotImplemented {
		return NewProblem(TypeCapabilityUnsupported, apiErr.Message)
	}
	return settingValueProblem(err, map[string]string{"entries": "body.entries"})
}

func registerAdminAccountSettingsBatch(reg *Registry) {
	op := adminAccountOperation(http.MethodPut, "/{id}/settings/values/batch", "updateAdminUserSettingValues", false)
	op.RetrySafety = RetrySafetyNaturalIdempotent
	op.Summary = "Store and clear several setting values on an account at once."
	op.Description = "Every entry is validated as setAdminUserSettingValue or deleteAdminUserSettingValue would validate it, then all are written in one transaction: a refused entry is 422 validation_failed located at body.entries[i], and nothing is written. Entries addressing a profile, library or setting that does not exist are refused the same way. Clearing a value that is not stored changes nothing, so the batch can be repeated. A store that cannot write the batch atomically answers 501 capability_unsupported instead of writing part of it. Answers each addressed value after the batch, in entry order, as listSettingValues reports a value." + adminSettingsOwnerRule
	op.Errors = append(op.Errors, http.StatusNotImplemented)
	Register(reg, op, func(ctx context.Context, in *AdminSettingBatchInput) (*SettingValueCollectionOutput, error) {
		svc, p := reg.adminAccountSettingsMore()
		if p != nil {
			return nil, p
		}
		userID, p := reg.adminAccountSettingTarget(ctx, in.ID, true)
		if p != nil {
			return nil, p
		}
		entries := make([]handlers.AdminSettingBatchEntry, 0, len(in.Body.Entries))
		for _, e := range in.Body.Entries {
			entries = append(entries, handlers.AdminSettingBatchEntry{
				Identity: handlers.SettingIdentityRequest{
					Key: e.Key, Scope: e.Scope, ProfileID: string(e.ProfileID), ClientFamily: e.ClientFamily,
					DeviceID: e.DeviceID, LibraryID: string(e.LibraryID), SeriesID: e.SeriesID,
				},
				Value:  json.RawMessage(e.Value),
				Delete: e.Delete,
			})
		}
		views, err := svc.BatchAdminAccountSettings(ctx, userID, entries)
		if err != nil {
			return nil, adminSettingBatchProblem(err)
		}
		items := make([]ExplicitSettingValue, 0, len(views))
		for _, v := range views {
			item, p := explicitSettingValueOf(v)
			if p != nil {
				return nil, p
			}
			items = append(items, item)
		}
		return &SettingValueCollectionOutput{Body: SettingValueCollection{
			Collection: NewCollection(items), Revision: reg.deps.AdminAccountSettings.ContractRevision(),
		}}, nil
	})
}

// AdminNavigationShortcutInput is the updateAdminUserProfileNavigationShortcut
// request.
type AdminNavigationShortcutInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	Body      NavigationShortcutMutation
}

func registerAdminProfileNavigationShortcut(reg *Registry) {
	shortcut := adminAccountOperation(http.MethodPut, adminProfilePath+"/settings/values/nav.shortcuts/item", "updateAdminUserProfileNavigationShortcut", false)
	shortcut.RetrySafety = RetrySafetyNaturalIdempotent
	shortcut.Summary = "Add or remove one navigation shortcut of a profile."
	shortcut.Description = "Takes the updateNavigationShortcut body and applies it to the profile's nav.shortcuts document with the same compare-and-set loop, answering the stored document. 404 not_found when the profile does not belong to the account. 409 conflict, safe to retry, when concurrent shortcut updates exhaust the loop." + adminSettingsOwnerRule
	shortcut.Errors = append(shortcut.Errors, http.StatusConflict)
	shortcut.Responses = map[string]*huma.Response{
		strconv.Itoa(http.StatusConflict): {Description: navigationShortcutConflictDescription},
	}
	Register(reg, shortcut, func(ctx context.Context, in *AdminNavigationShortcutInput) (*SettingValueOutput, error) {
		if reg.deps.SettingValues == nil {
			return nil, unavailable("setting values")
		}
		target, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{Write: true})
		if p != nil {
			return nil, p
		}
		view, err := reg.deps.SettingValues.SetNavigationShortcut(ctx, target.UserID, target.ProfileID, json.RawMessage(in.Body.Item), in.Body.Present)
		if err != nil {
			return nil, settingValueProblem(err, nil)
		}
		body, p := settingValueOf(view)
		if p != nil {
			return nil, p
		}
		return &SettingValueOutput{Body: body}, nil
	})
}

func explicitSettingValueOf(v handlers.ExplicitSettingValueView) (ExplicitSettingValue, *Problem) {
	updatedAt, p := storedInstant(v.UpdatedAt)
	if p != nil {
		return ExplicitSettingValue{}, p
	}
	return ExplicitSettingValue{
		Key: v.Key, Scope: v.Scope, ProfileID: ID(v.ProfileID), ClientFamily: v.ClientFamily, DeviceID: v.DeviceID,
		LibraryID: optionalIntID(v.LibraryID), SeriesID: v.SeriesID, IsSet: v.IsSet, Value: JSONValue(v.Value),
		Revision: v.Revision, UpdatedAt: updatedAt,
	}, nil
}

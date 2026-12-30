package apiv2

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The profile sections domain: the acting profile's customization of the
// home and library pages (hidden, reordered, and profile-built rows). Every
// operation acts on one override set, addressed by scope and, for a library
// page, library_id, the same way on GET, PUT and DELETE. v1 answered the read
// in PascalCase and took the write in snake_case; v2 is snake_case on both.

// SectionConfig is a recipe's configuration document. Its keys are fixed by
// the recipe named in section_type, not by this contract. Presence carries
// meaning: a nil map is an absent member (no config saved, so the section's
// own config applies) and an empty non-nil map is an explicitly empty one,
// so every member of this type is tagged omitzero, never omitempty, which
// would drop {} on the read and let a full-replacement PUT lose it.
type SectionConfig map[string]any

// Schema declares the config as a named extension bag.
func (SectionConfig) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{
		Type:                 "object",
		Description:          "A recipe's configuration document; its keys are fixed by the recipe named in section_type. When getHomeCapabilities reports library_choice, a Home section of titles also takes library_choice, {\"mode\": \"all\" | \"except\" | \"only\", \"library_ids\": [integer]}, which replaces any library filter the config holds. Mode all takes no library_ids; except and only need 1 to 512 different positive ones.",
		AdditionalProperties: true,
		Extensions:           map[string]any{extExtensionBag: "section-config"},
	}
}

// SectionOverride is one saved customization: of an admin section
// (section_id set) or a profile-built section (section_id empty, the recipe
// in user_section_type).
type SectionOverride struct {
	ID              string          `json:"id" doc:"The override's identifier; empty when the client saved none" example:"c6b0f2a8-1a3e-4d55-9a6f-0b7e6c1d2f30"`
	SectionID       string          `json:"section_id" doc:"The admin section this customizes; empty for a profile-built section" example:"s-continue-watching"`
	Position        *int            `json:"position" nullable:"true" doc:"Position override; null keeps the admin order" example:"2"`
	Hidden          bool            `json:"hidden" example:"false"`
	Removed         bool            `json:"removed" doc:"Removed from the page by the profile" example:"false"`
	SectionType     string          `json:"section_type" doc:"Legacy recipe name; empty when unset" example:"recently_added"`
	Title           string          `json:"title" doc:"Title override; empty keeps the admin title" example:"New this week"`
	Featured        *bool           `json:"featured" nullable:"true" doc:"Featured override; null keeps the admin value" example:"false"`
	ItemLimit       *int            `json:"item_limit" nullable:"true" doc:"Item-limit override; null keeps the admin value" example:"20"`
	Config          SectionConfig   `json:"config,omitzero" doc:"Legacy config override; absent when the profile saved none (the section's own config applies), {} when it saved an empty one"`
	IsUserAdded     bool            `json:"is_user_added" doc:"A profile-built section rather than a customization of an admin one" example:"false"`
	UserSectionType string          `json:"user_section_type" doc:"Recipe of a profile-built section; empty otherwise" example:"hidden_gems"`
	UserConfig      SectionConfig   `json:"user_config,omitzero" doc:"Config of a profile-built section; absent when the profile saved none (config applies), {} when it saved an empty one"`
	UserTitle       string          `json:"user_title" doc:"Title of a profile-built section; empty otherwise" example:"Hidden gems"`
	CreatedAt       NullableInstant `json:"created_at" doc:"When the row was saved; null when the store did not record it" example:"2026-01-02T03:04:05.000Z"`
	UpdatedAt       NullableInstant `json:"updated_at" doc:"When the row was last saved; null when the store did not record it" example:"2026-01-02T03:04:05.000Z"`
}

// SectionOverrideCollection is the listProfileSectionOverrides envelope: one
// page's override set, bounded by the page's sections, so not paginated.
type SectionOverrideCollection struct {
	Collection[SectionOverride]
}

// SectionOverrideCollectionOutput is the listProfileSectionOverrides response.
type SectionOverrideCollectionOutput struct {
	Body SectionOverrideCollection
}

// SectionOverrideWrite is one override as the client saves it. Omitted
// members take v1's defaults (false, empty, no override); position, featured
// and item_limit also admit null as "no override".
type SectionOverrideWrite struct {
	ID              *string       `json:"id,omitempty" nullable:"false" maxLength:"128" doc:"Client-chosen identifier; a UUID by convention" example:"c6b0f2a8-1a3e-4d55-9a6f-0b7e6c1d2f30"`
	SectionID       *string       `json:"section_id,omitempty" nullable:"false" maxLength:"128" doc:"The admin section to customize; omitted or empty for a profile-built section" example:"s-continue-watching"`
	Position        *int          `json:"position,omitempty" nullable:"true" minimum:"0" doc:"Position override; null or omitted keeps the admin order" example:"2"`
	Hidden          *bool         `json:"hidden,omitempty" nullable:"false" example:"false"`
	Removed         *bool         `json:"removed,omitempty" nullable:"false" example:"false"`
	SectionType     *string       `json:"section_type,omitempty" nullable:"false" maxLength:"64" doc:"Legacy recipe name; user_section_type is preferred for a profile-built section" example:"recently_added"`
	Title           *string       `json:"title,omitempty" nullable:"false" maxLength:"200" doc:"Title override; empty keeps the admin title" example:"New this week"`
	Featured        *bool         `json:"featured,omitempty" nullable:"true" doc:"Featured override; null or omitted keeps the admin value" example:"false"`
	ItemLimit       *int          `json:"item_limit,omitempty" nullable:"true" minimum:"1" maximum:"500" doc:"Item-limit override; null or omitted keeps the admin value" example:"20"`
	Config          SectionConfig `json:"config,omitzero" doc:"Legacy config override; {} saves an explicitly empty one, omitted saves none. An override of an admin section holding only library_choice changes the section's libraries and keeps the rest of its config; any other replaces the config whole. Validated by the recipe on a profile-built section"`
	IsUserAdded     *bool         `json:"is_user_added,omitempty" nullable:"false" doc:"A profile-built section; an empty section_id implies it" example:"false"`
	UserSectionType *string       `json:"user_section_type,omitempty" nullable:"false" maxLength:"64" doc:"Recipe of a profile-built section; must be registered on this server" example:"hidden_gems"`
	UserConfig      SectionConfig `json:"user_config,omitzero" doc:"Config of a profile-built section; {} saves an explicitly empty one, omitted saves none. Validated by the recipe"`
	UserTitle       *string       `json:"user_title,omitempty" nullable:"false" maxLength:"200" example:"Hidden gems"`
}

// SectionOverrideSet is the replaceProfileSectionOverrides body: the override
// set for the addressed page. Without listed_ids it is the whole set and an
// empty array clears it; with listed_ids it replaces only the rows the editor
// listed and the rows it names.
type SectionOverrideSet struct {
	Overrides []SectionOverrideWrite `json:"overrides" doc:"The page's override set. Without listed_ids it is the complete set and replaces what was saved; with listed_ids it replaces only the saved overrides of the listed rows and of the rows it names, and every other saved override stays" maxItems:"500"`
	ListedIDs []string               `json:"listed_ids,omitempty" nullable:"false" maxItems:"5000" maxLength:"128" doc:"The id of every row the editor showed (an admin row's section id, a profile-built row's override id) plus every profile-built row it deleted. A save that lists them keeps the saved override of every row it neither lists nor names, so a row the editor could not see survives. Absent: the save replaces the whole page. A save that would keep rows and exceed 500 entries after the merge is refused with out_of_range, and a write that reuses the id of a row the save keeps is refused with duplicate. A listed id that names both an admin section the profile may see (on the admin route, any section on the page) and a profile-built row on the page is refused with duplicate at listed_ids, and in a save with listed_ids a profile-built row with no id is refused with required" example:"[\"s-continue-watching\",\"c6b0f2a8-1a3e-4d55-9a6f-0b7e6c1d2f30\"]"`
}

// SectionOverridesScopeInput addresses one override set.
type SectionOverridesScopeInput struct {
	Scope     string `query:"scope" enum:"home,library" default:"home" doc:"The page the overrides apply to" example:"home"`
	LibraryID ID     `query:"library_id" doc:"The library; required when scope is library and refused otherwise" example:"1"`
}

// SectionOverridesReplaceInput is the replaceProfileSectionOverrides request.
type SectionOverridesReplaceInput struct {
	SectionOverridesScopeInput
	Body SectionOverrideSet
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// ProfileSectionSetting is one row of the page as the profile sees it in
// the customization screen: the admin definition with the profile's
// overrides applied.
type ProfileSectionSetting struct {
	ID           string `json:"id" example:"s-continue-watching"`
	SectionType  string `json:"section_type" doc:"The recipe; the set is extensible" example:"continue_watching"`
	Title        string `json:"title" doc:"The title this profile sees: its own title override, or the administrator's title" example:"Continue Watching"`
	DefaultTitle string `json:"default_title" doc:"The administrator's title for this row; title shows it unless the profile saved a title override. Empty for a section the profile built" example:"Continue Watching"`
	// DefaultTitleKey and DefaultTitleArgs describe DefaultTitle as
	// SectionTitleKey describes Title.
	DefaultTitleKey  string                       `json:"default_title_key,omitempty" doc:"Key of the shared translation catalog message whose English is default_title, under the same rules as title_key: present only while default_title is the server's own text, and absent when an administrator typed it" example:"home.section.continueWatching"`
	DefaultTitleArgs map[string]string            `json:"default_title_args,omitempty" doc:"Values of the default_title_key message's placeholders by name; present only with default_title_key, and absent when the message has none" example:"{\"library\":\"Movies\"}"`
	Featured         bool                         `json:"featured" example:"false"`
	ItemLimit        int                          `json:"item_limit" example:"20"`
	Hidden           bool                         `json:"hidden" doc:"Hidden by the profile" example:"false"`
	IsCustom         bool                         `json:"is_custom" doc:"Built by the profile rather than defined by an administrator" example:"false"`
	Customized       bool                         `json:"customized" doc:"An admin section the profile has changed" example:"true"`
	Locked           bool                         `json:"locked,omitempty" doc:"Whether the profile's changes to this admin section keep the administrator's later edits of it away: any change but a move locks it, and undoing every change unlocks it. A locked section shows the administrator's version from when it was locked, with the profile's changes, and default_title is that version's title. A section whose locked version is limited to libraries the profile can no longer open is not on the page; it is listed with the administrator's current version, while that is within reach, so it can be unlocked. Saving it with only id, section_id and position unlocks it. A section the profile only moved is customized but not locked, and one the profile built is never locked. Absent when false" example:"false"`
	ServerVersion    *ProfileSectionServerVersion `json:"server_version,omitempty" doc:"For a locked section, what unlocking it would show: the administrator's current version, or the frozen one while the profile's updates are off. Absent when the section is not locked, and when the profile may not see that version"`
	Position         int                          `json:"position" example:"0"`
	Config           SectionConfig                `json:"config,omitzero" doc:"The recipe's effective config; absent when none, {} when explicitly empty"`
	SectionTitleKey
}

// ProfileSectionServerVersion is the administrator's version of a section the
// profile locked.
type ProfileSectionServerVersion struct {
	SectionType string        `json:"section_type" doc:"The recipe, which config belongs to; it differs from the locked section's when the administrator changed the section's kind. The set is extensible" example:"continue_watching"`
	Title       string        `json:"title" example:"Continue Watching"`
	Featured    bool          `json:"featured" doc:"Whether the section would be the page's hero" example:"false"`
	ItemLimit   int           `json:"item_limit" example:"20"`
	Config      SectionConfig `json:"config,omitzero" doc:"The administrator's config; absent when none, {} when explicitly empty"`
	SectionTitleKey
}

// ProfileSectionSettingCollection is the getProfileSectionSettings envelope.
type ProfileSectionSettingCollection struct {
	Collection[ProfileSectionSetting]
}

// ProfileSectionSettingCollectionOutput is the getProfileSectionSettings response.
type ProfileSectionSettingCollectionOutput struct {
	Body ProfileSectionSettingCollection
}

// ProfileSectionFlags is what this server lets profiles do to their pages.
type ProfileSectionFlags struct {
	AllowProfileCustomSections bool `json:"allow_profile_custom_sections" doc:"Deprecated; always true. Profiles may always add rule rows (custom_filter). Whether a profile that is not an admin may add a new row of a recipe is that recipe's admin_only in listSectionRecipes; follow it instead of this flag. Kept for clients that still read it." example:"true" deprecated:"true"`
	HomeLayoutBaseline         bool `json:"home_layout_baseline" doc:"True when this server serves getProfileSectionBaseline, so a home layout export can record the server's rows and an import on this server can offer to hide rows added since." example:"true"`
	ScopedOverrideReplace      bool `json:"scoped_override_replace" doc:"Always true. This server accepts listed_ids on replaceProfileSectionOverrides and replaceAdminUserProfileSectionOverrides, which replaces only the listed and named rows." example:"true"`
	SectionUpdates             bool `json:"section_updates,omitempty" doc:"Always true; absent on a server without it. This server locks an admin section a profile changes, reports it as locked on getProfileSectionSettings and getAdminUserProfileSectionSettings, and serves getProfileSectionUpdates and setProfileSectionUpdates." example:"true"`
}

// ProfileSectionFlagsOutput is the getProfileSectionFlags response.
type ProfileSectionFlagsOutput struct {
	Body ProfileSectionFlags
}

// ProfileSectionBaselineRow is one active, pre-override server section visible
// to the acting profile on the addressed page.
type ProfileSectionBaselineRow struct {
	ID          string `json:"id" example:"s-continue-watching"`
	SectionType string `json:"section_type" doc:"The recipe; the set is extensible" example:"continue_watching"`
	Title       string `json:"title" doc:"The server's title for this row before any profile overrides" example:"Continue Watching"`
	Token       string `json:"token" doc:"Opaque server-keyed token identifying this server section on this page for the acting profile, for layout export and import comparisons" example:"m3s9R1pQv8fK2nL7wX4yZA"`
	SectionTitleKey
}

// ProfileSectionBaseline describes one page's server-defined rows before
// profile overrides are applied, for home layout export snapshots and import
// previews.
type ProfileSectionBaseline struct {
	SectionTokens   []string                    `json:"section_tokens" doc:"Opaque server-keyed tokens, bound to the acting profile, for every server section on this page in a library the profile is allowed (enabled, disabled, or fallback defaults when no stored row is enabled; while updates are off, the sections of the page the profile kept), sorted deterministically. Rows tied to libraries the profile isn't allowed are left out."`
	VisibleSections []ProfileSectionBaselineRow `json:"visible_sections" doc:"Pre-override active server sections, or those of the page the profile kept while updates are off, that the acting profile's access policy permits, in display order"`
}

// ProfileSectionBaselineOutput is the getProfileSectionBaseline response.
type ProfileSectionBaselineOutput struct {
	Body ProfileSectionBaseline
}

const (
	locationScope     = "query.scope"
	locationLibraryID = "query.library_id"
	locationOverrides = locationBody + ".overrides"
	locationListedIDs = locationBody + ".listed_ids"
)

// The two page scopes an override set can address.
const (
	scopeHome    = "home"
	scopeLibrary = "library"
)

// sectionOverrideWriteNullable names the override members whose null means
// "no override"; null on any other member is a type failure.
var sectionOverrideWriteNullable = map[string]bool{"position": true, "featured": true, "item_limit": true}

func registerProfileSections(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profile/sections", "listProfileSectionOverrides", "profile_sections",
			"List the acting profile's saved section overrides for one page."),
		Class:         ClassProfileScoped,
		ServiceBacked: true,
		Origins:       grantedHomeRead,
	}, reg.listProfileSectionOverrides)

	replace := humaOp(http.MethodPut, Prefix+"/profile/sections", "replaceProfileSectionOverrides", "profile_sections",
		"Replace the acting profile's section overrides for one page.")
	// A profile that is not an admin adding a new section of an admin-only
	// recipe (Editor's picks) is refused with 403 custom_disabled, as on v1;
	// the status is this operation's own, not one the class implies.
	replace.Errors = []int{http.StatusForbidden}
	Register(reg, Operation{
		Operation:      replace,
		Class:          ClassProfileScoped,
		DemoRestricted: isMutatingMethod(replace.Method),
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Origins:        grantedRefusedOtherDevicesShow,
	}, reg.replaceProfileSectionOverrides)

	Register(reg, Operation{
		Operation: humaOp(http.MethodDelete, Prefix+"/profile/sections", "resetProfileSectionOverrides", "profile_sections",
			"Delete the acting profile's section overrides for one page. The page then shows the server's current rows, or the ones the profile kept while updates are off."),
		Class:          ClassProfileScoped,
		DemoRestricted: true,
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Origins:        grantedRefusedOtherDevicesShow,
	}, reg.resetProfileSectionOverrides)

	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profile/sections/settings", "getProfileSectionSettings", "profile_sections",
			"Get one page's sections as the acting profile sees them, with its overrides applied."),
		Class:         ClassProfileScoped,
		ServiceBacked: true,
		Origins:       grantedHomeRead,
	}, reg.getProfileSectionSettings)

	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profile/sections/baseline", "getProfileSectionBaseline", "profile_sections",
			"Get one page's pre-override server section baseline for home layout export and import."),
		Class:         ClassProfileScoped,
		ServiceBacked: true,
		Origins:       grantedHomeRead,
	}, reg.getProfileSectionBaseline)

	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profile/sections/flags", "getProfileSectionFlags", "profile_sections",
			"Get what this server lets profiles do to their pages."),
		Class:   ClassProfileScoped,
		Origins: grantedHomeRead,
	}, reg.getProfileSectionFlags)

	reg.registerProfileSectionUpdates()
}

// overridesQuery reduces the addressed page to the store's key: scope and
// library_id agree (v1 stored whatever it was sent), and the library id is
// in its canonical form.
func overridesQuery(ctx context.Context, in SectionOverridesScopeInput) (handlers.SectionOverridesQuery, *int, *Problem) {
	claims := claimsFrom(ctx)
	if claims == nil {
		return handlers.SectionOverridesQuery{}, nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	return pageOverridesQuery(claims.UserID, profileFrom(ctx), in)
}

// pageOverridesQuery addresses one page of the given profile; see
// overridesQuery.
func pageOverridesQuery(userID int, profileID string, in SectionOverridesScopeInput) (handlers.SectionOverridesQuery, *int, *Problem) {
	q := handlers.SectionOverridesQuery{UserID: userID, ProfileID: profileID, Scope: in.Scope}
	var libraryID *int
	switch {
	case in.Scope == scopeLibrary && in.LibraryID == "":
		return q, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationLibraryID, Code: codeRequired, Detail: "library_id is required for library sections"})
	case in.Scope == scopeHome && in.LibraryID != "":
		return q, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationLibraryID, Code: codeInvalid, Detail: "library_id must not be set for home sections"})
	case in.LibraryID != "":
		n, err := intOfID(in.LibraryID)
		if err != nil || n <= 0 {
			return q, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationLibraryID, Code: codeInvalid, Detail: detailLibraryIDInvalid})
		}
		libraryID = &n
		q.LibraryID = strconv.Itoa(n)
	}
	return q, libraryID, nil
}

// listProfileSectionOverrides answers from the same read v1 GET
// /profile/sections uses.
func (reg *Registry) listProfileSectionOverrides(ctx context.Context, in *SectionOverridesScopeInput) (*SectionOverrideCollectionOutput, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	q, _, p := overridesQuery(ctx, *in)
	if p != nil {
		return nil, p
	}
	rows, err := reg.deps.ProfileSections.ListProfileOverrides(ctx, q)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return sectionOverrideCollectionOf(rows)
}

func sectionOverrideCollectionOf(rows []userstore.SectionOverride) (*SectionOverrideCollectionOutput, error) {
	items := make([]SectionOverride, 0, len(rows))
	for _, row := range rows {
		item, p := sectionOverrideOf(row)
		if p != nil {
			return nil, p
		}
		items = append(items, item)
	}
	return &SectionOverrideCollectionOutput{Body: SectionOverrideCollection{Collection: NewCollection(items)}}, nil
}

// replaceProfileSectionOverrides runs the same recipe gate and write v1 PUT
// /profile/sections does.
func (reg *Registry) replaceProfileSectionOverrides(ctx context.Context, in *SectionOverridesReplaceInput) (*struct{}, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	q, _, p := overridesQuery(ctx, in.SectionOverridesScopeInput)
	if p != nil {
		return nil, p
	}
	writes, p := sectionOverrideWritesOf(in)
	if p != nil {
		return nil, p
	}
	if err := reg.deps.ProfileSections.SaveProfileOverrides(ctx, q, in.Body.ListedIDs, writes); err != nil {
		return nil, sectionProblem(err)
	}
	return nil, nil
}

// sectionOverrideWritesOf lowers a replacement override set onto the v1
// member shape after the omitted-versus-null checks. A scoped save (listed_ids
// present, even empty) refuses a profile-built row with no id: the store would
// give it a new id, so replaying a save whose response was lost would add a
// second row. A whole-page save replaces the page, so it keeps generating ids.
func sectionOverrideWritesOf(in *SectionOverridesReplaceInput) ([]handlers.SectionOverrideWrite, *Problem) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if p := rejectOverrideNulls(in.RawBody); p != nil {
		return nil, p
	}
	writes := make([]handlers.SectionOverrideWrite, 0, len(in.Body.Overrides))
	for i, o := range in.Body.Overrides {
		w, p := o.toWrite(i)
		if p != nil {
			return nil, p
		}
		if in.Body.ListedIDs != nil && w.SectionID == "" && w.ID == "" {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationOverrides + "[" + strconv.Itoa(i) + "].id", Code: codeRequired, Detail: "a profile-built row in a save with listed_ids needs an id"})
		}
		writes = append(writes, w)
	}
	return writes, nil
}

// resetProfileSectionOverrides runs the same delete v1 DELETE
// /profile/sections/reset does.
func (reg *Registry) resetProfileSectionOverrides(ctx context.Context, in *SectionOverridesScopeInput) (*struct{}, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	q, _, p := overridesQuery(ctx, *in)
	if p != nil {
		return nil, p
	}
	if err := reg.deps.ProfileSections.ResetProfileOverrides(ctx, q); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

// getProfileSectionSettings answers from the same resolution v1 GET
// /profile/sections/settings uses, including its viewer-access filter.
func (reg *Registry) getProfileSectionSettings(ctx context.Context, in *SectionOverridesScopeInput) (*ProfileSectionSettingCollectionOutput, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	q, libraryID, p := overridesQuery(ctx, *in)
	if p != nil {
		return nil, p
	}
	// The filter's device id only scopes device settings, which this read
	// has none of; the library and rating limits come from the viewer scope.
	resolved, err := reg.deps.ProfileSections.ResolveProfileSectionSettings(ctx, q.UserID, q.ProfileID, q.Scope, libraryID, handlers.AccessFilterFromContext(ctx, ""))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return profileSectionSettingsOf(resolved)
}

func profileSectionSettingsOf(resolved []sections.ResolvedSection) (*ProfileSectionSettingCollectionOutput, error) {
	items := make([]ProfileSectionSetting, 0, len(resolved))
	for _, s := range resolved {
		config, p := sectionConfigOf(string(s.Config))
		if p != nil {
			return nil, p
		}
		var serverVersion *ProfileSectionServerVersion
		if v := s.ServerVersion; v != nil {
			serverConfig, p := sectionConfigOf(string(v.Config))
			if p != nil {
				return nil, p
			}
			serverVersion = &ProfileSectionServerVersion{SectionType: string(v.SectionType), Title: v.Title, Featured: v.Featured, ItemLimit: v.ItemLimit,
				Config: serverConfig, SectionTitleKey: sectionTitleKeyOf(v.TitleKey, v.TitleArgs)}
		}
		defaultKey := sectionTitleKeyOf(s.DefaultTitleKey, s.DefaultTitleArgs)
		items = append(items, ProfileSectionSetting{
			ID:               s.ID,
			SectionType:      string(s.SectionType),
			Title:            s.Title,
			DefaultTitle:     s.DefaultTitle,
			DefaultTitleKey:  defaultKey.TitleKey,
			DefaultTitleArgs: defaultKey.TitleArgs,
			Featured:         s.Featured,
			ItemLimit:        s.ItemLimit,
			Hidden:           s.Hidden,
			IsCustom:         s.IsCustom,
			Customized:       s.Customized,
			Locked:           s.Locked,
			ServerVersion:    serverVersion,
			Position:         s.Position,
			Config:           config,
			// Describes title: absent under a title override of the profile's own.
			SectionTitleKey: sectionTitleKeyOf(s.TitleKey, s.TitleArgs),
		})
	}
	return &ProfileSectionSettingCollectionOutput{Body: ProfileSectionSettingCollection{Collection: NewCollection(items)}}, nil
}

// getProfileSectionFlags answers what v1 GET /profile/sections/flags does:
// profiles may always add rule rows, so that flag is always true. It also
// reports whether this server can serve getProfileSectionBaseline.
func (reg *Registry) getProfileSectionFlags(context.Context, *struct{}) (*ProfileSectionFlagsOutput, error) {
	return &ProfileSectionFlagsOutput{Body: ProfileSectionFlags{
		AllowProfileCustomSections: true,
		HomeLayoutBaseline:         reg.deps.ProfileSections != nil && len(reg.deps.CursorSecret) > 0,
		ScopedOverrideReplace:      true,
		SectionUpdates:             true,
	}}, nil
}

// getProfileSectionBaseline returns one page's pre-override server section
// baseline: opaque HMAC tokens for the server rows the profile may see, plus the
// pre-override active rows visible to the acting profile.
func (reg *Registry) getProfileSectionBaseline(ctx context.Context, in *SectionOverridesScopeInput) (*ProfileSectionBaselineOutput, error) {
	if reg.deps.ProfileSections == nil {
		return nil, unavailable("section")
	}
	if len(reg.deps.CursorSecret) == 0 {
		return nil, NewProblem(TypeDependencyUnavailable, "Layout baseline signing is not configured.")
	}
	q, libraryID, p := overridesQuery(ctx, *in)
	if p != nil {
		return nil, p
	}
	baseline, err := reg.deps.ProfileSections.GetProfileSectionBaseline(ctx, q.UserID, q.ProfileID, q.Scope, libraryID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &ProfileSectionBaselineOutput{
		Body: profileSectionBaselineOf(reg.deps.CursorSecret, q.ProfileID, q.Scope, q.LibraryID, baseline),
	}, nil
}

func profileSectionBaselineOf(secret []byte, profileID, scope, libraryID string, baseline handlers.ProfileSectionBaseline) ProfileSectionBaseline {
	tokens := baselineTokensOf(secret, profileID, scope, libraryID, baseline.SectionIDs)
	visible := make([]ProfileSectionBaselineRow, 0, len(baseline.VisibleSections))
	for _, s := range baseline.VisibleSections {
		visible = append(visible, ProfileSectionBaselineRow{
			ID:              s.ID,
			SectionType:     string(s.SectionType),
			Title:           s.Title,
			Token:           baselineSectionToken(secret, profileID, scope, libraryID, s.ID),
			SectionTitleKey: sectionTitleKeyOf(s.TitleKey, s.TitleArgs),
		})
	}
	return ProfileSectionBaseline{
		SectionTokens:   tokens,
		VisibleSections: visible,
	}
}

func baselineTokensOf(secret []byte, profileID, scope, libraryID string, ids []string) []string {
	tokens := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		tokens = append(tokens, baselineSectionToken(secret, profileID, scope, libraryID, id))
	}
	sort.Strings(tokens)
	return tokens
}

// baselineSectionToken binds a row to the profile that reads it, so an export
// from another profile matches nothing: what that profile could see says
// nothing about which rows are new to this one.
func baselineSectionToken(secret []byte, profileID, scope, libraryID, sectionID string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("home-layout-baseline\x00"))
	mac.Write([]byte(profileID))
	mac.Write([]byte{0})
	mac.Write([]byte(scope))
	mac.Write([]byte{0})
	mac.Write([]byte(libraryID))
	mac.Write([]byte{0})
	mac.Write([]byte(sectionID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// sectionProblem maps the v1 decision onto problem types: a row naming a
// collection the profile cannot see, or a collection reference that is not a
// string, is a validation failure at that reference, a rejected recipe or
// config is a validation failure at the override set, a scoped save the
// merge refused reports its own code there, a listed id that names both an
// admin section and a profile-built row is a duplicate at listed_ids, and the
// custom-sections refusal keeps its 403. The messages name no rejected value.
func sectionProblem(err error) *Problem {
	if refErr, ok := errors.AsType[*handlers.SectionCollectionRefError](err); ok {
		return sectionCollectionRefProblem(locationOverrides+"["+strconv.Itoa(refErr.Index)+"].", refErr)
	}
	apiErr, ok := err.(*handlers.APIError) //nolint:errorlint // SaveProfileOverrides returns the value directly
	if !ok {
		return serviceProblem(err)
	}
	switch {
	case apiErr.Code == "override_id_in_use":
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationOverrides, Code: codeDuplicate, Detail: apiErr.Message})
	case apiErr.Code == "listed_id_collision":
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationListedIDs, Code: codeDuplicate, Detail: apiErr.Message})
	case apiErr.Code == "override_limit":
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationOverrides, Code: codeOutOfRange, Detail: apiErr.Message})
	case apiErr.Status == http.StatusBadRequest:
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationOverrides, Code: codeInvalid, Detail: apiErr.Message})
	case apiErr.Code == customSectionsDisabledCode:
		return adminOnlySectionProblem()
	}
	return serviceProblem(err)
}

// customSectionsDisabledCode is the handlers code of the refusal of a new
// row of an admin-only recipe on an account that is not an admin.
const customSectionsDisabledCode = "custom_disabled"

// adminOnlySectionProblem refuses a new row of an admin-only recipe on an
// account that is not an admin. v1 keeps the message from when a server
// setting decided this.
func adminOnlySectionProblem() *Problem {
	return NewProblem(TypePermissionDenied, "Only an admin can add an Editor's picks row.")
}

// sectionCollectionRefProblem is the validation failure for a collection
// reference a section row may not hold, at prefix followed by the reference's
// member path.
func sectionCollectionRefProblem(prefix string, refErr *handlers.SectionCollectionRefError) *Problem {
	field := ProblemError{Location: prefix + refErr.Member, Code: codeInvalid, Detail: "no collection the profile can see has this id"}
	if refErr.WrongType {
		field.Code, field.Detail = codeInvalidType, "a collection id is a string"
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(field)
}

// rejectOverrideNulls is the omitted-versus-null rule for the members of
// each override: the framework treats null on an optional member as absent,
// and only position, featured and item_limit admit that reading.
func rejectOverrideNulls(raw []byte) *Problem {
	var body struct {
		Overrides []map[string]json.RawMessage `json:"overrides"`
	}
	_ = json.Unmarshal(raw, &body)
	var errs []ProblemError
	for i, members := range body.Overrides {
		for name, v := range members {
			if bytes.Equal(bytes.TrimSpace(v), jsonNull) && !sectionOverrideWriteNullable[name] {
				errs = append(errs, ProblemError{Location: locationOverrides + "[" + strconv.Itoa(i) + "]." + name, Code: codeInvalidType, Detail: "null is not a value for this member; omit it"})
			}
		}
	}
	if len(errs) == 0 {
		return nil
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Location < errs[j].Location })
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(errs...)
}

// toWrite lowers one override onto the v1 member shape, where an omitted
// member is the zero value v1 decodes for an absent one.
func (o SectionOverrideWrite) toWrite(index int) (handlers.SectionOverrideWrite, *Problem) {
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	flag := func(p *bool) bool { return p != nil && *p }
	config, p := rawConfigOf(o.Config, index, "config")
	if p != nil {
		return handlers.SectionOverrideWrite{}, p
	}
	userConfig, p := rawConfigOf(o.UserConfig, index, "user_config")
	if p != nil {
		return handlers.SectionOverrideWrite{}, p
	}
	return handlers.SectionOverrideWrite{
		ID:              str(o.ID),
		SectionID:       str(o.SectionID),
		Position:        o.Position,
		Hidden:          flag(o.Hidden),
		Removed:         flag(o.Removed),
		SectionType:     str(o.SectionType),
		Title:           str(o.Title),
		Featured:        o.Featured,
		ItemLimit:       o.ItemLimit,
		Config:          config,
		IsUserAdded:     flag(o.IsUserAdded),
		UserSectionType: str(o.UserSectionType),
		UserConfig:      userConfig,
		UserTitle:       str(o.UserTitle),
	}, nil
}

// rawConfigOf re-encodes a config document for the v1 member, where an
// absent one is empty and {} is stored as sent, so v1's recipe gate
// validates an explicitly empty user_config instead of falling back to the
// legacy config.
func rawConfigOf(c SectionConfig, index int, member string) (json.RawMessage, *Problem) {
	if c == nil {
		return nil, nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationOverrides + "[" + strconv.Itoa(index) + "]." + member, Code: codeInvalid, Detail: "expected a JSON object"})
	}
	return raw, nil
}

// sectionConfigOf decodes a stored config document. The store holds what a
// client sent through the recipe gate, so a document that is not an object
// is a server defect, never a client one. An empty string is absent (nil);
// a stored {} decodes to an empty non-nil map and stays present on the wire.
func sectionConfigOf(stored string) (SectionConfig, *Problem) {
	if stored == "" {
		return nil, nil
	}
	var config SectionConfig
	if err := json.Unmarshal([]byte(stored), &config); err != nil {
		return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	return config, nil
}

// storeNullableInstant is storeInstant for a timestamp the store may not
// have recorded.
func storeNullableInstant(raw string) (NullableInstant, *Problem) {
	if raw == "" {
		return NullableInstant{}, nil
	}
	t, p := storeInstant(raw)
	if p != nil {
		return NullableInstant{}, p
	}
	return NullableInstant{Valid: true, Time: t}, nil
}

func sectionOverrideOf(row userstore.SectionOverride) (SectionOverride, *Problem) {
	config, p := sectionConfigOf(row.Config)
	if p != nil {
		return SectionOverride{}, p
	}
	userConfig, p := sectionConfigOf(row.UserConfig)
	if p != nil {
		return SectionOverride{}, p
	}
	created, p := storeNullableInstant(row.CreatedAt)
	if p != nil {
		return SectionOverride{}, p
	}
	updated, p := storeNullableInstant(row.UpdatedAt)
	if p != nil {
		return SectionOverride{}, p
	}
	return SectionOverride{
		ID:              row.ID,
		SectionID:       row.SectionID,
		Position:        row.Position,
		Hidden:          row.Hidden,
		Removed:         row.Removed,
		SectionType:     row.SectionType,
		Title:           row.Title,
		Featured:        row.Featured,
		ItemLimit:       row.ItemLimit,
		Config:          config,
		IsUserAdded:     row.IsUserAdded,
		UserSectionType: row.UserSectionType,
		UserConfig:      userConfig,
		UserTitle:       row.UserTitle,
		CreatedAt:       created,
		UpdatedAt:       updated,
	}, nil
}

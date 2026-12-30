package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The administrator's view of one profile's page layout: the same override
// set the profile_sections operations read and write for the acting profile,
// addressed instead by account and profile. Shapes match those operations so
// a client reuses its types and editor. Writes are audited and follow the
// Owner rules: only the server Owner may change the layout of a profile on
// the Owner's account or on another admin account.

// AdminProfileSectionService is the slice of *handlers.SectionHandler the
// admin profile-sections operations use. Each method answers 404 not_found
// when the profile does not belong to the account. A viewer argument is the
// profile's own resolved scope, never the administrator's.
type AdminProfileSectionService interface {
	ListAccountProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery) ([]userstore.SectionOverride, error)
	SaveAccountProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, listed []string, writes []handlers.SectionOverrideWrite) error
	ResetAccountProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery) error
	ResolveAccountProfileSectionSettings(ctx context.Context, q handlers.SectionOverridesQuery, libraryID *int) (rows []sections.ResolvedSection, updatesOff bool, err error)
	GetAccountProfileSectionBaseline(ctx context.Context, q handlers.SectionOverridesQuery, libraryID *int, viewer access.Scope) (handlers.ProfileSectionBaseline, error)
	PreviewAccountProfileSection(ctx context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, req handlers.AdminSectionPreviewRequest) (handlers.AdminSectionPreviewResult, error)
}

// AdminProfileSectionsInput addresses one page of one profile on an account.
type AdminProfileSectionsInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	SectionOverridesScopeInput
}

// AdminProfileSectionsReplaceInput is the replaceAdminUserProfileSectionOverrides request.
type AdminProfileSectionsReplaceInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	SectionOverridesScopeInput
	Body SectionOverrideSet
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// AdminProfileSectionPreviewInput is the previewAdminUserProfileSection
// request: previewAdminSection's body, addressed to one profile.
type AdminProfileSectionPreviewInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	Body      AdminSectionPreview
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// AdminProfileSectionSetting is one row of getAdminUserProfileSectionSettings:
// the row getProfileSectionSettings answers, and whether the profile sees it.
// The member is the admin read's own, so the profile's schema stays as it is.
type AdminProfileSectionSetting struct {
	ProfileSectionSetting
	VisibleToProfile bool `json:"visible_to_profile" doc:"Whether the profile sees this row under its library access, the libraries it hid from its own browsing included: false for a row that filters to libraries the profile cannot open, also when only the administrator's version under the profile's changes does, and for every row of a library page the profile cannot open. getProfileSectionSettings lists such a row only when the profile chose its libraries itself, or when only its own locked copy of the row is out of its reach; this read lists them all so listed_ids stays complete. Libraries that library_choice or ui.home_libraries only leaves out do not affect it." example:"true"`
}

// AdminProfileSectionSettingCollection is the getAdminUserProfileSectionSettings envelope.
type AdminProfileSectionSettingCollection struct {
	Collection[AdminProfileSectionSetting]
	UpdatesOff bool `json:"updates_off" required:"false" doc:"Whether the profile turned off the server's updates (setProfileSectionUpdates). Servers that predate it omit this. Its pages then stay as the server defined them at that moment, and a reset goes back to that version; only the page of a library added later is live" example:"false"`
}

// AdminProfileSectionSettingCollectionOutput is the getAdminUserProfileSectionSettings response.
type AdminProfileSectionSettingCollectionOutput struct {
	Body AdminProfileSectionSettingCollection
}

const adminProfileSectionsPath = "/{id}/profiles/{profile_id}/sections"

func registerAdminProfileSections(reg *Registry) {
	Register(reg, adminProfileSectionsOperation(http.MethodGet, "", "listAdminUserProfileSectionOverrides",
		"List a profile's saved section overrides.",
		"One profile's saved overrides for one page, as listProfileSectionOverrides answers for the acting profile. 404 not_found when the profile does not belong to the account."),
		func(ctx context.Context, in *AdminProfileSectionsInput) (*SectionOverrideCollectionOutput, error) {
			page, p := reg.adminProfileSectionsPage(ctx, in.ID, in.ProfileID, in.SectionOverridesScopeInput, adminProfileSectionsAccount, false)
			if p != nil {
				return nil, p
			}
			rows, err := page.svc.ListAccountProfileOverrides(ctx, page.q)
			if err != nil {
				return nil, serviceProblem(err)
			}
			return sectionOverrideCollectionOf(rows)
		})

	replace := adminProfileSectionsOperation(http.MethodPut, "", "replaceAdminUserProfileSectionOverrides",
		"Replace a profile's section overrides.",
		"Replaces one profile's override set for one page, or only the listed and named rows when listed_ids is present, with the body and validation of replaceProfileSectionOverrides. The recipe gate checks the account's own role, so an administrator cannot save a section the profile could not save itself. A row that names a collection the profile cannot see or the row would not show (a personal collection that is neither the profile's own nor shared on its login, or any personal collection in a row of collections that overrides an admin section; a server collection that does not exist or is held by no enabled library the profile may access, or on a library page not by that library, except that a collection row may name one held by no library when the profile's library access is unrestricted; or, in a row of collections, a hidden server collection) is refused with 422 validation_failed at that row's reference, unless the same row already named it. Only what the row reads counts: a collection row's top-level ids, a row of collections' collections list, and of two ids user_collection_id in a collection row and library_collection_id in a list entry. A collection reference that is not a string is refused there with invalid_type on any row, or with invalid at the override set when the row's own recipe check reads it first. Nothing is saved. The write is audited and follows the Owner rules: 403 permission_denied when an administrator other than the server Owner changes a profile of the Owner's account or of another admin account. 404 not_found when the profile does not belong to the account.")
	replace.DefaultStatus = http.StatusNoContent
	Register(reg, replace, func(ctx context.Context, in *AdminProfileSectionsReplaceInput) (*struct{}, error) {
		page, p := reg.adminProfileSectionsPage(ctx, in.ID, in.ProfileID, in.SectionOverridesScopeInput, adminProfileSectionsScope, true)
		if p != nil {
			return nil, p
		}
		writes, p := sectionOverrideWritesOf(&SectionOverridesReplaceInput{SectionOverridesScopeInput: in.SectionOverridesScopeInput, Body: in.Body, RawBody: in.RawBody})
		if p != nil {
			return nil, p
		}
		if err := page.svc.SaveAccountProfileOverrides(ctx, page.q, page.target.Scope, in.Body.ListedIDs, writes); err != nil {
			return nil, sectionProblem(err)
		}
		return nil, nil
	})

	reset := adminProfileSectionsOperation(http.MethodDelete, "", "resetAdminUserProfileSectionOverrides",
		"Reset a profile's section overrides.",
		"Deletes one profile's override set for one page, so that profile follows the admin layout again, or the page it kept while its updates are off. Other profiles keep theirs. The reset is audited and follows the Owner rules: 403 permission_denied when an administrator other than the server Owner resets a profile of the Owner's account or of another admin account. 404 not_found when the profile does not belong to the account.")
	reset.DefaultStatus = http.StatusNoContent
	Register(reg, reset, func(ctx context.Context, in *AdminProfileSectionsInput) (*struct{}, error) {
		page, p := reg.adminProfileSectionsPage(ctx, in.ID, in.ProfileID, in.SectionOverridesScopeInput, adminProfileSectionsAccount, true)
		if p != nil {
			return nil, p
		}
		if err := page.svc.ResetAccountProfileOverrides(ctx, page.q); err != nil {
			return nil, serviceProblem(err)
		}
		return nil, nil
	})

	Register(reg, adminProfileSectionsOperation(http.MethodGet, "/settings", "getAdminUserProfileSectionSettings",
		"Get a page's sections as a profile's layout orders them.",
		"One page's sections with the profile's overrides applied, the rows getProfileSectionSettings answers. Unlike that read, no library-access filter applies: every section the layout orders is listed, and visible_to_profile says whether the profile's library access reaches each one. updates_off says whether the profile turned off the server's updates, so later edits by an administrator do not show. 404 not_found when the profile does not belong to the account."),
		func(ctx context.Context, in *AdminProfileSectionsInput) (*AdminProfileSectionSettingCollectionOutput, error) {
			page, p := reg.adminProfileSectionsPage(ctx, in.ID, in.ProfileID, in.SectionOverridesScopeInput, adminProfileSectionsScope, false)
			if p != nil {
				return nil, p
			}
			resolved, updatesOff, err := page.svc.ResolveAccountProfileSectionSettings(ctx, page.q, page.libraryID)
			if err != nil {
				return nil, serviceProblem(err)
			}
			return adminProfileSectionSettingsOf(resolved, updatesOff, page)
		})

	Register(reg, adminProfileSectionsOperation(http.MethodGet, "/baseline", "getAdminUserProfileSectionBaseline",
		"Get a page's pre-override section baseline for a profile.",
		"One page's server rows before the profile's overrides, as getProfileSectionBaseline answers for the acting profile: the profile's own library access, ratings limits and hidden libraries decide the rows, and the tokens are bound to the profile, so they match an export the profile made itself. 404 not_found when the profile does not belong to the account or, for a library page, when the profile cannot open the library. 503 dependency_unavailable when layout baseline signing is not configured."),
		func(ctx context.Context, in *AdminProfileSectionsInput) (*ProfileSectionBaselineOutput, error) {
			if len(reg.deps.CursorSecret) == 0 {
				return nil, NewProblem(TypeDependencyUnavailable, "Layout baseline signing is not configured.")
			}
			page, p := reg.adminProfileSectionsPage(ctx, in.ID, in.ProfileID, in.SectionOverridesScopeInput, adminProfileSectionsScope, false)
			if p != nil {
				return nil, p
			}
			baseline, err := page.svc.GetAccountProfileSectionBaseline(ctx, page.q, page.libraryID, page.target.Scope)
			if err != nil {
				return nil, serviceProblem(err)
			}
			return &ProfileSectionBaselineOutput{
				Body: profileSectionBaselineOf(reg.deps.CursorSecret, page.q.ProfileID, page.q.Scope, page.q.LibraryID, baseline),
			}, nil
		})

	preview := adminProfileSectionsOperation(http.MethodPost, "/preview", "previewAdminUserProfileSection",
		"Preview a section as a profile would see it.",
		"Previews a section definition without saving it, with previewAdminSection's body and response, as the profile would see the row: the profile's library access, hidden libraries, ratings limits and metadata language filter it, and the profile's own watch state, progress and Next Up fill it, not the administrator's; on Home, a profile that hides watched titles gets them left out, as its Home does, and so are the libraries the row's library_choice and the profile's ui.home_libraries leave out. The definition is checked as a new row the profile builds, by the gate replaceAdminUserProfileSectionOverrides applies with the account's own role: 403 permission_denied for a recipe only admins may add (Editor's picks) when the account is not an admin, and 422 validation_failed for a type no row may be added of (next_up). It may name a personal collection (user_collection_id, alone or in a row of collections) that is the profile's own or shared on its login, as a row the profile builds may; library_id is the library page the row is checked and fetched for, and answers 404 not_found when the profile cannot open it; library_ids keeps only the libraries the profile may open. A collection the profile cannot see or the row would not show, by the rules of replaceAdminUserProfileSectionOverrides, is 422 validation_failed at that config member, with invalid_type for a reference that is not a string (invalid at body when the recipe's own config check reads it first). 404 not_found when the profile does not belong to the account. A read: nothing is saved or audited, and a retry is safe.")
	// A read: the Owner rules do not apply, a demo server serves it, and
	// repeating it changes nothing.
	preview.DemoRestricted = false
	preview.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, preview, reg.previewAdminUserProfileSection)
}

func adminProfileSectionsOperation(method, suffix, id, summary, description string) Operation {
	op := adminAccountOperation(method, adminProfileSectionsPath+suffix, id, false)
	op.Summary, op.Description = summary, description
	return op
}

// adminProfileSectionsResolve selects how much of the target an admin
// profile-sections operation resolves.
type adminProfileSectionsResolve int

const (
	// adminProfileSectionsAccount resolves the account only; the service
	// confirms the profile belongs to it.
	adminProfileSectionsAccount adminProfileSectionsResolve = iota
	// adminProfileSectionsScope also resolves the profile's viewer scope
	// (its browsing view), answering 404 for a profile not on the account.
	adminProfileSectionsScope
)

// adminProfileSectionsPage is one addressed page of one profile.
type adminProfileSectionsPage struct {
	svc       AdminProfileSectionService
	q         handlers.SectionOverridesQuery
	libraryID *int
	// target carries the profile's scope when the page was resolved with
	// adminProfileSectionsScope.
	target adminTarget
}

// adminProfileSectionsPage resolves the addressed account (404 when it does
// not exist, 403 on a write the Owner rules refuse), the profile's scope when
// resolve asks for it, and the page.
func (reg *Registry) adminProfileSectionsPage(ctx context.Context, rawID ID, profileID string, in SectionOverridesScopeInput, resolve adminProfileSectionsResolve, write bool) (adminProfileSectionsPage, *Problem) {
	svc := reg.deps.AdminProfileSections
	if svc == nil {
		return adminProfileSectionsPage{}, unavailable("section")
	}
	var target adminTarget
	if resolve == adminProfileSectionsScope {
		t, p := reg.adminProfileTarget(ctx, rawID, profileID, adminTargetOptions{Write: write})
		if p != nil {
			return adminProfileSectionsPage{}, p
		}
		target = t
	} else {
		view, p := reg.adminTargetAccount(ctx, rawID, write)
		if p != nil {
			return adminProfileSectionsPage{}, p
		}
		target = adminTarget{UserID: view.User.ID, ProfileID: profileID}
	}
	q, libraryID, p := pageOverridesQuery(target.UserID, target.ProfileID, in)
	if p != nil {
		return adminProfileSectionsPage{}, p
	}
	return adminProfileSectionsPage{svc: svc, q: q, libraryID: libraryID, target: target}, nil
}

// adminProfileSectionSettingsOf annotates each settings row with whether the
// profile's library access, less the libraries it hid, reaches it.
func adminProfileSectionSettingsOf(resolved []sections.ResolvedSection, updatesOff bool, page adminProfileSectionsPage) (*AdminProfileSectionSettingCollectionOutput, error) {
	rows, err := profileSectionSettingsOf(resolved)
	if err != nil {
		return nil, err
	}
	filter := page.target.Filter()
	pageVisible := true
	if page.libraryID != nil {
		_, none := filter.LibraryScope([]int{*page.libraryID})
		pageVisible = !none
	}
	items := make([]AdminProfileSectionSetting, 0, len(rows.Body.Items))
	for i, row := range rows.Body.Items {
		items = append(items, AdminProfileSectionSetting{
			ProfileSectionSetting: row,
			VisibleToProfile:      pageVisible && handlers.SectionVisibleUnder(resolved[i], filter),
		})
	}
	return &AdminProfileSectionSettingCollectionOutput{Body: AdminProfileSectionSettingCollection{Collection: NewCollection(items), UpdatesOff: updatesOff}}, nil
}

// previewAdminUserProfileSection runs previewAdminSection's preview as the
// addressed profile.
func (reg *Registry) previewAdminUserProfileSection(ctx context.Context, in *AdminProfileSectionPreviewInput) (*AdminSectionPreviewOutput, error) {
	svc := reg.deps.AdminProfileSections
	if svc == nil {
		return nil, unavailable("section")
	}
	t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{})
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	ids, p := adminSectionLibraryIDs(in.Body.LibraryIDs)
	if p != nil {
		return nil, p
	}
	var library *int
	if in.Body.LibraryID != nil {
		n, p := libraryID(*in.Body.LibraryID)
		if p != nil {
			return nil, p
		}
		library = &n
	}
	q := handlers.SectionOverridesQuery{UserID: t.UserID, ProfileID: t.ProfileID}
	value, err := svc.PreviewAccountProfileSection(ctx, q, t.Scope, handlers.AdminSectionPreviewRequest{SectionType: in.Body.SectionType, Config: adminSectionConfig(in.Body.Config), ItemLimit: in.Body.ItemLimit, LibraryID: library, LibraryIDs: ids})
	if err != nil {
		return nil, adminProfileSectionPreviewProblem(err)
	}
	return &AdminSectionPreviewOutput{Body: reg.adminSectionPreviewResultOf(ctx, value)}, nil
}

// adminProfileSectionPreviewProblem maps a refused profile preview as
// replaceAdminUserProfileSectionOverrides reports it: a collection the
// profile cannot see, or a collection reference that is not a string, is a
// validation failure at that config member, and the new-row gate answers 403
// for an admin-only recipe on an account that is not an admin and 422 for a
// type no one may add.
func adminProfileSectionPreviewProblem(err error) *Problem {
	if refErr, ok := errors.AsType[*handlers.SectionCollectionRefError](err); ok {
		return sectionCollectionRefProblem(locationBody+".", refErr)
	}
	if apiErr, ok := errors.AsType[*handlers.APIError](err); ok && apiErr.Code == customSectionsDisabledCode {
		return adminOnlySectionProblem()
	}
	return adminSectionError(err)
}

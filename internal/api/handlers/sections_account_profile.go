package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An administrator's access to one profile's page layout on any account. The
// caller does not hold the addressed profile, so every operation first
// confirms that the profile belongs to the addressed account, then runs the
// same read, recipe gate, and write the profile's own routes run. Writes are
// audited the way an administrator's settings write is: identity only.

// profileSectionsAuditKey names the page layout in a settings audit record.
const profileSectionsAuditKey = "profile_sections"

// requireAccountPage answers 404 not_found unless the query's profile belongs
// to its account and, for a library page, the library exists and is enabled.
// The administrator's own library access does not apply: it is the
// administrator's browsing, not the profile's.
func (h *SectionHandler) requireAccountPage(ctx context.Context, q SectionOverridesQuery) error {
	if err := h.requireAccountProfile(ctx, q.UserID, q.ProfileID); err != nil {
		return err
	}
	libraryID, err := overrideLibraryID(q.Scope, q.LibraryID)
	if err != nil || libraryID == 0 {
		return err
	}
	return requireEnabledLibrary(ctx, h.FolderRepo, libraryID)
}

// requireAccountProfile answers 404 not_found unless profileID is a profile of
// the account userID.
func (h *SectionHandler) requireAccountProfile(ctx context.Context, userID int, profileID string) error {
	if profileID == "" {
		return apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	if h.StoreProvider == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "User store not available")
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to load profile")
	}
	if profile == nil {
		return apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	return nil
}

// ListAccountProfileOverrides is ListProfileOverrides for a profile of any
// account.
func (h *SectionHandler) ListAccountProfileOverrides(ctx context.Context, q SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return nil, err
	}
	return h.listProfileOverrides(ctx, q)
}

// ResolveAccountProfileSectionSettings is ResolveProfileSectionSettings for a
// profile of any account. It applies no viewer filter: the administrator sees
// every section the profile's layout orders, including ones the account's
// library access currently hides, so the admin editor can list and save them.
// updatesOff reports whether the profile turned off the server's updates.
func (h *SectionHandler) ResolveAccountProfileSectionSettings(ctx context.Context, q SectionOverridesQuery, libraryID *int) (rows []sections.ResolvedSection, updatesOff bool, err error) {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return nil, false, err
	}
	return h.resolveProfileSectionSettings(ctx, q.UserID, q.ProfileID, q.Scope, libraryID, catalog.AccessFilter{UserID: q.UserID, ProfileID: q.ProfileID})
}

// SaveAccountProfileOverrides is SaveProfileOverrides for a profile of any
// account, audited. The recipe gate checks the owning account's role, not the
// administrator's: the profile can send any saved row again on a later save, so
// a section it could not save itself would fail that save. viewer is the
// profile's own resolved scope; a row newly naming a collection the profile
// cannot see under it is refused with a *SectionCollectionRefError. The
// profile's own save leaves references unchecked (SaveProfileOverrides).
func (h *SectionHandler) SaveAccountProfileOverrides(ctx context.Context, q SectionOverridesQuery, viewer access.Scope, listed []string, writes []SectionOverrideWrite) error {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return err
	}
	ownerIsAdmin, err := h.accountIsAdmin(ctx, q.UserID)
	if err != nil {
		return err
	}
	if err := h.saveProfileOverrides(ctx, q, listed, writes, ownerIsAdmin, everyPageSection, h.accountProfileCollections(q, viewer, pageLibrary(q))); err != nil {
		return err
	}
	auditProfileSections(ctx, settingsAuditActionSet, q)
	return nil
}

// everyPageSection is the access an administrator's scoped save for another
// account's profile counts admin sections with: no limit. The admin editor
// lists every section the profile's layout orders, because
// ResolveAccountProfileSectionSettings applies no viewer filter, so a listed id
// can mean any of them. Counting fewer would let a save drop a profile-built row
// that shares a hidden section's id instead of refusing it. The administrator
// already sees every section, so the refusal reveals nothing.
func everyPageSection(context.Context, int) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

// accountProfileCollections is the collection access of q's profile under
// viewer, its own resolved scope, for rows on the library page page (nil for
// Home).
func (h *SectionHandler) accountProfileCollections(q SectionOverridesQuery, viewer access.Scope, page *int) *sectionCollectionAccess {
	libraries := allowedLibrariesFilterOf(AccessFilterForScope(viewer, q.UserID, q.ProfileID, ""), viewer.HiddenLibraryIDs)
	return h.sectionCollectionAccess(q.UserID, q.ProfileID, libraries, page)
}

// PreviewAccountProfileSection is PreviewAdminSection as a profile of any
// account would see the row: the profile's ids and viewer, its own resolved
// scope, reach the fetcher, so the profile's library access, ratings limits,
// watch state, progress and Next Up decide what the row shows. The row is
// previewed as a new one the profile builds, so the save's new-row gate
// applies with the owning account's role (refuseNewProfileRow: 403
// custom_disabled for an admin-only recipe on an account that is not an
// admin, 400 for a type no one may add), and its config may name the
// profile's own personal collections and those shared on its login. A
// collection the profile cannot see, or a reference that is not a string, is
// refused with a *SectionCollectionRefError (Index -1); req.LibraryID is the
// library page the row is checked and fetched for, and answers 404 not_found
// when the profile cannot open it, as the baseline does. A profile not on the
// account answers 404 not_found. The cards come back in the profile's
// metadata language and, on Home, without the titles it has played when it
// hides watched items, as its own Home shows them.
func (h *SectionHandler) PreviewAccountProfileSection(ctx context.Context, q SectionOverridesQuery, viewer access.Scope, req AdminSectionPreviewRequest) (AdminSectionPreviewResult, error) {
	if err := h.requireAccountProfile(ctx, q.UserID, q.ProfileID); err != nil {
		return AdminSectionPreviewResult{}, err
	}
	if req.LibraryID != nil {
		if !scopeCanAccessLibrary(viewer, *req.LibraryID) {
			return AdminSectionPreviewResult{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		if err := requireEnabledLibrary(ctx, h.FolderRepo, *req.LibraryID); err != nil {
			return AdminSectionPreviewResult{}, err
		}
	}
	ownerIsAdmin, err := h.accountIsAdmin(ctx, q.UserID)
	if err != nil {
		return AdminSectionPreviewResult{}, err
	}
	if err := refuseNewProfileRow(req.SectionType, ownerIsAdmin); err != nil {
		return AdminSectionPreviewResult{}, err
	}
	if err := validateSectionPreview(req, true); err != nil {
		return AdminSectionPreviewResult{}, err
	}
	if err := h.accountProfileCollections(q, viewer, req.LibraryID).check(ctx, -1, "config", req.Config, req.SectionType, false, nil); err != nil {
		return AdminSectionPreviewResult{}, err
	}
	filter := AccessFilterForScope(viewer, q.UserID, q.ProfileID, "")
	// The fetcher scopes a collection rail to library_ids in place of the
	// viewer's libraries, so the list keeps only libraries the profile may
	// open; an empty result stays non-nil and denies every library.
	if req.LibraryIDs != nil {
		req.LibraryIDs = slices.DeleteFunc(slices.Clone(req.LibraryIDs), func(id int) bool { return !filterCanAccessLibrary(filter, id) })
	}
	// A preview is a read: a watchlist row lists the profile's watchlist as
	// stored instead of first promoting arrived titles onto it.
	hideWatched := req.LibraryID == nil && h.accountProfileHidesWatched(ctx, q, viewer)
	homeExcluded := h.homeExcludedLibraries(access.SetScope(ctx, viewer), q.UserID, q.ProfileID)
	preview, err := h.fetchSectionPreview(sections.WithoutWatchlistPromotion(ctx), req, q.UserID, q.ProfileID, filter, homeExcluded, true, hideWatched)
	if err != nil {
		return AdminSectionPreviewResult{}, err
	}
	items := h.localizePreviewItems(ctx, preview.Items, sectionLocalizationAccess(filter, req.LibraryID))
	return AdminSectionPreviewResult{Items: items, TotalCount: preview.TotalCount, PosterURLs: h.previewPosterURLs(ctx, items), Collections: preview.collections}, nil
}

// accountProfileHidesWatched is homeHidesWatchedItems for q's profile under
// viewer, its own resolved scope, rather than the request's. It fails open,
// as Home does.
func (h *SectionHandler) accountProfileHidesWatched(ctx context.Context, q SectionOverridesQuery, viewer access.Scope) bool {
	if h.StoreProvider == nil {
		return false
	}
	store, err := h.StoreProvider.ForUser(ctx, q.UserID)
	if err != nil {
		return false
	}
	return sections.HideWatchedItemsFromHome(access.SetScope(ctx, viewer), store, q.ProfileID)
}

// localizePreviewItems is localizeSectionItems for a preview fetched as
// another profile. filter carries that profile's metadata language
// (AccessFilterForScope), and the request's own scope, the administrator's,
// is never consulted: a profile with no language preference sees what its
// own Home shows, not the administrator's language. A failure keeps the base
// text.
func (h *SectionHandler) localizePreviewItems(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) []*models.MediaItem {
	if h.DetailSvc == nil || len(items) == 0 {
		return items
	}
	localized, _, err := h.DetailSvc.LocalizeSectionItems(ctx, items, filter)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "localizing section preview items", "component", "api", "error", err)
		return items
	}
	out := make([]*models.MediaItem, len(items))
	for i, item := range items {
		out[i] = item
		if i < len(localized) && localized[i] != nil {
			out[i] = localized[i]
		}
	}
	return out
}

// SectionVisibleUnder reports whether a row of ResolveForSettings leaves a
// viewer whose access filter is filter any library: in its own library filter,
// and in the server row's under the profile's changes (rowsWithinReach). Home also drops a row that
// its library choice or Libraries on Home leaves with nothing (scopeHomeRows).
func SectionVisibleUnder(section sections.ResolvedSection, filter catalog.AccessFilter) bool {
	server := sections.ResolvedSection{Config: section.DefaultConfig}
	return sectionAllowedByAccess(section, filter) && sectionAllowedByAccess(server, filter)
}

// ResetAccountProfileOverrides is ResetProfileOverrides for a profile of any
// account, audited.
func (h *SectionHandler) ResetAccountProfileOverrides(ctx context.Context, q SectionOverridesQuery) error {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return err
	}
	if err := h.resetProfileOverrides(ctx, q); err != nil {
		return err
	}
	auditProfileSections(ctx, settingsAuditActionClear, q)
	return nil
}

func auditProfileSections(ctx context.Context, action string, q SectionOverridesQuery) {
	auditSettingsForOther(ctx, settingsAuditRecord{
		Action:          action,
		ActorProfileID:  actingProfileID(ctx),
		TargetProfileID: q.ProfileID,
		TargetUserID:    q.UserID,
		Key:             profileSectionsAuditKey,
		Scope:           q.Scope,
		LibraryID:       q.LibraryID,
	})
}

// accountIsAdmin reports whether the account holds the admin role. Without a
// user repository it answers false, the narrower gate.
func (h *SectionHandler) accountIsAdmin(ctx context.Context, userID int) (bool, error) {
	if h.UserRepo == nil {
		return false, nil
	}
	user, err := h.UserRepo.GetByID(ctx, userID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load account")
	}
	return user != nil && user.Role == models.RoleAdmin, nil
}

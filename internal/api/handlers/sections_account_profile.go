package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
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
func (h *SectionHandler) ResolveAccountProfileSectionSettings(ctx context.Context, q SectionOverridesQuery, libraryID *int) ([]sections.ResolvedSection, error) {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return nil, err
	}
	return h.resolveProfileSectionSettings(ctx, q.UserID, q.ProfileID, q.Scope, libraryID, catalog.AccessFilter{UserID: q.UserID, ProfileID: q.ProfileID})
}

// SaveAccountProfileOverrides is SaveProfileOverrides for a profile of any
// account, audited. The recipe gate checks the owning account's role, not the
// administrator's: the profile can send any saved row again on a later save, so
// a section it could not save itself would fail that save.
func (h *SectionHandler) SaveAccountProfileOverrides(ctx context.Context, q SectionOverridesQuery, listed []string, writes []SectionOverrideWrite) error {
	if err := h.requireAccountPage(ctx, q); err != nil {
		return err
	}
	ownerIsAdmin, err := h.accountIsAdmin(ctx, q.UserID)
	if err != nil {
		return err
	}
	if err := h.saveProfileOverrides(ctx, q, listed, writes, ownerIsAdmin, h.accountProfilePageAccess(q.ProfileID)); err != nil {
		return err
	}
	auditProfileSections(ctx, settingsAuditActionSet, q)
	return nil
}

// accountProfilePageAccess is the library access of profileID on another
// account: the account's own policy narrowed by the profile's library limit,
// as the profile's own request scope computes it.
func (h *SectionHandler) accountProfilePageAccess(profileID string) pageAccessFunc {
	return func(ctx context.Context, userID int) (catalog.AccessFilter, error) {
		filter, err := h.accountAccessFilter(ctx, userID)
		if err != nil {
			return catalog.AccessFilter{}, err
		}
		store, err := h.StoreProvider.ForUser(ctx, userID)
		if err != nil {
			return catalog.AccessFilter{}, err
		}
		profile, err := store.GetProfile(ctx, profileID)
		if err != nil {
			return catalog.AccessFilter{}, err
		}
		filter.AllowedLibraryIDs, _ = access.ProfileLibraries(filter.AllowedLibraryIDs, profile)
		return filter, nil
	}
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

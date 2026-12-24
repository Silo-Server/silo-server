package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// UserLibraryView is a simplified library view for non-admin users.
type UserLibraryView struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	// BookFormats is served by v2 only; nil unless the library is a books
	// library.
	BookFormats []string `json:"-"`
	SortOrder   int      `json:"sort_order"`
	PosterURL   string   `json:"poster_url,omitempty"`
	// BoxSetsEnabled is served by v2 only; the frozen v1 shape leaves it out.
	BoxSetsEnabled bool `json:"-"`
	// HiddenByProfile marks a library the profile hid from its own browsing
	// (ui.disabled_library_ids); only ListProfileLibraries sets it.
	HiddenByProfile bool `json:"-"`
}

// ListUserLibraries uses the resolved viewer scope, or the account policy when
// no profile scope exists. It never returns administrator storage metadata.
// includeHidden also lists the libraries a restricted profile hid itself
// (ui.disabled_library_ids), for the settings screen that unhides them; an
// unrestricted scope lists those either way.
func (h *LibraryHandler) ListUserLibraries(ctx context.Context, userID int, includeHidden bool) ([]UserLibraryView, error) {
	var folders []*models.MediaFolder
	var err error
	if scope, ok := access.GetScope(ctx); ok {
		if scope.LibrariesRestricted {
			ids := scope.AllowedLibraryIDs
			if includeHidden {
				ids = append(slices.Clone(ids), scope.HiddenLibraryIDs...)
			}
			folders, err = h.folderRepo.ListByIDs(ctx, ids)
		} else {
			folders, err = h.folderRepo.GetEnabled(ctx)
		}
	} else {
		if h.userRepo != nil {
			user, userErr := h.userRepo.GetByID(ctx, userID)
			if userErr != nil {
				slog.ErrorContext(ctx, "looking up user for library access", "component", "api", "error", userErr)
				return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to look up user")
			}

			effective, policyErr := access.EffectivePolicyForUser(ctx, user, h.AccessGroups)
			if policyErr != nil {
				slog.ErrorContext(ctx, "resolving user policy for library access", "component", "api", "error", policyErr)
				return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve user access")
			}
			if effective.LibraryIDs != nil {
				folders, err = h.folderRepo.ListByIDs(ctx, effective.LibraryIDs)
			} else {
				folders, err = h.folderRepo.GetEnabled(ctx)
			}
		} else {
			folders, err = h.folderRepo.GetEnabled(ctx)
		}
	}

	if err != nil {
		slog.ErrorContext(ctx, "listing user libraries", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list libraries")
	}
	return h.userLibraryViews(ctx, folders), nil
}

// ListProfileLibraries lists the libraries a profile browses, from a scope
// the caller resolved for it without ContentAccessOnly (an administrator
// reading another account's profile). Unlike ListUserLibraries it leaves out
// the libraries the profile hid (ui.disabled_library_ids) for an
// unrestricted scope too, so the answer needs no client-side filtering.
// includeHidden lists those as well, marked HiddenByProfile.
func (h *LibraryHandler) ListProfileLibraries(ctx context.Context, scope access.Scope, includeHidden bool) ([]UserLibraryView, error) {
	var (
		folders []*models.MediaFolder
		hidden  []int
		err     error
	)
	if scope.LibrariesRestricted {
		// A restricted scope has already subtracted the hidden libraries
		// from AllowedLibraryIDs and kept them in HiddenLibraryIDs.
		ids := scope.AllowedLibraryIDs
		if includeHidden {
			ids = append(slices.Clone(ids), scope.HiddenLibraryIDs...)
			hidden = scope.HiddenLibraryIDs
		}
		folders, err = h.folderRepo.ListByIDs(ctx, ids)
	} else {
		// An unrestricted scope sees every enabled library and carries the
		// hidden ones in DisabledLibraryIDs.
		hidden = scope.DisabledLibraryIDs
		folders, err = h.folderRepo.GetEnabled(ctx)
		if err == nil && !includeHidden {
			folders = slices.DeleteFunc(folders, func(f *models.MediaFolder) bool { return slices.Contains(hidden, f.ID) })
		}
	}
	if err != nil {
		slog.ErrorContext(ctx, "listing profile libraries", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list libraries")
	}
	views := h.userLibraryViews(ctx, folders)
	for i := range views {
		views[i].HiddenByProfile = slices.Contains(hidden, views[i].ID)
	}
	return views, nil
}

// userLibraryViews renders folders for a viewer, without administrator
// storage metadata.
func (h *LibraryHandler) userLibraryViews(ctx context.Context, folders []*models.MediaFolder) []UserLibraryView {
	resp := make([]UserLibraryView, 0, len(folders))
	for _, f := range folders {
		entry := UserLibraryView{
			ID:             f.ID,
			Name:           f.Name,
			Type:           f.Type,
			BookFormats:    bookFormatsOf(f),
			SortOrder:      f.SortOrder,
			BoxSetsEnabled: f.BoxSetsEnabled && catalog.LibraryTypeSupportsBoxSets(f.Type),
		}
		if f.PosterPath != "" && h.ArtworkResolver != nil {
			entry.PosterURL = h.ArtworkResolver.ResolveURLs(ctx, []string{f.PosterPath})[f.PosterPath].URL
		}
		resp = append(resp, entry)
	}
	return resp
}

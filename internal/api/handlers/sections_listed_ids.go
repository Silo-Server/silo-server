package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// listedIDCollisionCode is the APIError code of a scoped save refused because
// a listed id names both an admin section and a profile-built row. v2 maps it
// to 422 validation_failed at body.listed_ids with code duplicate.
const listedIDCollisionCode = "listed_id_collision"

// pageAccessFunc returns the library access that decides which admin sections
// of a page a scoped save counts: the sections the profile may see. The
// acting profile's own routes use profilePageAccess; an administrator's write
// for another account's profile uses accountProfilePageAccess, the owning
// account's policy and the profile's library limit, because the context scope
// is the administrator's.
type pageAccessFunc func(ctx context.Context, userID int) (catalog.AccessFilter, error)

// profilePageAccess is the access of the acting profile, as the section
// baseline applies it.
func (h *SectionHandler) profilePageAccess(ctx context.Context, userID int) (catalog.AccessFilter, error) {
	filter, err := h.sectionBaselineAccessFilter(ctx, userID)
	if err != nil {
		return catalog.AccessFilter{}, err
	}
	return allowedLibrariesFilter(ctx, filter), nil
}

// refuseListedIDCollision refuses a scoped save when a listed id names both an
// admin section and a profile-built row on the page: the merge matches a listed
// id against both kinds, so listing it would drop the saved override of the
// kind the editor did not mean.
//
// An admin section is a stored admin override's section_id, an admin write's
// section_id, or a section of the page the profile may see (a stored section,
// enabled or not, or, when none is enabled, a default one). A profile-built
// row is a stored override with no section_id, or a write with no section_id
// and an id. The page's sections are read only when a listed id is a
// profile-built row and no override already makes it an admin section. The
// message names no id.
func (h *SectionHandler) refuseListedIDCollision(ctx context.Context, q SectionOverridesQuery, listed []string, existing []userstore.SectionOverride, writes []SectionOverrideWrite, pageAccess pageAccessFunc) error {
	built := make(map[string]struct{}, len(existing)+len(writes))
	admin := make(map[string]struct{}, len(existing)+len(writes))
	for _, o := range existing {
		if o.SectionID != "" {
			admin[o.SectionID] = struct{}{}
		} else {
			built[o.ID] = struct{}{}
		}
	}
	for _, w := range writes {
		switch {
		case w.SectionID != "":
			admin[w.SectionID] = struct{}{}
		case w.ID != "":
			built[w.ID] = struct{}{}
		}
	}

	var unresolved []string
	for _, id := range listed {
		if _, isBuilt := built[id]; !isBuilt {
			continue
		}
		if _, isAdmin := admin[id]; isAdmin {
			return listedIDCollisionError()
		}
		unresolved = append(unresolved, id)
	}
	if len(unresolved) == 0 || (h.sectionLister == nil && h.repo == nil) {
		return nil
	}

	pageIDs, err := h.visiblePageSectionIDs(ctx, q, pageAccess)
	if err != nil {
		return err
	}
	for _, id := range unresolved {
		if _, onPage := pageIDs[id]; onPage {
			return listedIDCollisionError()
		}
	}
	return nil
}

// visiblePageSectionIDs is the id of every admin section on the addressed page
// that the access filter permits.
func (h *SectionHandler) visiblePageSectionIDs(ctx context.Context, q SectionOverridesQuery, pageAccess pageAccessFunc) (map[string]struct{}, error) {
	n, err := overrideLibraryID(q.Scope, q.LibraryID)
	if err != nil {
		return nil, err
	}
	var libraryID *int
	if n > 0 {
		libraryID = &n
	}
	filter, err := pageAccess(ctx, q.UserID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve section access")
	}
	storedAll, active, err := h.pageAdminSections(ctx, q.Scope, libraryID)
	if err != nil {
		return nil, err
	}
	ids := uniqueSectionIDs(allowedPageSections(storedAll, filter), allowedPageSections(active, filter))
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, nil
}

func listedIDCollisionError() *APIError {
	return apiError(http.StatusBadRequest, listedIDCollisionCode, "a listed id names both an admin section and a profile-built row on this page")
}

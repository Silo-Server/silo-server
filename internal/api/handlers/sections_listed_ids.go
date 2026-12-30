package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// listedIDCollisionCode is the APIError code of a scoped save refused because
// a listed id names both an admin section and a profile-built row. v2 maps it
// to 422 validation_failed at body.listed_ids with code duplicate.
const listedIDCollisionCode = "listed_id_collision"

// pageAccessFunc returns the library access of the editor a save comes from: it
// decides which admin sections of the page the editor showed. The acting
// profile's own routes use sectionBaselineAccessFilter; an administrator's write
// for another account's profile uses everyPageSection, because the admin
// editor lists every section on the page.
type pageAccessFunc func(ctx context.Context, userID int) (catalog.AccessFilter, error)

// refuseListedIDCollision refuses a scoped save when a listed id names both an
// admin section and a profile-built row on the page: the merge matches a listed
// id against both kinds, so listing it would drop the saved override of the
// kind the editor did not mean.
//
// An admin section is a stored admin override's section_id, an admin write's
// section_id, or a section of the page the profile may see (a stored section,
// enabled or not, or, when none is enabled, a default one). A profile-built
// row is a stored override with no section_id, or a write with no section_id
// and an id. The message names no id.
func refuseListedIDCollision(page sections.SelectedPage, filter catalog.AccessFilter, listed []string, existing []userstore.SectionOverride, writes []SectionOverrideWrite) error {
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

	for _, id := range pageSectionIDs(page, filter) {
		admin[id] = struct{}{}
	}
	for _, id := range listed {
		_, isBuilt := built[id]
		_, isAdmin := admin[id]
		if isBuilt && isAdmin {
			return listedIDCollisionError()
		}
	}
	return nil
}

func listedIDCollisionError() *APIError {
	return apiError(http.StatusBadRequest, listedIDCollisionCode, "a listed id names both an admin section and a profile-built row on this page")
}

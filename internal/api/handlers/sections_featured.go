package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// keepSingleProfileFeatured makes a profile save that selects a new hero banner
// clear every other featured row on the page. It returns the writes to store,
// with a Featured=false override added for an admin hero or a kept profile
// override the save did not name. Without a new featured=true write the save is
// left as it is; reads already show at most one hero (see sections.Resolve).
func (h *SectionHandler) keepSingleProfileFeatured(
	ctx context.Context,
	q SectionOverridesQuery,
	existing []userstore.SectionOverride,
	listed []string,
	writes []userstore.SectionOverride,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) ([]userstore.SectionOverride, error) {
	chosen, err := chooseFeaturedWrite(writes, loadBase)
	if err != nil || chosen < 0 {
		return writes, err
	}
	chosenWrite := writes[chosen]
	if err := clearOtherFeaturedWrites(writes, chosen, loadBase); err != nil {
		return nil, err
	}
	if final, err := userstore.MergeSectionOverrides(existing, listed, writes); err == nil {
		writes = keepOtherRowsOffFeatured(final, writes, chosenWrite, loadBase)
	}
	return h.clearUnwrittenAdminFeatured(ctx, q, writes, chosenWrite.SectionID)
}

// chooseFeaturedWrite names the last featured=true write for a row that can
// show a hero banner, or -1 when the save selects no hero.
func chooseFeaturedWrite(
	writes []userstore.SectionOverride,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) (int, error) {
	chosen := -1
	for i := range writes {
		w := &writes[i]
		if w.Hidden || w.Removed || w.Featured == nil || !*w.Featured {
			continue
		}
		if w.SectionID != "" {
			base, hasBase, err := loadBase(w.SectionID)
			if err != nil {
				return -1, err
			}
			if hasBase && (!base.Enabled || !sections.CanBeHero(base.SectionType)) {
				continue
			}
		} else if !sections.CanBeHero(userAddedSectionType(w)) {
			continue
		}
		chosen = i
	}
	return chosen, nil
}

// clearOtherFeaturedWrites turns off the featured flag on every other write,
// including an admin write that leaves featured unset over a featured base row.
func clearOtherFeaturedWrites(
	writes []userstore.SectionOverride,
	chosen int,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) error {
	for i := range writes {
		if i == chosen {
			continue
		}
		w := &writes[i]
		if w.Featured != nil && *w.Featured {
			w.Featured = new(false)
			continue
		}
		if w.SectionID == "" || w.Featured != nil {
			continue
		}
		base, hasBase, err := loadBase(w.SectionID)
		if err != nil {
			return err
		}
		if hasBase && base.Featured {
			w.Featured = new(false)
		}
	}
	return nil
}

// keepOtherRowsOffFeatured adds a Featured=false write for any kept override
// or write result that would still leave another row featured.
func keepOtherRowsOffFeatured(
	final, writes []userstore.SectionOverride,
	chosen userstore.SectionOverride,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) []userstore.SectionOverride {
	for _, entry := range final {
		if isChosenHero(entry, chosen) || !featuredInPage(entry, loadBase) {
			continue
		}
		if i := matchingWrite(writes, entry); i >= 0 {
			writes[i].Featured = new(false)
			continue
		}
		cleared := entry
		cleared.Featured = new(false)
		writes = append(writes, cleared)
	}
	return writes
}

func isChosenHero(entry, chosen userstore.SectionOverride) bool {
	if chosen.SectionID != "" {
		return entry.SectionID == chosen.SectionID
	}
	if chosen.ID != "" {
		return entry.SectionID == "" && entry.ID == chosen.ID
	}
	recipe := userAddedSectionType(&chosen)
	return entry.SectionID == "" && userAddedSectionType(&entry) == recipe &&
		entry.Featured != nil && *entry.Featured
}

func matchingWrite(writes []userstore.SectionOverride, entry userstore.SectionOverride) int {
	for i := range writes {
		w := &writes[i]
		if entry.SectionID != "" && w.SectionID == entry.SectionID {
			return i
		}
		if entry.SectionID == "" && w.SectionID == "" && w.ID != "" && w.ID == entry.ID {
			return i
		}
	}
	return -1
}

// clearUnwrittenAdminFeatured writes a Featured=false override for an active
// admin hero row that has no override in the save yet.
func (h *SectionHandler) clearUnwrittenAdminFeatured(
	ctx context.Context,
	q SectionOverridesQuery,
	writes []userstore.SectionOverride,
	chosenSectionID string,
) ([]userstore.SectionOverride, error) {
	if h.sectionLister == nil && h.repo == nil {
		return writes, nil
	}
	libraryID, err := overrideLibraryID(q.Scope, q.LibraryID)
	if err != nil || libraryID == 0 {
		libraryID = 0
	}
	var library *int
	if libraryID > 0 {
		library = &libraryID
	}
	_, active, err := h.pageAdminSections(ctx, q.Scope, library)
	if err != nil {
		return nil, err
	}
	for _, section := range active {
		if !section.Featured || !sections.CanBeHero(section.SectionType) || section.ID == chosenSectionID {
			continue
		}
		covered := false
		for i := range writes {
			if writes[i].SectionID == section.ID {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		writes = append(writes, userstore.SectionOverride{
			ProfileID: q.ProfileID,
			Scope:     q.Scope,
			LibraryID: q.LibraryID,
			SectionID: section.ID,
			Featured:  new(false),
		})
	}
	return writes, nil
}

func userAddedSectionType(o *userstore.SectionOverride) sections.SectionType {
	if o.UserSectionType != "" {
		return sections.SectionType(o.UserSectionType)
	}
	return sections.SectionType(o.SectionType)
}

// featuredInPage reports whether a stored override leaves its row featured on
// the page. A removed or hidden override is not shown, but clearing its old
// hero flag keeps a later unhide from bringing a second banner back.
func featuredInPage(o userstore.SectionOverride, loadBase func(string) (*sections.PageSection, bool, error)) bool {
	if o.SectionID == "" {
		if o.Featured == nil || !*o.Featured {
			return false
		}
		return sections.CanBeHero(userAddedSectionType(&o))
	}
	base, hasBase, err := loadBase(o.SectionID)
	if err != nil {
		return false
	}
	if hasBase && (!base.Enabled || !sections.CanBeHero(base.SectionType)) {
		return false
	}
	if o.Featured != nil {
		return *o.Featured
	}
	return hasBase && base.Featured
}

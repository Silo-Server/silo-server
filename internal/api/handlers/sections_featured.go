package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// keepSingleProfileFeatured makes a profile save that selects a new hero banner
// or turns off the current one clear every other featured row on the page. It
// returns the writes to store, with a Featured=false override added for an admin
// hero or a kept profile override the save did not name. Other saves are left as
// they are; reads already show at most one hero (see sections.KeepSingleFeatured).
func (h *SectionHandler) keepSingleProfileFeatured(
	ctx context.Context,
	q SectionOverridesQuery,
	existing []userstore.SectionOverride,
	listed []string,
	writes []userstore.SectionOverride,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) ([]userstore.SectionOverride, error) {
	active, hasActive, err := h.profilePageActiveSections(ctx, q)
	if err != nil {
		return nil, err
	}
	chosen, changedSelection, err := chooseFeaturedWrite(writes, existing, active, hasActive, loadBase)
	if err != nil {
		return nil, err
	}
	turningOff := hasActive && turnsOffCurrentHero(active, existing, writes)
	if turningOff && !changedSelection {
		chosen = -1
	}
	if chosen < 0 && !turningOff {
		return writes, nil
	}
	writes, covered, remaining := clearFinalFeatured(existing, listed, writes, chosen, loadBase)
	chosenSectionID := ""
	if chosen >= 0 {
		chosenSectionID = writes[chosen].SectionID
	}
	return h.clearUnwrittenAdminFeatured(ctx, q, writes, chosenSectionID, active, hasActive, covered, remaining)
}

// clearFinalFeatured applies the page's one-hero rule to the merged override
// result: the chosen hero keeps its flag and every other featured entry gets a
// Featured=false write (or replaces its write). It returns the writes and the
// page's remaining override capacity.
func clearFinalFeatured(
	existing []userstore.SectionOverride,
	listed []string,
	writes []userstore.SectionOverride,
	chosen int,
	loadBase func(string) (*sections.PageSection, bool, error),
) ([]userstore.SectionOverride, map[string]bool, int) {
	final, mergeErr := userstore.MergeSectionOverrides(existing, listed, writes)
	if mergeErr != nil {
		return writes, map[string]bool{}, 0
	}
	covered := make(map[string]bool, len(final))
	for _, entry := range final {
		if entry.SectionID != "" {
			covered[entry.SectionID] = true
		}
	}
	finalChosen := -1
	if chosen >= 0 {
		finalChosen = len(final) - len(writes) + chosen
	}
	writeCount := len(writes)
	keptCount := len(final) - writeCount
	for i := range final {
		if i == finalChosen || !featuredInPage(final[i], loadBase) {
			continue
		}
		if i >= keptCount {
			writes[i-keptCount].Featured = new(false)
			continue
		}
		cleared := final[i]
		cleared.Featured = new(false)
		writes = append(writes, cleared)
	}
	remaining := userstore.MaxSectionOverridesPerPage - len(final)
	if remaining < 0 {
		remaining = 0
	}
	return writes, covered, remaining
}

func (h *SectionHandler) profilePageActiveSections(ctx context.Context, q SectionOverridesQuery) ([]*sections.PageSection, bool, error) {
	if h.sectionLister == nil && h.repo == nil {
		return nil, false, nil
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
		return nil, false, err
	}
	return active, true, nil
}

// chooseFeaturedWrite names the featured=true write that selects a row for the
// hero banner. A write that changes the stored selection wins over a stale
// echoed hero; among equals the earliest display position wins, matching
// KeepSingleFeatured.
func chooseFeaturedWrite(
	writes, existing []userstore.SectionOverride,
	active []*sections.PageSection,
	hasActive bool,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) (int, bool, error) {
	activeTypes := make(map[string]sections.SectionType, len(active))
	for _, section := range active {
		activeTypes[section.ID] = section.SectionType
	}
	var candidates, changed []int
	for i := range writes {
		w := &writes[i]
		ok, err := writeCanBeHero(w, activeTypes, hasActive, loadBase)
		if err != nil {
			return -1, false, err
		}
		if !ok {
			continue
		}
		candidates = append(candidates, i)
		stored, err := storedFeatured(w, existing, loadBase)
		if err != nil {
			return -1, false, err
		}
		if !stored {
			changed = append(changed, i)
		}
	}
	pool := candidates
	changedSelection := len(changed) > 0
	if changedSelection {
		pool = changed
	}
	if len(pool) == 0 {
		return -1, false, nil
	}
	best := pool[0]
	bestPos, err := writePosition(&writes[best], existing, loadBase)
	if err != nil {
		return -1, false, err
	}
	for _, i := range pool[1:] {
		pos, err := writePosition(&writes[i], existing, loadBase)
		if err != nil {
			return -1, false, err
		}
		if pos < bestPos {
			best, bestPos = i, pos
		}
	}
	return best, changedSelection, nil
}

func writeCanBeHero(
	w *userstore.SectionOverride,
	activeTypes map[string]sections.SectionType,
	hasActive bool,
	loadBase func(string) (*sections.PageSection, bool, error),
) (bool, error) {
	if w.Hidden || w.Removed || w.Featured == nil || !*w.Featured {
		return false, nil
	}
	if w.SectionID == "" {
		return sections.CanBeHero(userAddedSectionType(w)), nil
	}
	base, hasBase, err := loadBase(w.SectionID)
	if err != nil {
		return false, err
	}
	if hasBase {
		return base.Enabled && sections.CanBeHero(base.SectionType), nil
	}
	if !hasActive {
		return true, nil
	}
	sectionType, ok := activeTypes[w.SectionID]
	return ok && sections.CanBeHero(sectionType), nil
}

func storedFeatured(w *userstore.SectionOverride, existing []userstore.SectionOverride, loadBase func(string) (*sections.PageSection, bool, error)) (bool, error) {
	if old := findExistingOverride(w, existing); old != nil && old.Featured != nil {
		return *old.Featured, nil
	}
	if w.SectionID == "" {
		return false, nil
	}
	base, hasBase, err := loadBase(w.SectionID)
	if err != nil {
		return false, err
	}
	return hasBase && base.Enabled && base.Featured, nil
}

func writePosition(w *userstore.SectionOverride, existing []userstore.SectionOverride, loadBase func(string) (*sections.PageSection, bool, error)) (int, error) {
	if w.Position != nil {
		return *w.Position, nil
	}
	if old := findExistingOverride(w, existing); old != nil && old.Position != nil {
		return *old.Position, nil
	}
	if w.SectionID == "" {
		return 0, nil
	}
	base, hasBase, err := loadBase(w.SectionID)
	if err != nil {
		return 0, err
	}
	if hasBase {
		return base.Position, nil
	}
	return 0, nil
}

func findExistingOverride(w *userstore.SectionOverride, existing []userstore.SectionOverride) *userstore.SectionOverride {
	for i := range existing {
		o := &existing[i]
		if w.SectionID != "" && o.SectionID == w.SectionID {
			return o
		}
		if w.SectionID == "" && o.SectionID == "" && w.ID != "" && o.ID == w.ID {
			return o
		}
	}
	return nil
}

// turnsOffCurrentHero reports whether the save sets featured=false on the row
// currently showing the banner. Other featured rows left over from before the
// single-hero rule must be cleared too, or turning the banner off would reveal
// one of them.
func turnsOffCurrentHero(active []*sections.PageSection, existing []userstore.SectionOverride, writes []userstore.SectionOverride) bool {
	resolved := sections.Resolve(active, toSectionOverrides(existing))
	hero := ""
	for i := range resolved {
		if resolved[i].Featured {
			hero = resolved[i].ID
			break
		}
	}
	if hero == "" {
		return false
	}
	for i := range writes {
		w := &writes[i]
		if w.Hidden || w.Removed || w.Featured == nil || *w.Featured {
			continue
		}
		if w.SectionID != "" && w.SectionID == hero {
			return true
		}
		if w.SectionID == "" && w.ID == hero {
			return true
		}
	}
	return false
}

// clearUnwrittenAdminFeatured writes a Featured=false override for an active
// admin hero row that has no override in the save yet, within the page's
// override capacity.
func (h *SectionHandler) clearUnwrittenAdminFeatured(
	ctx context.Context,
	q SectionOverridesQuery,
	writes []userstore.SectionOverride,
	chosenSectionID string,
	active []*sections.PageSection,
	hasActive bool,
	covered map[string]bool,
	remaining int,
) ([]userstore.SectionOverride, error) {
	if !hasActive {
		return writes, nil
	}
	for _, section := range active {
		if remaining <= 0 {
			break
		}
		if !section.Featured || !sections.CanBeHero(section.SectionType) || section.ID == chosenSectionID {
			continue
		}
		if covered[section.ID] {
			continue
		}
		writes = append(writes, userstore.SectionOverride{
			ProfileID: q.ProfileID,
			Scope:     q.Scope,
			LibraryID: q.LibraryID,
			SectionID: section.ID,
			Featured:  new(false),
		})
		covered[section.ID] = true
		remaining--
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

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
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
	pageAccess pageAccessFunc,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) ([]userstore.SectionOverride, []userstore.SectionOverrideDemotion, *userstore.SectionOverrideHero, error) {
	active, hasActive, err := h.profilePageActiveSections(ctx, q)
	if err != nil {
		return nil, nil, nil, err
	}
	var filter catalog.AccessFilter
	if pageAccess != nil {
		filter, err = pageAccess(ctx, q.UserID)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	visibleActive := allowedPageSections(active, filter)
	hero := currentProfileHero(active, existing, filter)
	chosen, changedSelection, err := chooseFeaturedWrite(writes, existing, active, hasActive, hero, filter, loadBase)
	if err != nil {
		return nil, nil, nil, err
	}
	turningOff := hasActive && hero != "" && writeClearsHero(writes, hero)
	if turningOff && !changedSelection {
		chosen = -1
	}
	if chosen < 0 && !turningOff {
		return writes, nil, nil, nil
	}
	writes, demotions, covered, remaining, err := clearFinalFeatured(existing, listed, writes, chosen, loadBase)
	if err != nil {
		return nil, nil, nil, err
	}
	chosenSectionID := ""
	var heroChoice *userstore.SectionOverrideHero
	if chosen >= 0 {
		chosenSectionID = writes[chosen].SectionID
		heroChoice = &userstore.SectionOverrideHero{
			SectionID: writes[chosen].SectionID,
			ID:        writes[chosen].ID,
		}
	} else {
		heroChoice = &userstore.SectionOverrideHero{}
	}
	if !hasActive {
		visibleActive = nil
	}
	demotions, err = h.clearUnwrittenAdminFeatured(ctx, q, demotions, chosenSectionID, visibleActive, hasActive, covered, remaining)
	if err != nil {
		return nil, nil, nil, err
	}
	return writes, demotions, heroChoice, nil
}

// clearFinalFeatured applies the page's one-hero rule to the merged override
// result: the chosen hero keeps its flag, other writes are cleared in place,
// and kept overrides become featured demotions applied by the store under its
// lock so their other fields stay current. It returns the writes, demotions,
// covered admin rows, and the page's remaining override capacity.
func clearFinalFeatured(
	existing []userstore.SectionOverride,
	listed []string,
	writes []userstore.SectionOverride,
	chosen int,
	loadBase func(string) (*sections.PageSection, bool, error),
) ([]userstore.SectionOverride, []userstore.SectionOverrideDemotion, map[string]bool, int, error) {
	final, merged := mergeOverrides(existing, listed, writes)
	if !merged {
		return writes, nil, map[string]bool{}, 0, nil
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
	var demotions []userstore.SectionOverrideDemotion
	for i := range final {
		if i == finalChosen {
			continue
		}
		featured, err := featuredInPage(final[i], loadBase)
		if err != nil {
			return nil, nil, nil, 0, err
		}
		if !featured {
			continue
		}
		if i >= keptCount {
			writes[i-keptCount].Featured = new(false)
			continue
		}
		demotions = append(demotions, userstore.SectionOverrideDemotion{
			SectionID: final[i].SectionID,
			ID:        final[i].ID,
		})
	}
	remaining := userstore.MaxSectionOverridesPerPage - len(final)
	if remaining < 0 {
		remaining = 0
	}
	return writes, demotions, covered, remaining, nil
}

func mergeOverrides(
	existing []userstore.SectionOverride,
	listed []string,
	writes []userstore.SectionOverride,
) ([]userstore.SectionOverride, bool) {
	final, err := userstore.MergeSectionOverrides(existing, listed, writes)
	return final, err == nil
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
	currentHero string,
	filter catalog.AccessFilter,
	loadBase func(sectionID string) (*sections.PageSection, bool, error),
) (int, bool, error) {
	activeByID := make(map[string]*sections.PageSection, len(active))
	for _, section := range active {
		if section != nil {
			activeByID[section.ID] = section
		}
	}
	var candidates, changed []int
	for i := range writes {
		w := &writes[i]
		ok, err := writeCanBeHero(w, activeByID, hasActive, filter, loadBase)
		if err != nil {
			return -1, false, err
		}
		if !ok {
			continue
		}
		candidates = append(candidates, i)
		if hasActive {
			if overrideTarget(w) != currentHero {
				changed = append(changed, i)
			}
			continue
		}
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
	activeByID map[string]*sections.PageSection,
	hasActive bool,
	filter catalog.AccessFilter,
	loadBase func(string) (*sections.PageSection, bool, error),
) (bool, error) {
	if w.Hidden || w.Removed || w.Featured == nil || !*w.Featured {
		return false, nil
	}
	if w.SectionID == "" {
		if !sections.CanBeHero(userAddedSectionType(w)) {
			return false, nil
		}
		return sectionAllowedByAccess(sections.ResolvedSection{Config: userAddedConfig(w)}, filter), nil
	}
	return writeSectionCanBeHero(w, activeByID, hasActive, filter, loadBase)
}

func writeSectionCanBeHero(
	w *userstore.SectionOverride,
	activeByID map[string]*sections.PageSection,
	hasActive bool,
	filter catalog.AccessFilter,
	loadBase func(string) (*sections.PageSection, bool, error),
) (bool, error) {
	if hasActive {
		section, ok := activeByID[w.SectionID]
		if !ok || !sections.CanBeHero(section.SectionType) {
			return false, nil
		}
		return writeConfigAllowed(w, section.Config, filter), nil
	}
	base, hasBase, err := loadBase(w.SectionID)
	if err != nil {
		return false, err
	}
	if hasBase && (!base.Enabled || !sections.CanBeHero(base.SectionType)) {
		return false, nil
	}
	var baseConfig json.RawMessage
	if hasBase {
		baseConfig = base.Config
	}
	return writeConfigAllowed(w, baseConfig, filter), nil
}

// writeConfigAllowed checks the config the row will resolve to after this save:
// the write's config when it sets one, else the active admin section's config.
// Reads filter rows after applying overrides, so a profile override can make an
// admin row visible even when the admin config names a library the viewer cannot
// see (or hide one that names a library it can).
func writeConfigAllowed(w *userstore.SectionOverride, baseConfig json.RawMessage, filter catalog.AccessFilter) bool {
	cfg := baseConfig
	if w.Config != "" && w.Config != "null" {
		cfg = json.RawMessage(w.Config)
	}
	return sectionAllowedByAccess(sections.ResolvedSection{Config: cfg}, filter)
}

func userAddedConfig(w *userstore.SectionOverride) json.RawMessage {
	if w.UserConfig != "" {
		return json.RawMessage(w.UserConfig)
	}
	if w.Config != "" {
		return json.RawMessage(w.Config)
	}
	return nil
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

func overrideTarget(w *userstore.SectionOverride) string {
	if w.SectionID != "" {
		return w.SectionID
	}
	return w.ID
}

func currentProfileHero(active []*sections.PageSection, existing []userstore.SectionOverride, filter catalog.AccessFilter) string {
	resolved := sections.ResolveForSettings(active, toSectionOverrides(existing))
	resolved = filterResolvedSectionsByAccess(resolved, filter)
	sections.KeepSingleFeatured(resolved)
	for i := range resolved {
		if resolved[i].Featured {
			return resolved[i].ID
		}
	}
	return ""
}

// writeClearsHero reports whether the save sets featured=false on the row
// currently showing the banner. Other featured rows left over from before the
// single-hero rule must be cleared too, or turning the banner off would reveal
// one of them.
func writeClearsHero(writes []userstore.SectionOverride, hero string) bool {
	for i := range writes {
		w := &writes[i]
		if w.Hidden || w.Removed || w.Featured == nil || *w.Featured {
			continue
		}
		if overrideTarget(w) == hero {
			return true
		}
	}
	return false
}

// clearUnwrittenAdminFeatured adds a featured demotion for an active admin
// hero row that has no override in the save yet, within the page's override
// capacity. The store applies it to the latest merged override under its lock,
// creating a bare override only when none exists.
func (h *SectionHandler) clearUnwrittenAdminFeatured(
	ctx context.Context,
	q SectionOverridesQuery,
	demotions []userstore.SectionOverrideDemotion,
	chosenSectionID string,
	active []*sections.PageSection,
	hasActive bool,
	covered map[string]bool,
	remaining int,
) ([]userstore.SectionOverrideDemotion, error) {
	if !hasActive {
		return demotions, nil
	}
	for _, section := range active {
		if !section.Featured || !sections.CanBeHero(section.SectionType) || section.ID == chosenSectionID {
			continue
		}
		if covered[section.ID] {
			continue
		}
		if remaining <= 0 {
			return nil, apiError(http.StatusBadRequest, "override_limit",
				fmt.Sprintf("a page holds at most %d section overrides", userstore.MaxSectionOverridesPerPage))
		}
		demotions = append(demotions, userstore.SectionOverrideDemotion{
			SectionID: section.ID,
			Create:    true,
		})
		covered[section.ID] = true
		remaining--
	}
	return demotions, nil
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
func featuredInPage(o userstore.SectionOverride, loadBase func(string) (*sections.PageSection, bool, error)) (bool, error) {
	if o.SectionID == "" {
		if o.Featured == nil || !*o.Featured {
			return false, nil
		}
		return sections.CanBeHero(userAddedSectionType(&o)), nil
	}
	base, hasBase, err := loadBase(o.SectionID)
	if err != nil {
		return false, err
	}
	if hasBase && (!base.Enabled || !sections.CanBeHero(base.SectionType)) {
		return false, nil
	}
	if o.Featured != nil {
		return *o.Featured, nil
	}
	return hasBase && base.Featured, nil
}

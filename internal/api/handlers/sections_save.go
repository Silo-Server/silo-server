package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// sectionSave is one save of a profile's overrides for one page.
type sectionSave struct {
	q      SectionOverridesQuery
	listed []string
	writes []SectionOverrideWrite

	// Read before the store's transaction.
	libraryID   *int
	live        sections.SelectedPage
	editor      catalog.AccessFilter // see pageAccessFunc
	collections *sectionCollectionAccess

	// keptRefused maps an id to a profile-built row refuseNewProfileRow refuses
	// as a new one: it must already be saved on this page with the same recipe.
	keptRefused map[string]keptRow

	// The lists the saved rows need fetched, set by apply.
	trendingConfigs map[string]json.RawMessage
	seasonalConfigs []json.RawMessage
}

type keptRow struct {
	recipeType string
	refusal    error
}

// validateWrites checks what does not depend on the page or on what the
// profile has saved: ids, limits, library choices, and the recipe gate on
// profile-built rows.
func (s *sectionSave) validateWrites(isAdmin bool) error {
	s.keptRefused = make(map[string]keptRow)
	seenIDs := make(map[string]struct{}, len(s.writes))
	for i := range s.writes {
		o := &s.writes[i]
		if o.ID != "" {
			if _, exists := seenIDs[o.ID]; exists {
				return apiError(http.StatusBadRequest, "duplicate_override", "section override IDs must be unique")
			}
			seenIDs[o.ID] = struct{}{}
		}
		// The fetchers size their buffers from item_limit, so an unbounded
		// value lets one profile exhaust server memory on every home load.
		if o.ItemLimit != nil && *o.ItemLimit > sections.MaxItemLimit {
			return apiError(http.StatusBadRequest, "invalid_item_limit", fmt.Sprintf("item_limit must be at most %d", sections.MaxItemLimit))
		}
		// SectionID is the authoritative shape discriminator used by the resolver
		// and scheduled-demand scan. Canonicalize IsUserAdded to match it so a
		// contradictory payload cannot validate one config and execute another.
		o.IsUserAdded = o.SectionID == ""
		if !o.IsUserAdded {
			// A hidden or removed Continue Watching row's choice still
			// reaches Next Up, so every write is checked.
			if _, err := catalog.ParseLibraryChoice(o.Config); err != nil {
				return apiError(http.StatusBadRequest, "invalid_config", err.Error())
			}
			continue
		}

		// Prefer the explicit user_section_type; fall back to legacy section_type
		// for parity with resolveUserAdded.
		recipeType := o.UserSectionType
		if recipeType == "" {
			recipeType = o.SectionType
		}
		rec, ok := recipes.Get(recipeType)
		if !ok {
			return apiError(http.StatusBadRequest, "unknown_recipe", "section_type not registered: "+recipeType)
		}
		if refusal := refuseNewProfileRow(recipeType, isAdmin); refusal != nil {
			if o.ID == "" {
				return refusal
			}
			s.keptRefused[o.ID] = keptRow{recipeType: recipeType, refusal: refusal}
		}
		// Validate whichever config the resolver will actually use.
		cfg := o.UserConfig
		if len(cfg) == 0 {
			cfg = o.Config
		}
		if err := rec.Validate(cfg); err != nil {
			return apiError(http.StatusBadRequest, "invalid_config", err.Error())
		}
		if err := sections.ValidateLibraryChoice(sections.SectionType(recipeType), cfg); err != nil {
			return apiError(http.StatusBadRequest, "invalid_config", err.Error())
		}
		// A row of collections has no title to show as the hero.
		if !sections.CanBeHero(sections.SectionType(recipeType)) {
			o.Featured = nil
		}
	}
	return nil
}

// apply returns the page's overrides after the save, compared with the page
// the profile gets, or why the save is refused. It runs inside the store's
// transaction and reads nothing.
func (s *sectionSave) apply(ctx context.Context, saved userstore.SectionPage) ([]userstore.SectionOverride, error) {
	page, err := selectServerPage(ctx, saved.Freeze, s.q.Scope, s.libraryID, func() (sections.SelectedPage, error) { return s.live, nil })
	if err != nil {
		return nil, err
	}
	if s.listed != nil {
		if err := refuseListedIDCollision(page, allowedLibrariesFilter(ctx, s.editor), s.listed, saved.Overrides, s.writes); err != nil {
			return nil, err
		}
	}
	existingByID, savedByRow := indexOverrides(saved.Overrides)
	for id, kept := range s.keptRefused {
		old, ok := existingByID[id]
		if !ok || old.SectionID != "" || userAddedRecipe(old) != kept.recipeType {
			return nil, kept.refusal
		}
	}
	// The row an override changes: the profile's own copy when it is locked.
	adminSection := func(sectionID string) *sections.PageSection {
		return page.OverrideBase(userstore.SectionOverride{SectionID: sectionID, Scope: s.q.Scope, Lock: savedByRow[sectionID].Lock})
	}
	for _, o := range s.writes {
		if base := adminSection(o.SectionID); o.SectionID != "" && base != nil {
			if err := sections.ValidateLibraryChoice(base.SectionType, o.Config); err != nil {
				return nil, apiError(http.StatusBadRequest, "invalid_config", err.Error())
			}
		}
	}
	if err := s.collections.checkWrittenCollections(ctx, saved.Overrides, s.writes, adminSection); err != nil {
		return nil, err
	}

	written := s.storedWrites()
	s.dropShownHeroes(page, saved.Overrides, written)
	next, err := userstore.MergeSectionOverrides(saved.Overrides, s.listed, written)
	if err != nil {
		return nil, err
	}
	result := sections.NormalizeOverrides(page, saved.Overrides, next, len(next)-len(written))
	s.collectRefreshes(page, saved.Overrides, written, result)
	return result, nil
}

func indexOverrides(overrides []userstore.SectionOverride) (byID, byRow map[string]userstore.SectionOverride) {
	byID = make(map[string]userstore.SectionOverride, len(overrides))
	byRow = make(map[string]userstore.SectionOverride, len(overrides))
	for _, o := range overrides {
		byID[o.ID] = o
		byRow[o.SectionID] = o
	}
	return byID, byRow
}

func (s *sectionSave) storedWrites() []userstore.SectionOverride {
	overrides := make([]userstore.SectionOverride, len(s.writes))
	for i, o := range s.writes {
		overrides[i] = userstore.SectionOverride{
			ID:              o.ID,
			ProfileID:       s.q.ProfileID,
			Scope:           s.q.Scope,
			LibraryID:       s.q.LibraryID,
			SectionID:       o.SectionID,
			Position:        o.Position,
			Hidden:          o.Hidden,
			Removed:         o.Removed,
			SectionType:     o.SectionType,
			Title:           o.Title,
			Featured:        o.Featured,
			ItemLimit:       o.ItemLimit,
			Config:          string(o.Config),
			IsUserAdded:     o.IsUserAdded,
			UserSectionType: o.UserSectionType,
			UserConfig:      string(o.UserConfig),
			UserTitle:       o.UserTitle,
		}
	}
	return overrides
}

// dropShownHeroes clears featured false from a row that is not locked and was
// sent back whole, as the page showed it: without the banner, which another row
// had. That row may give it up in this very save. A client that sends only what
// the profile changed sends no title or item limit equal to the one shown.
func (s *sectionSave) dropShownHeroes(page sections.SelectedPage, saved, written []userstore.SectionOverride) {
	_, savedByRow := indexOverrides(saved)
	// A row that was only moved has a lock without a copy: it is not locked.
	locked := func(o userstore.SectionOverride) bool { return o.Lock != nil && o.Lock.Base != nil }
	var shown []sections.ResolvedSection
	for i := range written {
		o := &written[i]
		if o.SectionID == "" || o.Featured == nil || *o.Featured || o.ItemLimit == nil || locked(savedByRow[o.SectionID]) {
			continue
		}
		if shown == nil {
			shown = newProfilePage(page, saved).withRevokedLocks(s.editor).settingsRows(s.editor)
		}
		if slices.ContainsFunc(shown, func(row sections.ResolvedSection) bool {
			return row.ID == o.SectionID && !row.Featured && (row.Title == o.Title || row.ItemLimit == *o.ItemLimit)
		}) {
			o.Featured = nil
		}
	}
}

// collectRefreshes notes the trending and seasonal lists the saved rows show,
// so they are fetched now and not on the next scheduled refresh. A trending
// list the same saved row already showed is left out. result is the page's
// overrides after the save. A server row is judged by its entry there, not by
// what the client sent: the save drops fields that change nothing, and a row
// left without an entry shows the server's version.
func (s *sectionSave) collectRefreshes(page sections.SelectedPage, saved, written, result []userstore.SectionOverride) {
	s.trendingConfigs, s.seasonalConfigs = map[string]json.RawMessage{}, nil
	existingByID, savedByRow := indexOverrides(saved)
	_, resultByRow := indexOverrides(result)
	var rows []userstore.SectionOverride
	serverRows := map[string]struct{}{}
	for _, o := range written {
		if o.SectionID == "" {
			rows = append(rows, o)
		} else {
			serverRows[o.SectionID] = struct{}{}
		}
	}
	for id, o := range savedByRow {
		if _, stays := resultByRow[id]; id != "" && !stays && o.Lock != nil && o.Lock.Base != nil {
			serverRows[id] = struct{}{}
		}
	}
	for id := range serverRows {
		o, stays := resultByRow[id]
		if !stays {
			o = userstore.SectionOverride{ID: savedByRow[id].ID, SectionID: id, Scope: s.q.Scope}
		}
		rows = append(rows, o)
	}
	shown := func(o userstore.SectionOverride, byRow map[string]userstore.SectionOverride) (sections.SectionType, json.RawMessage) {
		if o.Hidden || o.Removed {
			return "", nil
		}
		if o.SectionID == "" {
			return sections.SectionType(userAddedRecipe(o)), json.RawMessage(storedOverrideConfig(o))
		}
		// A disabled row shows nothing.
		if row := page.Row(o.SectionID); row == nil || !row.Enabled {
			return "", nil
		}
		o.Lock = byRow[o.SectionID].Lock
		base := page.OverrideBase(o)
		return base.SectionType, sections.EffectiveOverrideConfig(base, json.RawMessage(o.Config))
	}
	for _, o := range rows {
		rowType, config := shown(o, resultByRow)
		switch rowType {
		case sections.SectionSeasonalThemed:
			s.seasonalConfigs = append(s.seasonalConfigs, config)
		case sections.SectionTrendingDiscover:
			key := sections.CanonicalTrendingConfigKey(config)
			if old, ok := existingByID[o.ID]; ok {
				if oldType, oldConfig := shown(old, savedByRow); oldType == rowType && sections.CanonicalTrendingConfigKey(oldConfig) == key {
					continue
				}
			}
			s.trendingConfigs[key] = config
		}
	}
}

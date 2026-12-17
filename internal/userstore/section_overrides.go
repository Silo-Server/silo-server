package userstore

import "errors"

// MaxSectionOverridesPerPage bounds one profile's stored entries on one page
// after a scoped save. The v2 contract caps a request's overrides at the same
// number, so a whole-page save never exceeds it.
const MaxSectionOverridesPerPage = 500

// SectionOverrideDemotion asks a section-override save to set Featured=false
// on one merged entry after applying the save's writes. SectionID names an
// admin row and ID names a profile-built row. Create adds the override when
// the merged page has none for that row. Other fields and CreatedAt of an
// existing entry are kept; UpdatedAt moves to the save time.
type SectionOverrideDemotion struct {
	SectionID string
	ID        string
	Create    bool
}

// SectionOverrideHero names the merged profile override that keeps
// Featured=true while every other featured profile override is cleared under
// the save lock. An unnamed hero clears them all, for a save that turns the
// page's hero off.
type SectionOverrideHero struct {
	SectionID string
	ID        string
}

// DemoteCompetingHeroes clears Featured on every merged override except hero.
// It is called under the store's section-override lock after applying a hero
// selection, so a competing hero override saved concurrently is cleared
// together with the save that supersedes it.
func DemoteCompetingHeroes(overrides []SectionOverride, hero SectionOverrideHero, now string) {
	for i := range overrides {
		entry := &overrides[i]
		if entry.Featured == nil || !*entry.Featured {
			continue
		}
		if hero.SectionID != "" {
			if entry.SectionID == hero.SectionID {
				continue
			}
		} else if hero.ID != "" && entry.SectionID == "" && entry.ID == hero.ID {
			continue
		}
		featured := false
		entry.Featured = &featured
		entry.UpdatedAt = now
	}
}

var (
	// ErrSectionOverrideIDInUse refuses a scoped save whose write reuses the
	// id of a stored entry the save keeps.
	ErrSectionOverrideIDInUse = errors.New("section override id is used by a kept entry")
	// ErrSectionOverrideLimit refuses a scoped save whose result would hold
	// more than MaxSectionOverridesPerPage entries.
	ErrSectionOverrideLimit = errors.New("section override limit exceeded")
)

// MergeSectionOverrides returns the entries one profile holds on one page
// after a save.
//
// A nil listed is a whole-page save: the result is writes.
//
// Otherwise the save replaces only the rows it names. An admin entry (one with
// a SectionID) is matched by its SectionID when listed holds it or an admin
// write names it; a profile-built entry (no SectionID) is matched by its ID
// when listed holds it or a profile-built write names it. The kept entries
// are the stored ones that are not matched, in stored order with every field
// and stamp unchanged; the result is the kept entries, then writes in request
// order. A write with an empty ID names no entry.
//
// The merge refuses with ErrSectionOverrideIDInUse when a write's ID equals a
// kept entry's ID, and with ErrSectionOverrideLimit when the result exceeds
// MaxSectionOverridesPerPage. A refusal returns a nil result.
func MergeSectionOverrides(stored []SectionOverride, listed []string, writes []SectionOverride) ([]SectionOverride, error) {
	// A whole-page save keeps today's store contract: the request is the page,
	// and the API already caps it at MaxSectionOverridesPerPage.
	if listed == nil {
		return writes, nil
	}

	listedKeys := make(map[string]struct{}, len(listed))
	for _, key := range listed {
		listedKeys[key] = struct{}{}
	}
	// A write names an admin entry by its section and a profile-built entry by
	// its id; a write with no id names no entry.
	namedSections := make(map[string]struct{}, len(writes))
	namedIDs := make(map[string]struct{}, len(writes))
	for _, w := range writes {
		switch {
		case w.SectionID != "":
			namedSections[w.SectionID] = struct{}{}
		case w.ID != "":
			namedIDs[w.ID] = struct{}{}
		}
	}

	kept := make([]SectionOverride, 0, len(stored))
	keptIDs := make(map[string]struct{}, len(stored))
	for _, s := range stored {
		key, named := s.ID, namedIDs
		if s.SectionID != "" {
			key, named = s.SectionID, namedSections
		}
		_, isListed := listedKeys[key]
		_, isNamed := named[key]
		if isListed || isNamed {
			continue
		}
		kept = append(kept, s)
		keptIDs[s.ID] = struct{}{}
	}
	for _, w := range writes {
		if _, clash := keptIDs[w.ID]; w.ID != "" && clash {
			return nil, ErrSectionOverrideIDInUse
		}
	}
	if len(kept)+len(writes) > MaxSectionOverridesPerPage {
		return nil, ErrSectionOverrideLimit
	}
	return append(kept, writes...), nil
}

// ApplyFeaturedDemotions applies demotions to the merged overrides of one
// profile's page. It is called under the store's section-override lock so a
// demotion of a kept entry never replaces fields another save changed since
// the caller read the page. New entries get the save time as their stamps and
// the result is refused with ErrSectionOverrideLimit when it would grow past
// MaxSectionOverridesPerPage.
func ApplyFeaturedDemotions(
	overrides []SectionOverride,
	demotions []SectionOverrideDemotion,
	profileID, scope, libraryID, now string,
	newID func() string,
) ([]SectionOverride, error) {
	matches := func(o SectionOverride, d SectionOverrideDemotion) bool {
		if d.SectionID != "" {
			return o.SectionID == d.SectionID
		}
		return d.ID != "" && o.SectionID == "" && o.ID == d.ID
	}
	for _, demotion := range demotions {
		index := -1
		for i := range overrides {
			if matches(overrides[i], demotion) {
				index = i
				break
			}
		}
		if index >= 0 {
			entry := &overrides[index]
			if entry.Featured != nil && !*entry.Featured {
				continue
			}
			featured := false
			entry.Featured = &featured
			entry.UpdatedAt = now
			continue
		}
		if !demotion.Create {
			continue
		}
		if len(overrides) >= MaxSectionOverridesPerPage {
			return nil, ErrSectionOverrideLimit
		}
		id := demotion.ID
		if id == "" {
			id = newID()
		}
		featured := false
		overrides = append(overrides, SectionOverride{
			ID:        id,
			ProfileID: profileID,
			Scope:     scope,
			LibraryID: libraryID,
			SectionID: demotion.SectionID,
			Featured:  &featured,
			CreatedAt: now,
			UpdatedAt: now,
		})
	}
	return overrides, nil
}

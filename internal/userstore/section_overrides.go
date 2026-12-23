package userstore

import "errors"

// MaxSectionOverridesPerPage bounds one profile's stored entries on one page
// after a scoped save. The v2 contract caps a request's overrides at the same
// number, so a whole-page save never exceeds it.
const MaxSectionOverridesPerPage = 500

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

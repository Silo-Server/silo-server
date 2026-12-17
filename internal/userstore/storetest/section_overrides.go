package storetest

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Stamps the scoped section-override test writes over both stored entries, so a
// save that rewrote a kept entry's stamps to the current time is visible.
const (
	scopedOverrideCreatedAt = "2020-01-02T03:04:05Z"
	scopedOverrideUpdatedAt = "2020-01-03T03:04:05Z"
)

// scopedOverrideSectionID is the admin section E1 customizes and the scoped
// saves list and write.
const scopedOverrideSectionID = "sec-1"

// SectionOverrideBackdater sets both stamps of the stored entries ids, which
// belong to profileID on one page. The store has no way to save a stamp, so
// each backend rewrites its own storage.
type SectionOverrideBackdater func(t *testing.T, profileID, scope, libraryID string, ids []string, createdAt, updatedAt string)

// RunScopedSectionOverrideSave checks a save that lists rows (listed non-nil)
// on one store: the entry it neither lists nor names comes back with every
// field and both stamps unchanged, and a save the merge refuses leaves the
// stored set as it was. newStore returns a fresh store; backdate rewrites
// that store's stamps. It catches a scoped save that deletes or rewrites rows
// outside its scope, and a refusal that writes anyway.
func RunScopedSectionOverrideSave(t *testing.T, newStore func(*testing.T) userstore.UserStore, backdate SectionOverrideBackdater) {
	const profileID, scope, libraryID = "p-scoped", "home", ""
	ctx := t.Context()
	store := newStore(t)

	// E1 customizes an admin section; E2 is a profile-built row.
	position := 3
	e1 := userstore.SectionOverride{ID: "e1", SectionID: scopedOverrideSectionID, Hidden: true, Title: "Mine"}
	e2 := userstore.SectionOverride{
		ID: "e2", Position: &position, Title: "Gems", IsUserAdded: true,
		UserSectionType: "hidden_gems", UserConfig: `{"library_ids":[3]}`, UserTitle: "Gems",
	}
	if err := store.SaveSectionOverrides(ctx, profileID, scope, libraryID, nil, []userstore.SectionOverride{e1, e2}); err != nil {
		t.Fatalf("seed whole-page save: %v", err)
	}
	backdate(t, profileID, scope, libraryID, []string{"e1", "e2"}, scopedOverrideCreatedAt, scopedOverrideUpdatedAt)

	seeded := listPage(t, store, profileID, scope, libraryID)
	stored2, ok := findOverride(seeded, "e2")
	if !ok || len(seeded) != 2 {
		t.Fatalf("seeded page = %+v, want e1 and e2", seeded)
	}
	if stored2.CreatedAt != scopedOverrideCreatedAt || stored2.UpdatedAt != scopedOverrideUpdatedAt {
		t.Fatalf("backdated e2 stamps = %q, %q; the backdater did not take effect", stored2.CreatedAt, stored2.UpdatedAt)
	}

	// Listing sec-1 and writing a replacement for it keeps e2 untouched.
	replacement := userstore.SectionOverride{ID: "e1-new", SectionID: scopedOverrideSectionID, Title: "Renamed"}
	if err := store.SaveSectionOverrides(ctx, profileID, scope, libraryID, []string{scopedOverrideSectionID}, []userstore.SectionOverride{replacement}); err != nil {
		t.Fatalf("scoped save: %v", err)
	}
	got := listPage(t, store, profileID, scope, libraryID)
	if len(got) != 2 {
		t.Errorf("page after the scoped save has %d entries, want e2 and the replacement: %+v", len(got), got)
	}
	if kept, ok := findOverride(got, "e2"); !ok || !reflect.DeepEqual(kept, stored2) {
		t.Errorf("kept entry e2 = %+v (found %v), want it unchanged: %+v", kept, ok, stored2)
	}
	if _, ok := findOverride(got, "e1"); ok {
		t.Errorf("the listed entry e1 is still stored after its replacement was written")
	}
	if written, ok := findOverride(got, "e1-new"); !ok || written.Title != "Renamed" {
		t.Errorf("replacement = %+v (found %v), want title Renamed", written, ok)
	}

	// A write that reuses the id of an entry the save keeps is refused, and
	// nothing changes, kept stamps included.
	before := listPage(t, store, profileID, scope, libraryID)
	err := store.SaveSectionOverrides(ctx, profileID, scope, libraryID, []string{}, []userstore.SectionOverride{{ID: "e2", SectionID: "sec-2"}})
	if !errors.Is(err, userstore.ErrSectionOverrideIDInUse) {
		t.Fatalf("scoped save reusing a kept id = %v, want ErrSectionOverrideIDInUse", err)
	}
	if after := listPage(t, store, profileID, scope, libraryID); !reflect.DeepEqual(after, before) {
		t.Errorf("page after the refused save = %+v, want it unchanged: %+v", after, before)
	}

	// Featured demotions apply to the latest kept entries under the store lock:
	// they clear featured, keep other fields, preserve CreatedAt, and stamp
	// UpdatedAt. A Create demotion appends an override only when none matches.
	const demoteProfile = "p-demoted"
	featured := true
	d1 := userstore.SectionOverride{ID: "d1", SectionID: "sec-d", Title: "Kept", Hidden: true, Featured: &featured}
	u1 := userstore.SectionOverride{
		ID: "u1", Position: &position, Title: "Gems", IsUserAdded: true,
		UserSectionType: "hidden_gems", UserConfig: `{"library_ids":[3]}`, UserTitle: "Gems", Featured: &featured,
	}
	if err := store.SaveSectionOverrides(ctx, demoteProfile, scope, libraryID, nil, []userstore.SectionOverride{d1, u1}); err != nil {
		t.Fatalf("seed demotion page: %v", err)
	}
	backdate(t, demoteProfile, scope, libraryID, []string{"d1", "u1"}, scopedOverrideCreatedAt, scopedOverrideUpdatedAt)
	demotions := []userstore.SectionOverrideDemotion{
		{SectionID: "sec-d", Create: true},
		{ID: "u1"},
		{SectionID: "sec-new", Create: true},
	}
	if err := store.SaveSectionOverridesWithDemotions(ctx, demoteProfile, scope, libraryID, []string{}, nil, demotions, nil); err != nil {
		t.Fatalf("save with demotions: %v", err)
	}
	demoted := listPage(t, store, demoteProfile, scope, libraryID)
	if len(demoted) != 3 {
		t.Fatalf("page after demotions has %d entries, want 3: %+v", len(demoted), demoted)
	}
	gotD1, ok := findOverride(demoted, "d1")
	if !ok || gotD1.Title != "Kept" || !gotD1.Hidden || gotD1.Featured == nil || *gotD1.Featured {
		t.Errorf("kept admin override after demotion = %+v (found %v), want fields kept and featured false", gotD1, ok)
	}
	if gotD1.CreatedAt != scopedOverrideCreatedAt || gotD1.UpdatedAt == scopedOverrideUpdatedAt {
		t.Errorf("kept admin override stamps = %q, %q; want CreatedAt %q and UpdatedAt moved", gotD1.CreatedAt, gotD1.UpdatedAt, scopedOverrideCreatedAt)
	}
	gotU1, ok := findOverride(demoted, "u1")
	if !ok || gotU1.UserTitle != "Gems" || gotU1.UserConfig != `{"library_ids":[3]}` || gotU1.Featured == nil || *gotU1.Featured {
		t.Errorf("kept profile override after demotion = %+v (found %v), want fields kept and featured false", gotU1, ok)
	}
	var gotNew userstore.SectionOverride
	var foundNew bool
	for _, o := range demoted {
		if o.SectionID == "sec-new" {
			gotNew, foundNew = o, true
		}
	}
	if !foundNew || gotNew.ID == "" || gotNew.Featured == nil || *gotNew.Featured || gotNew.CreatedAt == "" || gotNew.UpdatedAt == "" {
		t.Errorf("new demotion override = %+v (found %v), want a stamped entry with featured false", gotNew, foundNew)
	}

	// A whole-page save applies its demotions too.
	const wholeProfile = "p-demoted-whole"
	wholeWrite := userstore.SectionOverride{ID: "w1", SectionID: "sec-w", Title: "W", Featured: &featured}
	if err := store.SaveSectionOverridesWithDemotions(ctx, wholeProfile, scope, libraryID, nil,
		[]userstore.SectionOverride{wholeWrite}, []userstore.SectionOverrideDemotion{{SectionID: "sec-new2", Create: true}}, nil); err != nil {
		t.Fatalf("whole-page save with demotion: %v", err)
	}
	whole := listPage(t, store, wholeProfile, scope, libraryID)
	if len(whole) != 2 {
		t.Fatalf("whole-page page after demotion has %d entries, want 2: %+v", len(whole), whole)
	}
	if kept, ok := findOverride(whole, "w1"); !ok || kept.Featured == nil || !*kept.Featured {
		t.Errorf("whole-page write = %+v (found %v), want featured true", kept, ok)
	}
	var wholeNew userstore.SectionOverride
	foundNew = false
	for _, o := range whole {
		if o.SectionID == "sec-new2" {
			wholeNew, foundNew = o, true
		}
	}
	if !foundNew || wholeNew.Featured == nil || *wholeNew.Featured {
		t.Errorf("whole-page demotion override = %+v (found %v), want featured false", wholeNew, foundNew)
	}

	// A scoped hero selection clears every competing featured override under
	// the store lock, preserving the fields of an entry another save added.
	const competingProfile = "p-competing-heroes"
	oldHero := userstore.SectionOverride{ID: "ch1", SectionID: "sec-ch1", Title: "Competing", Featured: &featured}
	if err := store.SaveSectionOverrides(ctx, competingProfile, scope, libraryID, nil, []userstore.SectionOverride{oldHero}); err != nil {
		t.Fatalf("seed competing hero: %v", err)
	}
	newHero := userstore.SectionOverride{ID: "ch2", SectionID: "sec-ch2", Title: "New", Featured: &featured}
	heroChoice := &userstore.SectionOverrideHero{SectionID: "sec-ch2"}
	if err := store.SaveSectionOverridesWithDemotions(ctx, competingProfile, scope, libraryID, []string{}, []userstore.SectionOverride{newHero}, nil, heroChoice); err != nil {
		t.Fatalf("save competing hero: %v", err)
	}
	competing := listPage(t, store, competingProfile, scope, libraryID)
	if len(competing) != 2 {
		t.Fatalf("page after competing hero save has %d entries, want 2: %+v", len(competing), competing)
	}
	if gotOld, ok := findOverride(competing, "ch1"); !ok || gotOld.Title != "Competing" || gotOld.Featured == nil || *gotOld.Featured {
		t.Errorf("competing hero = %+v (found %v), want fields kept and featured false", gotOld, ok)
	}
	if gotNew, ok := findOverride(competing, "ch2"); !ok || gotNew.Featured == nil || !*gotNew.Featured {
		t.Errorf("chosen hero = %+v (found %v), want featured true", gotNew, ok)
	}
}

func listPage(t *testing.T, store userstore.UserStore, profileID, scope, libraryID string) []userstore.SectionOverride {
	t.Helper()
	rows, err := store.ListSectionOverrides(t.Context(), profileID, scope, libraryID)
	if err != nil {
		t.Fatalf("ListSectionOverrides: %v", err)
	}
	return rows
}

func findOverride(rows []userstore.SectionOverride, id string) (userstore.SectionOverride, bool) {
	for _, row := range rows {
		if row.ID == id {
			return row, true
		}
	}
	return userstore.SectionOverride{}, false
}

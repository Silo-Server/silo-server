package handlers

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestProfileSectionSettingsRejectInaccessibleLibrary(t *testing.T) {
	for name, scope := range map[string]access.Scope{
		"outside allowlist": {AllowedLibraryIDs: []int{2}},
		"empty allowlist":   {AllowedLibraryIDs: []int{}},
		"disabled":          {DisabledLibraryIDs: []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := access.SetScope(t.Context(), scope)
			// No repositories are wired: rejection must precede any read or write.
			h := &SectionHandler{}
			q := SectionOverridesQuery{UserID: 1, ProfileID: "p1", Scope: "library", LibraryID: "1"}
			_, listErr := h.ListProfileOverrides(ctx, q)
			saveErr := h.SaveProfileOverrides(ctx, q, nil, nil)
			resetErr := h.ResetProfileOverrides(ctx, q)
			_, resolveErr := h.ResolveProfileSectionSettings(ctx, 1, "p1", "library", new(1), catalog.AccessFilter{})
			for operation, err := range map[string]error{"list": listErr, "replace": saveErr, "reset": resetErr, "resolve": resolveErr} {
				apiErr, ok := errors.AsType[*APIError](err)
				if !ok || apiErr.Status != 404 {
					t.Errorf("%s error=%v, want 404", operation, err)
				}
			}
		})
	}
}

// TestScopedSaveKeepsRowsOutsideTheEditorsRead walks the sequence that lost
// overrides: the editor reads settings while an admin row is off and while two
// rows are in a library the viewer cannot see, then saves. A save that lists
// what the read returned must keep the saved override of every row the read
// left out. It catches a save that replaces the whole page, and a write-time
// check of the admin row's enabled flag (the row is back on at save time).
func TestScopedSaveKeepsRowsOutsideTheEditorsRead(t *testing.T) {
	const profileID = "p-1"
	hiddenLibraryConfig := json.RawMessage(`{"filter_library_ids":[9]}`)
	rowA := &sections.PageSection{ID: "adm-a", Scope: "home", Position: 0, SectionType: sections.SectionContinueWatching, Title: "A", Enabled: true}
	rowB := &sections.PageSection{ID: "adm-b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true}
	rowC := &sections.PageSection{ID: "adm-c", Scope: "home", Position: 2, SectionType: sections.SectionRecentlyAdded, Title: "C", Config: hiddenLibraryConfig, Enabled: true}
	store := newAccountProfileStore(t, "scoped", profileID)
	h := &SectionHandler{
		sectionLister: &stubSectionScopeLister{all: []*sections.PageSection{rowA, rowB, rowC}},
		StoreProvider: accountStores{1: store},
	}

	four := 4
	if err := store.SaveSectionOverrides(t.Context(), profileID, "home", "", nil, []userstore.SectionOverride{
		{ID: "ov-a", SectionID: "adm-a", Hidden: true, Title: "Mine", Position: &four},
		{ID: "ov-c", SectionID: "adm-c", Hidden: true, Title: "C mine"},
		{ID: "ov-d", Position: &four, IsUserAdded: true, UserSectionType: string(sections.SectionRecentlyAdded), UserTitle: "D", UserConfig: string(hiddenLibraryConfig)},
	}); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}
	seeded, err := store.ListSectionOverrides(t.Context(), profileID, "home", "")
	if err != nil {
		t.Fatalf("read seeded overrides: %v", err)
	}

	// The viewer may see library 1 only; A is turned off.
	filter := catalog.AccessFilter{UserID: 1, ProfileID: profileID, AllowedLibraryIDs: []int{1}}
	rowA.Enabled = false
	read, err := h.ResolveProfileSectionSettings(t.Context(), 1, profileID, "home", nil, filter)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var listed []string
	for _, row := range read {
		listed = append(listed, row.ID)
	}
	if !slices.Equal(listed, []string{"adm-b"}) {
		t.Fatalf("settings read lists %v, want only adm-b (A is off; C and D are in a library the viewer cannot see)", listed)
	}

	// A is back on before the save; the save lists what the read returned.
	rowA.Enabled = true
	q := SectionOverridesQuery{UserID: 1, ProfileID: profileID, Scope: "home"}
	if err := h.SaveProfileOverrides(t.Context(), q, listed, []SectionOverrideWrite{{SectionID: "adm-b", Hidden: true}}); err != nil {
		t.Fatalf("scoped save: %v", err)
	}

	got, err := store.ListSectionOverrides(t.Context(), profileID, "home", "")
	if err != nil {
		t.Fatalf("read back overrides: %v", err)
	}
	for _, id := range []string{"ov-a", "ov-c", "ov-d"} {
		want := overrideByID(seeded, id)
		have := overrideByID(got, id)
		if have == nil || !reflect.DeepEqual(have, want) {
			t.Errorf("override %s = %+v, want it unchanged: %+v", id, have, want)
		}
	}
	var hiddenB bool
	for _, o := range got {
		if o.SectionID == "adm-b" && o.Hidden {
			hiddenB = true
		}
	}
	if !hiddenB {
		t.Errorf("overrides after the save = %+v, want adm-b hidden", got)
	}
}

func overrideByID(rows []userstore.SectionOverride, id string) *userstore.SectionOverride {
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	return nil
}

// TestAccessFilterKeepsAHeroTheViewerSees pins the hero banner after the
// access filter: when the page's hero is a row of a library the viewer
// cannot see, the next featured row they do see takes the banner.
func TestAccessFilterKeepsAHeroTheViewerSees(t *testing.T) {
	admin := []*sections.PageSection{
		{ID: "private", Position: 0, SectionType: sections.SectionRecentlyAdded, Featured: true, Enabled: true, Config: json.RawMessage(`{"filter_library_ids":[7]}`)},
		{ID: "shared", Position: 1, SectionType: sections.SectionRecentlyAdded, Featured: true, Enabled: true},
		{ID: "later", Position: 2, SectionType: sections.SectionRecentlyAdded, Featured: true, Enabled: true},
	}
	visible := filterResolvedSectionsByAccess(sections.Resolve(admin, nil), catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	var heroes []string
	for _, s := range visible {
		if s.Featured {
			heroes = append(heroes, s.ID)
		}
	}
	if !slices.Equal(heroes, []string{"shared"}) {
		t.Fatalf("featured rows the viewer sees = %v, want [shared]", heroes)
	}
}

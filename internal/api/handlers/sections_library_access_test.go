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
// some of those rows must keep the saved override of every row it leaves out.
// It catches a save that replaces the whole page, and a write-time check of the
// admin row's enabled flag (the row is back on at save time).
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
	if !slices.Equal(listed, []string{"adm-b", "ov-d"}) {
		t.Fatalf("settings read lists %v, want adm-b and the profile's own D (A is off; the administrator put C in a library the viewer cannot see)", listed)
	}

	// A is back on before the save, which lists only B.
	rowA.Enabled = true
	q := SectionOverridesQuery{UserID: 1, ProfileID: profileID, Scope: "home"}
	if err := h.SaveProfileOverrides(t.Context(), q, []string{"adm-b"}, []SectionOverrideWrite{{SectionID: "adm-b", Hidden: true}}); err != nil {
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

// A row out of the viewer's reach by the profile's own library choice stays in
// Settings, where the choice can be changed, without taking the hero banner
// from a row Home shows. A row the administrator limited to such a library
// stays out: its title can name the library.
func TestProfileSettingsKeepRowsTheProfileLimitedItself(t *testing.T) {
	const profileID = "p-1"
	admin := func(id, config string) *sections.PageSection {
		return &sections.PageSection{ID: id, Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: id, Enabled: true, Config: json.RawMessage(config)}
	}
	open, chosen, private, both := admin("open", `{}`), admin("chosen", `{}`), admin("private", `{"filter_library_ids":[9]}`), admin("private-chosen", `{"filter_library_ids":[9]}`)
	// A choice of every library must not bring the row back with library 9's id.
	widened := admin("private-widened", `{"filter_library_ids":[9]}`)
	open.Position, open.Featured = 1, true
	store := newAccountProfileStore(t, "limited", profileID)
	h := &SectionHandler{sectionLister: &stubSectionScopeLister{all: []*sections.PageSection{chosen, open, private, both, widened}}, StoreProvider: accountStores{1: store}}
	const onlyNine = `{"library_choice":{"mode":"only","library_ids":[9]}}`
	yes, two, three := true, 2, 3
	if err := store.SaveSectionOverrides(t.Context(), profileID, "home", "", nil, []userstore.SectionOverride{
		{ID: "o-chosen", SectionID: "chosen", Featured: &yes, Config: onlyNine},
		{ID: "o-both", SectionID: "private-chosen", Config: onlyNine},
		{ID: "o-widened", SectionID: "private-widened", Config: `{"library_choice":{"mode":"all"}}`},
		{ID: "own", Position: &two, IsUserAdded: true, UserSectionType: string(sections.SectionRecentlyAdded), UserTitle: "Own", UserConfig: onlyNine},
		{ID: "own-older", Position: &three, IsUserAdded: true, UserSectionType: string(sections.SectionRecentlyAdded), UserTitle: "Older", UserConfig: `{"filter_library_ids":[9]}`},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := h.ResolveProfileSectionSettings(t.Context(), 1, profileID, "home", nil, catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	if err != nil {
		t.Fatal(err)
	}
	var got, heroes []string
	for _, row := range rows {
		got = append(got, row.ID)
		if row.Featured {
			heroes = append(heroes, row.ID)
		}
	}
	if want := []string{"chosen", "open", "own", "own-older"}; !slices.Equal(got, want) {
		t.Errorf("settings rows = %v, want %v", got, want)
	}
	if !slices.Equal(heroes, []string{"open"}) {
		t.Errorf("hero rows = %v, want the one Home shows", heroes)
	}
}

package sections

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestScopeHomeRows(t *testing.T) {
	everyLibrary := []int{1, 2, 3}
	everyType := map[int]string{1: "movies", 2: "TV", 3: "mixed"}
	noTV := map[int]string{1: "movies", 2: "TV", 3: "audiobooks"}
	for _, tc := range []struct {
		name         string
		sectionType  SectionType
		config       string
		homeExcluded []int
		viewer       catalog.AccessFilter
		types        map[int]string // else everyType
		disabled     int
		want         []int // nil: the row is left on its ordinary path
		dropped      bool
	}{
		{name: "nothing left out", config: `{"media_scope":"manga"}`, types: noTV},
		{name: "older include filter alone", config: `{"filter_library_ids":[1]}`},
		{name: "except", config: `{"library_choice":{"mode":"except","library_ids":[1]}}`, want: []int{2, 3}},
		{name: "only", config: `{"library_choice":{"mode":"only","library_ids":[1]}}`, want: []int{1}},
		{name: "home-wide", config: `{}`, homeExcluded: []int{2}, want: []int{1, 3}},
		{name: "home-wide within an older include filter", config: `{"filter_library_ids":[1,2]}`, homeExcluded: []int{2}, want: []int{1}},
		{name: "home-wide wins over only", config: `{"library_choice":{"mode":"only","library_ids":[1,2]}}`, homeExcluded: []int{2}, want: []int{1}},
		{name: "home-wide leaves only nothing", config: `{"library_choice":{"mode":"only","library_ids":[2]}}`, homeExcluded: []int{2}, dropped: true},
		{name: "only cannot widen access", config: `{"library_choice":{"mode":"only","library_ids":[2,3]}}`,
			viewer: catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}}, want: []int{2}},
		{name: "only an inaccessible library", config: `{"library_choice":{"mode":"only","library_ids":[3]}}`,
			viewer: catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}}, dropped: true},
		{name: "a library the profile hid stays hidden", config: `{"library_choice":{"mode":"except","library_ids":[1]}}`,
			viewer: catalog.AccessFilter{DisabledLibraryIDs: []int{2}}, want: []int{3}},
		{name: "a disabled library keeps no title", config: `{}`, homeExcluded: []int{1}, disabled: 3, want: []int{2}},
		{name: "a disabled library keeps no title for a restricted viewer", config: `{"library_choice":{"mode":"except","library_ids":[1]}}`, disabled: 3,
			viewer: catalog.AccessFilter{AllowedLibraryIDs: everyLibrary}, want: []int{2}},
		{name: "a disabled library keeps no row", config: `{"library_choice":{"mode":"only","library_ids":[3]}}`, disabled: 3, dropped: true},
		{name: "only every library, one of them disabled", config: `{"library_choice":{"mode":"only","library_ids":[1,2,3]}}`, disabled: 3, want: []int{1, 2}},
		{name: "a choice extended by a later version", config: `{"library_choice":{"mode":"except","library_ids":[1],"new":true}}`, want: []int{2, 3}},
		{name: "leaving out a disabled library", config: `{}`, homeExcluded: []int{3}, disabled: 3, want: []int{1, 2}},
		{name: "nothing left out beside a disabled library", config: `{"filter_library_ids":[1]}`, disabled: 3},
		{name: "deleted libraries leave nothing out", config: `{"library_choice":{"mode":"except","library_ids":[9]}}`, homeExcluded: []int{8}},
		{name: "no library left for shows", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: noTV, dropped: true},
		{name: "no library left for a restricted viewer's shows", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: noTV,
			viewer: catalog.AccessFilter{AllowedLibraryIDs: everyLibrary}, dropped: true},
		{name: "a library left for shows", config: `{"media_scope":"series"}`, homeExcluded: []int{1}, types: noTV, want: []int{2, 3}},
		{name: "a mixed library may hold anything", config: `{"media_scope":"manga"}`, homeExcluded: []int{1, 2}, want: []int{3}},
		{name: "a library of unknown type may hold anything", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: map[int]string{1: "movies", 2: "tv", 3: "comics"}, want: []int{1, 3}},
		{name: "media type with an explicit all", config: `{"media_scope":"manga","library_choice":{"mode":"all"}}`, types: noTV},
		{name: "a chosen library of another type", config: `{"media_scope":"series","library_choice":{"mode":"only","library_ids":[1]}}`, types: noTV, dropped: true},
		{name: "a row of collections", sectionType: SectionCollectionPosters, config: `{}`, homeExcluded: everyLibrary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sectionType := tc.sectionType
			if sectionType == "" {
				sectionType = SectionRecentlyAdded
			}
			row := ResolvedSection{ID: "row", SectionType: sectionType, Config: json.RawMessage(tc.config)}
			reads := 0
			got, err := ScopeHomeRows([]ResolvedSection{row, row}, tc.homeExcluded, tc.viewer, func() (map[int]catalog.FolderKind, error) {
				reads++
				types := everyType
				if tc.types != nil {
					types = tc.types
				}
				kinds := map[int]catalog.FolderKind{}
				for id, libraryType := range types {
					kinds[id] = catalog.FolderKind{Type: libraryType, Enabled: id != tc.disabled}
				}
				return kinds, nil
			})
			if reads > 1 {
				t.Fatalf("listed the libraries %d times", reads)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.dropped {
				if len(got) != 0 {
					t.Fatalf("rows = %+v, want none", got)
				}
				return
			}
			want := row
			want.LibraryScope = tc.want
			if len(got) != 2 || !reflect.DeepEqual(got[0], want) {
				t.Fatalf("rows = %+v, want scope %v and nothing else changed", got, tc.want)
			}
		})
	}
}

// The web's libraryChoice.test.ts reads the same cases, so the page and its
// settings agree on which rows have nothing left to show.
func TestScopeHomeRowsMediaKinds(t *testing.T) {
	raw, err := os.ReadFile("../../docs/design/schemas/home-row-libraries/v1/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Cases []struct {
			SectionType SectionType     `json:"section_type"`
			Config      json.RawMessage `json:"config"`
			Libraries   []string        `json:"libraries"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil || len(contract.Cases) == 0 {
		t.Fatalf("cases = %d, %v", len(contract.Cases), err)
	}
	for _, tc := range contract.Cases {
		for _, libraryType := range []string{"movies", "tv", "audiobooks", "ebooks", "manga", "podcasts", "mixed", "comics"} {
			rows, err := ScopeHomeRows([]ResolvedSection{{SectionType: tc.SectionType, Config: tc.Config}}, []int{2}, catalog.AccessFilter{},
				func() (map[int]catalog.FolderKind, error) {
					return map[int]catalog.FolderKind{1: {Type: libraryType, Enabled: true}, 2: {Type: "mixed", Enabled: true}}, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			want := libraryType == "mixed" || libraryType == "comics" || slices.Contains(tc.Libraries, libraryType)
			if shown := len(rows) == 1; shown != want {
				t.Errorf("%s %s with only a %s library left: shown = %v, want %v", tc.SectionType, tc.Config, libraryType, shown, want)
			}
		}
	}
}

// A profile's library choice on a server row leaves the administrator's rules
// and sort in charge; any other saved config still replaces the server row's
// whole.
func TestProfileLibraryChoiceKeepsTheAdminConfig(t *testing.T) {
	admin := &PageSection{ID: "smart", Scope: scopeHome, SectionType: SectionCustomFilter, Config: json.RawMessage(
		`{"filter_type":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"year","op":"gte","value":1990}]}],"sort":"title","order":"asc","filter_library_ids":[1]}`)}
	resolve := func(config string) (json.RawMessage, bool) {
		overrides := []ProfileSectionOverride{{ID: "o", SectionID: admin.ID, Config: json.RawMessage(config)}}
		home, settings := Resolve([]*PageSection{admin}, overrides), ResolveForSettings([]*PageSection{admin}, overrides)
		if string(home[0].Config) != string(settings[0].Config) {
			t.Fatalf("Home config %s, settings config %s", home[0].Config, settings[0].Config)
		}
		return home[0].Config, home[0].Customized
	}
	want, err := ParseQueryDefinition(admin.Config)
	if err != nil {
		t.Fatal(err)
	}
	for choice, libraries := range map[string][]int{
		`{"library_choice":{"mode":"all"}}`:                    nil,
		`{"library_choice":{"mode":"only","library_ids":[2]}}`: {2},
	} {
		config, customized := resolve(choice)
		got, err := ParseQueryDefinition(config)
		if err != nil {
			t.Fatal(err)
		}
		want.LibraryIDs = libraries
		if !reflect.DeepEqual(got, want) || !customized {
			t.Errorf("%s = %+v (customized %v), want %+v", choice, got, customized, want)
		}
	}

	whole := `{"media_scope":"series","library_ids":[3]}`
	if got, _ := resolve(whole); string(got) != whole {
		t.Errorf("whole override = %s, want it unchanged", got)
	}
}

func TestProfileLibraryChoiceFollowsLaterAdminEdits(t *testing.T) {
	admin := &PageSection{ID: "row", Scope: scopeHome, SectionType: SectionRecentlyAdded, Config: json.RawMessage(`{"media_scope":"movie","library_ids":[1]}`)}
	saved := []ProfileSectionOverride{{ID: "o", SectionID: admin.ID, Config: json.RawMessage(`{"library_choice":{"mode":"except","library_ids":[2]}}`)}}
	admin.Config = json.RawMessage(`{"media_scope":"series","library_choice":{"mode":"only","library_ids":[3]}}`)
	want := `{"library_choice":{"mode":"except","library_ids":[2]},"media_scope":"series"}`
	for name, rows := range map[string][]ResolvedSection{
		"Home": Resolve([]*PageSection{admin}, saved), "settings": ResolveForSettings([]*PageSection{admin}, saved),
	} {
		if got := string(rows[0].Config); got != want {
			t.Errorf("%s config = %s, want the new rules with the profile's choice %s", name, got, want)
		}
	}
}

func TestLibraryPagesIgnoreLibraryChoices(t *testing.T) {
	admin := []*PageSection{
		{ID: "own", Scope: scopeLibrary, SectionType: SectionRecentlyAdded, Config: json.RawMessage(`{"library_choice":{"mode":"only","library_ids":[9]},"media_scope":"movie"}`)},
		{ID: "overlaid", Scope: scopeLibrary, SectionType: SectionRecentlyAdded, Config: json.RawMessage(`{"media_scope":"movie"}`)},
	}
	rows := Resolve(admin, []ProfileSectionOverride{
		{ID: "o", Scope: scopeLibrary, SectionID: "overlaid", Config: json.RawMessage(`{"library_choice":{"mode":"only","library_ids":[9]}}`)},
		{ID: "mine", Scope: scopeLibrary, UserSectionType: SectionRecentlyAdded, UserConfig: json.RawMessage(`{"library_choice":{"mode":"only","library_ids":[9]},"media_scope":"movie"}`)},
	})
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	for _, row := range rows {
		if string(row.Config) != `{"media_scope":"movie"}` {
			t.Errorf("%s config = %s, want the choice ignored", row.ID, row.Config)
		}
	}
}

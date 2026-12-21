package sections

import (
	"encoding/json"
	"reflect"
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
		{name: "leaving out a disabled library", config: `{}`, homeExcluded: []int{3}, disabled: 3, want: []int{1, 2}},
		{name: "nothing left out beside a disabled library", config: `{"filter_library_ids":[1]}`, disabled: 3},
		{name: "deleted libraries leave nothing out", config: `{"library_choice":{"mode":"except","library_ids":[9]}}`, homeExcluded: []int{8}},
		{name: "no library left for shows", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: noTV, dropped: true},
		{name: "no library left for a restricted viewer's shows", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: noTV,
			viewer: catalog.AccessFilter{AllowedLibraryIDs: everyLibrary}, dropped: true},
		{name: "a library left for shows", config: `{"media_scope":"series"}`, homeExcluded: []int{1}, types: noTV, want: []int{2, 3}},
		{name: "a mixed library may hold anything", config: `{"media_scope":"manga"}`, homeExcluded: []int{1, 2}, want: []int{3}},
		{name: "a library of unknown type may hold anything", config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: map[int]string{1: "movies", 2: "tv", 3: "comics"}, want: []int{1, 3}},
		{name: "manga chapters are ebooks", config: `{"media_scope":"ebook"}`, homeExcluded: []int{1}, types: map[int]string{1: "ebooks", 2: "tv", 3: "manga"}, want: []int{2, 3}},
		{name: "older type filter", config: `{"filter_type":"series"}`, homeExcluded: []int{2}, types: noTV, dropped: true},
		{name: "media type with an explicit all", config: `{"media_scope":"manga","library_choice":{"mode":"all"}}`, types: noTV},
		{name: "a chosen library of another type", config: `{"media_scope":"series","library_choice":{"mode":"only","library_ids":[1]}}`, types: noTV, dropped: true},
		{name: "Continue Listening", sectionType: SectionContinueWatching, config: `{"continue_type":"listening"}`, homeExcluded: []int{3}, types: noTV, dropped: true},
		{name: "Continue Watching", sectionType: SectionContinueWatching, config: `{}`, homeExcluded: []int{1, 2}, types: noTV, dropped: true},
		{name: "Returning Shows", sectionType: SectionReturningShows, config: `{}`, homeExcluded: []int{2}, types: noTV, dropped: true},
		{name: "Trending worldwide, shows only", sectionType: SectionTrendingDiscover, config: `{"filter_type":"series"}`, homeExcluded: []int{2}, types: noTV, dropped: true},
		{name: "a kind without a media type", sectionType: SectionTrendingOnServer, config: `{"media_scope":"series"}`, homeExcluded: []int{2}, types: noTV, want: []int{1, 3}},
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

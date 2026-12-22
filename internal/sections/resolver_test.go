package sections

import (
	"slices"
	"testing"
)

// TestResolveKeepsOneHero pins the single hero banner of a resolved page: the
// Home and library layouts and the settings editor all read the hero from
// the resolved rows, so at most one may stay featured.
func TestResolveKeepsOneHero(t *testing.T) {
	row := func(id string, position int, featured bool, kind SectionType) *PageSection {
		return &PageSection{ID: id, Position: position, Featured: featured, SectionType: kind, Enabled: true}
	}
	pin := func(id string, featured bool) ProfileSectionOverride {
		return ProfileSectionOverride{ID: id + "-o", SectionID: id, Featured: &featured}
	}
	hide := func(id string) ProfileSectionOverride {
		return ProfileSectionOverride{ID: id + "-o", SectionID: id, Hidden: true}
	}
	admin := []*PageSection{
		row("a", 0, true, SectionRecentlyAdded),
		row("b", 1, true, SectionRecentlyAdded),
		row("c", 2, false, SectionRecentlyAdded),
		row("posters", 3, false, SectionCollectionPosters),
	}
	for _, tc := range []struct {
		name      string
		overrides []ProfileSectionOverride
		want      string
	}{
		{"the first of the admin's heroes", nil, "a"},
		{"the profile's own hero over the admin's", []ProfileSectionOverride{pin("c", true)}, "c"},
		{"an admin hero after the one the profile turned off", []ProfileSectionOverride{pin("a", false)}, "b"},
		{"a visible hero over a hidden one", []ProfileSectionOverride{hide("a")}, "b"},
		{"the admin's hero over the profile's hidden one", []ProfileSectionOverride{{ID: "c-o", SectionID: "c", Hidden: true, Featured: new(true)}}, "a"},
		{"no row of collections", []ProfileSectionOverride{pin("a", false), pin("b", false), pin("posters", true)}, ""},
		{"the profile's own added row", []ProfileSectionOverride{{ID: "mine", Position: new(9), Featured: new(true), SectionType: SectionRecentlyAdded}}, "mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, resolved := range map[string][]ResolvedSection{
				"Resolve":            Resolve(admin, tc.overrides),
				"ResolveForSettings": ResolveForSettings(admin, tc.overrides),
			} {
				var heroes []string
				for _, s := range resolved {
					if s.Featured {
						heroes = append(heroes, s.ID)
					}
				}
				var want []string
				if tc.want != "" {
					want = []string{tc.want}
				}
				if !slices.Equal(heroes, want) {
					t.Errorf("%s: featured rows %v, want %v", name, heroes, want)
				}
			}
		})
	}
}

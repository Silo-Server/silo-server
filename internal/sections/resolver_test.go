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

func featuredIDs(resolved []ResolvedSection) []string {
	var ids []string
	for _, section := range resolved {
		if section.Featured {
			ids = append(ids, section.ID)
		}
	}
	return ids
}

func TestResolveKeepsOneHeroBannerPerPage(t *testing.T) {
	admin := []*PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: SectionRecentlyAdded, Featured: true, WebOnly: true, Enabled: true},
		{ID: "b", Scope: "home", Position: 1, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true},
		{ID: "c", Scope: "home", Position: 2, SectionType: SectionRecentlyAdded, Enabled: true},
	}
	resolved := Resolve(admin, nil)
	if got := featuredIDs(resolved); len(got) != 1 || got[0] != "a" {
		t.Fatalf("featured = %v, want only the first row a", got)
	}
	if resolved[1].Featured || resolved[1].WebOnly {
		t.Fatalf("demoted row still featured or web_only: %+v", resolved)
	}

	// A profile override makes the later row the first hero and demotes a.
	overrides := []ProfileSectionOverride{
		{ID: "o-a", SectionID: "a", Position: new(1), Featured: new(false)},
		{ID: "o-b", SectionID: "b", Position: new(0), Featured: new(true)},
	}
	if got := featuredIDs(Resolve(admin, overrides)); len(got) != 1 || got[0] != "b" {
		t.Fatalf("profile featured = %v, want only b", got)
	}

	// The settings view applies the same rule to hidden rows once filtered.
	overrides[0] = ProfileSectionOverride{ID: "o-a", SectionID: "a", Position: new(1), Hidden: true, Featured: new(false)}
	settings := ResolveForSettings(admin, overrides)
	KeepSingleFeatured(settings)
	if got := featuredIDs(settings); len(got) != 1 || got[0] != "b" {
		t.Fatalf("settings featured = %v, want only b", got)
	}
}

func TestResolveSkipsACollectionRowForTheHeroBanner(t *testing.T) {
	admin := []*PageSection{
		{ID: "collections", Scope: "home", Position: 0, SectionType: SectionCollectionPosters, Featured: true, Enabled: true},
		{ID: "hero", Scope: "home", Position: 1, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true},
	}
	resolved := Resolve(admin, nil)
	if got := featuredIDs(resolved); len(got) != 1 || got[0] != "hero" {
		t.Fatalf("featured = %v, want only the title row hero", got)
	}
	if resolved[0].Featured {
		t.Fatal("a row of collections stayed featured")
	}
}

func TestResolveKeepsTheShownHeroOverAHiddenFeaturedRow(t *testing.T) {
	admin := []*PageSection{
		{ID: "hidden", Scope: "home", Position: 0, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true},
		{ID: "shown", Scope: "home", Position: 1, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true},
	}
	overrides := []ProfileSectionOverride{
		{ID: "o-hidden", SectionID: "hidden", Hidden: true},
	}
	if got := featuredIDs(Resolve(admin, overrides)); len(got) != 1 || got[0] != "shown" {
		t.Fatalf("featured = %v, want only the shown row", got)
	}
	settings := ResolveForSettings(admin, overrides)
	KeepSingleFeatured(settings)
	if got := featuredIDs(settings); len(got) != 1 || got[0] != "shown" {
		t.Fatalf("settings featured = %v, want only the shown row", got)
	}
}

func TestResolvePageKeepsAHeroVisibleAfterAccessFiltering(t *testing.T) {
	admin := []*PageSection{
		{ID: "hidden-by-access", Scope: "home", Position: 0, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true, Config: []byte(`{"library_ids":[1]}`)},
		{ID: "visible", Scope: "home", Position: 1, SectionType: SectionRecentlyAdded, Featured: true, Enabled: true, Config: []byte(`{"library_ids":[2]}`)},
	}
	resolved := ResolvePage(admin, nil)
	visible := []ResolvedSection{}
	for _, section := range resolved {
		if section.ID != "hidden-by-access" {
			visible = append(visible, section)
		}
	}
	KeepSingleFeatured(visible)
	if got := featuredIDs(visible); len(got) != 1 || got[0] != "visible" {
		t.Fatalf("featured after access filtering = %v, want only the visible row", got)
	}
}

func TestAccessFilterKeepsWebOnlyHeroForNativeClients(t *testing.T) {
	admin := []*PageSection{
		{ID: "admin-hero", Position: 0, SectionType: SectionRecentlyAdded, Featured: true, WebOnly: true, Enabled: true},
		{ID: "profile-hero", Position: 1, SectionType: SectionRecentlyAdded, Enabled: true},
	}
	overrides := []ProfileSectionOverride{
		{ID: "o-profile", SectionID: "profile-hero", Featured: new(true)},
	}
	resolved := ResolvePage(admin, overrides)
	if len(resolved) != 2 || resolved[0].ID != "admin-hero" || resolved[1].ID != "profile-hero" {
		t.Fatalf("resolved = %+v", resolved)
	}
	// The profile hero is filtered out for this viewer; the admin hero takes
	// the banner again and must keep its web-only restriction.
	visible := resolved[:1]
	KeepSingleFeatured(visible)
	if !visible[0].Featured || !visible[0].WebOnly {
		t.Fatalf("filtered hero = %+v, want the admin hero featured and web-only", visible[0])
	}
	if got := ForClient(visible, false); len(got) != 0 {
		t.Fatalf("native client layout = %+v, want the web-only hero omitted", got)
	}
}

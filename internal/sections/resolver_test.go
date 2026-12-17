package sections

import "testing"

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

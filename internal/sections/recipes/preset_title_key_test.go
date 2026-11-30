package recipes

import "testing"

// A row added from a preset with the preset's name keeps the name's catalog
// key; any other title, or the name under another type, has none (#5440).
func TestPresetTitleKey(t *testing.T) {
	for _, tc := range []struct {
		sectionType, title, want string
	}{
		{"watchlist", "Watchlist", "home.recipe.watchlistDefault.name"},
		{"recently_added", "Recently Added", "home.section.recentlyAdded"},
		{"watchlist", "My saved titles", ""},
		{"watchlist", "", ""},
		{"recently_added", "Watchlist", ""},
		{"no_such_type", "Watchlist", ""},
	} {
		if got := PresetTitleKey(tc.sectionType, tc.title); got != tc.want {
			t.Errorf("PresetTitleKey(%q, %q) = %q, want %q", tc.sectionType, tc.title, got, tc.want)
		}
	}
}

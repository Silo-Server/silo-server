package bookid

import (
	"maps"
	"testing"
)

// A tag that is not a work id must never become one, and no tag may be left in
// the name, where the audiobook scanner would read it as a narrator.
func TestCutWorkTags(t *testing.T) {
	for _, tc := range []struct {
		name, rest string
		ids        map[string]string
	}{
		{"Emma {openlibrary-OL66554W}", "Emma", map[string]string{KeyOpenLibraryWork: "OL66554W"}},
		{"Emma {Hardcover-123} {OpenLibrary-ol66554w} {Juliet Stevenson}", "Emma {Juliet Stevenson}",
			map[string]string{KeyOpenLibraryWork: "OL66554W", KeyHardcover: "123"}},
		{"Emma {openlibrary-OL7353617M}", "Emma", nil},
		{"Emma {hardcover-emma-1815}", "Emma", nil},
		{"Emma {hardcover-0}{hardcover-7}", "Emma", map[string]string{KeyHardcover: "7"}},
		{"Emma {Juliet Stevenson}", "Emma {Juliet Stevenson}", nil},
	} {
		rest, ids := CutWorkTags(tc.name)
		if rest != tc.rest || !maps.Equal(ids, tc.ids) {
			t.Errorf("CutWorkTags(%q) = %q, %v; want %q, %v", tc.name, rest, ids, tc.rest, tc.ids)
		}
	}
}

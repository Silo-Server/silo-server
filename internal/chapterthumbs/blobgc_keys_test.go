package chapterthumbs

import (
	"strings"
	"testing"
)

// TestImageKeyGroupAcceptsExactlyTheWrittenKeys pins which chapter thumbnail
// keys the collector's recognizer accepts. The recognizer's key shape lives in
// artworkkey so the caching policy and the collector read one definition; this
// table keeps the collector's accepted and refused keys as they were before.
func TestImageKeyGroupAcceptsExactlyTheWrittenKeys(t *testing.T) {
	digest := strings.Repeat("ab12", 16)
	other := strings.Repeat("cd34", 16)
	for _, tc := range []struct {
		name string
		key  string
		want bool
	}{
		{"digest directory", "chapter-images/7/3-" + digest + "/w320.webp", true},
		{"first chapter digest directory", "chapter-images/7/0-" + digest + "/w320.webp", true},
		{"marker directory", "chapter-images/7/marker-" + digest + "-" + other + "/w320.webp", true},
		{"legacy numeric directory", "chapter-images/7/3/w320.webp", true},
		{"legacy first chapter", "chapter-images/7/0/w320.webp", true},

		{"other namespace", "trickplay/7/3-" + digest + "/w320.webp", false},
		{"file id with a leading zero", "chapter-images/07/3/w320.webp", false},
		{"file id zero", "chapter-images/0/3/w320.webp", false},
		{"file id not a number", "chapter-images/x/3/w320.webp", false},
		{"index with a leading zero", "chapter-images/7/03/w320.webp", false},
		{"negative index", "chapter-images/7/-1/w320.webp", false},
		{"short digest", "chapter-images/7/3-" + digest[:63] + "/w320.webp", false},
		{"long digest", "chapter-images/7/3-" + digest + "a/w320.webp", false},
		{"upper-case digest", "chapter-images/7/3-" + strings.ToUpper(digest) + "/w320.webp", false},
		{"marker with one digest", "chapter-images/7/marker-" + digest + "/w320.webp", false},
		{"marker with a short second digest", "chapter-images/7/marker-" + digest + "-" + other[:63] + "/w320.webp", false},
		{"width without the w", "chapter-images/7/3/320.webp", false},
		{"width zero", "chapter-images/7/3/w0.webp", false},
		{"width with a leading zero", "chapter-images/7/3/w0320.webp", false},
		{"other extension", "chapter-images/7/3/w320.jpg", false},
		{"too few segments", "chapter-images/7/w320.webp", false},
		{"too many segments", "chapter-images/7/3/x/w320.webp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group, ok := imageKeyGroup(tc.key)
			if ok != tc.want {
				t.Fatalf("imageKeyGroup(%q) accepted = %v, want %v", tc.key, ok, tc.want)
			}
			if ok && group != tc.key {
				t.Fatalf("group = %q, want the key itself", group)
			}
		})
	}
}

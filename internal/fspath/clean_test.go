package fspath

import (
	"path/filepath"
	"strings"
	"testing"
)

// The scanner's paths go through Clean and RelWithin instead of path/filepath,
// so both must agree with it for every path, however odd.
func TestCleanAndRelWithinMatchFilepath(t *testing.T) {
	paths := []string{""}
	for i := 0; i < len(paths); i++ {
		if len(paths[i]) < 6 {
			for _, c := range "/.a" {
				paths = append(paths, paths[i]+string(c))
			}
		}
	}
	for _, path := range paths {
		if got, want := Clean(path), filepath.Clean(path); got != want {
			t.Fatalf("Clean(%q) = %q, want %q", path, got, want)
		}
	}
	for _, dir := range paths {
		if len(dir) > 4 {
			break
		}
		for _, path := range paths {
			want, err := filepath.Rel(dir, path)
			within := err == nil && want != ".." && !strings.HasPrefix(want, ".."+string(filepath.Separator))
			if !within {
				want = ""
			}
			if got, ok := RelWithin(dir, path); got != want || ok != within {
				t.Fatalf("RelWithin(%q, %q) = %q, %t, want %q, %t", dir, path, got, ok, want, within)
			}
		}
	}
}

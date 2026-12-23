package nodesource

import (
	"testing"
)

func TestMapPath(t *testing.T) {
	mappings := []PathMapping{
		{ServerPath: "/mnt/media", NodePath: "/Volumes/media"},
		{ServerPath: "/mnt/media/tv", NodePath: "/Volumes/tv"},
	}
	for _, tc := range []struct{ path, want string }{
		{"/mnt/media/Movies/a.mkv", "/Volumes/media/Movies/a.mkv"},
		// The longest folder wins, whatever the order.
		{"/mnt/media/tv/Show/s01e01.mkv", "/Volumes/tv/Show/s01e01.mkv"},
		// A folder covers only itself and what is under it.
		{"/mnt/media2/a.mkv", "/mnt/media2/a.mkv"},
		{"/srv/other/a.mkv", "/srv/other/a.mkv"},
	} {
		if got := MapPath(tc.path, mappings); got != tc.want {
			t.Errorf("MapPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

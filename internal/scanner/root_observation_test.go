package scanner

import (
	"testing"
)

func TestObserveRootPicksTheTitleFolder(t *testing.T) {
	for _, tc := range []struct{ libraryType, path, want string }{
		{"mixed", "/movies/The Bay (2019) {tvdbid-368807}/The Bay (2019)/The Bay (2019) S01E01.mkv", "/movies/The Bay (2019) {tvdbid-368807}"},
		{"movies", "/movies/Bagman {tmdb-814889}/Bagman.2024.2160p.WEB-DL.mkv", "/movies/Bagman {tmdb-814889}"},
		{"movies", "/movies/Puppet Master (1989)/Transformers.Armada.2002.1080p.BluRay.mkv", "/movies/Puppet Master (1989)"},
	} {
		if got, _ := ObserveRoot(tc.path, tc.libraryType); got.RootPath != tc.want {
			t.Errorf("root of %s = %q, want %q", tc.path, got.RootPath, tc.want)
		}
	}
}

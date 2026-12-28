package catalog

import "testing"

func TestImageDeletePrefixTrimsLocalPathsToContentRoot(t *testing.T) {
	// On item deletion, local paths trim to local/{contentType}/{contentID}
	// so every stale hash prefix is swept, not just the live one.
	cases := map[string]string{
		"local/movies/movie-1/deadbeef/poster/original.webp": "local/movies/movie-1/",
		"local/series/show-1/cafef00d/logo/w500.webp":        "local/series/show-1/",
		// Remote cached keys keep the existing per-image-type prefix.
		"tmdb/movies/550/poster/original.webp": "tmdb/movies/550/poster/",
		// Legacy scanner keys without a hash segment stay whole-path dirs.
		"local/ebooks/book-1/poster/original.webp": "local/ebooks/book-1/",
	}
	for path, want := range cases {
		if got := imageDeletePrefix(path); got != want {
			t.Errorf("imageDeletePrefix(%q) = %q, want %q", path, got, want)
		}
	}
}

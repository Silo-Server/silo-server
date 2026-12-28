package requests

import (
	"regexp"
	"strings"
)

// tmdbImageFile matches an image path as TMDB returns it: one file name under
// the root, such as "/kqjL17yufvn9OVLyXYpvtyrFfak.jpg".
var tmdbImageFile = regexp.MustCompile(`(?i)^/[a-z0-9_-]{1,128}\.(jpg|jpeg|png|webp)$`)

// tmdbImagePathOrEmpty keeps only image paths relative to TMDB.
func tmdbImagePathOrEmpty(path string) string {
	path = strings.TrimSpace(path)
	if !tmdbImageFile.MatchString(path) {
		return ""
	}
	return path
}

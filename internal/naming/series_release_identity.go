package naming

import (
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// ParseSeriesReleaseYear supplies an alternate identity for loose episodes
// whose title ends in a bare release year. The complete title stays primary:
// a number in names such as Space 1999 must first be searched as part of the title.
func ParseSeriesReleaseYear(filePath string, libraryRoots ...string) (string, int, bool) {
	ctx := ResolvePathContext(filePath, seriesContentType, libraryRoots...)
	if ctx.Year != 0 || !ctx.HasEpisodePattern || !ctx.SeasonKnown ||
		filepath.Clean(ctx.RootPath) != filepath.Clean(filePath) {
		return "", 0, false
	}
	return splitBareReleaseYear(ctx.Title)
}

// ParseSeasonFolderReleaseYear supplies an alternate identity for a show folder
// ending in a bare year that its season folder leaves out, as in
// Undercover 2011/Undercover.S01.1080p. The season folder confirms where the
// title ends, which ParseSeriesReleaseYear can only guess.
func ParseSeasonFolderReleaseYear(filePath string, libraryRoots ...string) (string, int, bool) {
	ctx := ResolvePathContext(filePath, seriesContentType, libraryRoots...)
	if ctx.Year != 0 || !ctx.HasSeasonStructure {
		return "", 0, false
	}
	title, year, ok := splitBareReleaseYear(ctx.Title)
	if !ok {
		return "", 0, false
	}
	relative, err := filepath.Rel(ctx.RootPath, filePath)
	if err != nil {
		return "", 0, false
	}
	seasonFolder, _, _ := strings.Cut(fspath.Display(filepath.ToSlash(relative)), "/")
	comparable := normalizeInferComparable(title)
	for _, match := range seasonDirectoryTokenRe.FindAllStringIndex(seasonFolder, -1) {
		if normalizeInferComparable(seasonFolder[:match[0]]) == comparable {
			return title, year, true
		}
	}
	return "", 0, false
}

// splitBareReleaseYear splits a title that ends in an unbracketed year. The
// year may belong to the title (Space 1999), so callers need other evidence.
func splitBareReleaseYear(name string) (string, int, bool) {
	separator := strings.LastIndexByte(name, ' ')
	if separator < 0 {
		return "", 0, false
	}
	year, ok := parseInferYearToken(name[separator+1:])
	title := strings.TrimRight(name[:separator], " -_")
	if !ok || title == "" {
		return "", 0, false
	}
	return title, year, true
}

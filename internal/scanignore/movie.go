package scanignore

import (
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/naming"
)

// Movie walks skip these directories. The scanner classifies local extras
// separately and subtitle discovery reads subtitle folders on its own.
var ignoredMovieSupplementalDirNames = map[string]bool{
	"sample":    true,
	"samples":   true,
	"subs":      true,
	"subtitles": true,
}

var scannerDirSeparators = strings.NewReplacer(".", " ", "_", " ", "-", " ")

func NormalizeDirLabel(name string) string {
	surface := strings.ToLower(strings.TrimSpace(name))
	surface = scannerDirSeparators.Replace(surface)
	return strings.Join(strings.Fields(surface), " ")
}

func MovieSupplementalDir(path string) bool {
	label := NormalizeDirLabel(filepath.Base(path))
	if label == "" {
		return false
	}
	return ignoredMovieSupplementalDirNames[label]
}

func MovieSupplementalFile(path string) bool {
	baseNoExt := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	surface := NormalizeDirLabel(baseNoExt)
	if surface == "" {
		return false
	}
	if surface != "sample" && !strings.HasPrefix(surface, "sample ") && !strings.HasSuffix(surface, " sample") {
		return false
	}

	parentTitle, parentYear, trusted := naming.ParseInferFolderTitleYear(filepath.Base(filepath.Dir(path)))
	if !trusted {
		return true
	}
	stem := naming.ParseInferMovieStem(baseNoExt, parentTitle, parentYear)
	return stem.Title == "" || !naming.InferTitlesCoherent(parentTitle, stem.Title)
}

// MovieSupplementalPath checks the file and each directory a movie walk
// would enter, including the root itself.
func MovieSupplementalPath(file, root string) bool {
	if MovieSupplementalFile(file) {
		return true
	}
	if file == root {
		return false
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if MovieSupplementalDir(dir) {
			return true
		}
		if dir == root || filepath.Dir(dir) == dir {
			return false
		}
	}
}

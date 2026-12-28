package scanner

import (
	"io/fs"
	"path/filepath"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/scanignore"
)

// scopeLibraryRoot returns the most specific configured library root that
// contains path, or "" when none does.
func scopeLibraryRoot(path string, libraryRoots []string) string {
	root := ""
	for _, candidate := range libraryRoots {
		candidate = filepath.Clean(candidate)
		if pathWithinAnyRoot(path, []string{candidate}) && len(candidate) > len(root) {
			root = candidate
		}
	}
	return root
}

// scanRootIgnoreRules loads the rules above a scoped folder walk, stopping at
// the outermost configured library root that contains it: a full scan walks a
// root nested in another as part of the outer one (compactScanRoots), so the
// outer root's rules apply below it. Rules outside that root cannot affect a
// library.
// A failed ancestor read makes the scope incomplete, so callers must protect it
// from missing-file reconciliation. The scope is also ignored when it, or a
// directory between it and the root, has a name the walk skips
// (SkippedDirName), so a scoped scan never reads what a full scan passes over.
func scanRootIgnoreRules(path string, libraryRoots []string) ([]ignoreRules, bool, error) {
	return ancestorIgnoreRules(path, libraryRoots, fspath.ReadDir, false, nil)
}

// ancestorIgnoreRules is scanRootIgnoreRules with the directory listing it
// reads each ancestor's ignore files from. file says path is a regular file,
// so it is matched as one even if it has vanished since the caller saw it.
// visit, when set, sees each ancestor the walk enters, outermost first, with
// the rules that apply to its entries. Returning true ends the pass there: the
// result is the rules inherited from above that ancestor, which a walk rooted
// at it starts from, and it is not ignored.
func ancestorIgnoreRules(path string, libraryRoots []string, listDir func(string) ([]fs.DirEntry, error), file bool, visit func(dir string, rules []ignoreRules, entries []fs.DirEntry) bool) ([]ignoreRules, bool, error) {
	path = filepath.Clean(path)
	root := outerLibraryRoot(path, libraryRoots)
	if root == "" || root == path {
		return nil, false, nil
	}
	return scanignore.Ancestors(path, root, listDir, file, visit)
}

func outerLibraryRoot(path string, libraryRoots []string) string {
	for _, candidate := range compactScanRoots(libraryRoots) {
		if pathWithinAnyRoot(path, []string{candidate}) {
			return candidate
		}
	}
	return ""
}

// FileIgnored reports whether a library walk skips file: ignore files from
// its configured library root down exclude it or a directory above it, or one
// of those directories has a name the walk passes over (SkippedDirName). An
// error means an ignore file or directory on the way could not be read, which
// a walk records as a failure there.
func FileIgnored(file string, libraryRoots []string) (bool, error) {
	file = filepath.Clean(file)
	root := outerLibraryRoot(file, libraryRoots)
	if root == "" {
		return false, nil
	}
	return scanignore.FileIgnored(file, root)
}

// dirContentIgnoreRules returns the rules that apply to the entries of dir, read
// once for all of them, and whether a library walk skips dir.
func dirContentIgnoreRules(dir string, libraryRoots []string) ([]ignoreRules, bool, error) {
	dir = filepath.Clean(dir)
	return scanignore.Contents(dir, outerLibraryRoot(dir, libraryRoots))
}

// libraryRootSkipped reports whether root's own ignore files exclude the whole
// root. It checks only the two marker names instead of listing the root, which
// can hold many thousands of entries.
func libraryRootSkipped(root string) (bool, error) {
	entries := make([]fs.DirEntry, 0, 2)
	for _, name := range []string{scanignore.IgnoreFileName, scanignore.IgnoreMarkerNoMedia} {
		if info, err := fspath.Lstat(filepath.Join(root, name)); err == nil {
			entries = append(entries, fs.FileInfoToDirEntry(info))
		}
	}
	_, skip, err := dirIgnoreRules(nil, root, root, entries)
	return skip, err
}

// HiddenFile reports whether a change to path concerns a hidden file scans
// skip (SkippedFileName), so it needs no scan. Ignore files are hidden too,
// but scans read them, so a change to one is not a hidden-file change.
func HiddenFile(path string) bool {
	return SkippedFileName(path) && !IsIgnoreFile(filepath.Base(path))
}

// DirSkipped reports whether a directory's own ignore files exclude it and
// everything under it: it holds .nomedia, or an .ignore without a valid
// pattern. entries is the directory's listing. Real-time library monitoring
// uses it, so it skips exactly the directories a scan skips. It returns an
// error when an ignore file in the listing cannot be read; a scan records a
// walk failure there.
func DirSkipped(dir string, entries []fs.DirEntry) (bool, error) {
	_, skip, err := dirIgnoreRules(nil, dir, dir, entries)
	return skip, err
}

type ignoreRules = scanignore.Rules

func dirIgnoreRules(inherited []ignoreRules, logical, physical string, entries []fs.DirEntry) ([]ignoreRules, bool, error) {
	return scanignore.Directory(inherited, logical, physical, entries)
}

func ignoreRulesMatch(rules []ignoreRules, path string, isDir bool) bool {
	return scanignore.Match(rules, path, isDir)
}

// IsIgnoreFile reports whether a base name holds rules for a scan.
func IsIgnoreFile(name string) bool {
	return scanignore.IsIgnoreFile(name)
}

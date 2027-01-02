// Package scanignore applies the filesystem rules shared by scans and library cleanup.
package scanignore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
)

// ignoredDirNames holds the NAS and OS housekeeping directory names skipped
// during scanning, lower case. Hidden directories are skipped by their dot
// prefix (SkippedDirName), so none are listed here.
var ignoredDirNames = map[string]bool{
	"@recycle":     true,
	"@eadir":       true,
	"#recycle":     true,
	"$recycle.bin": true,
	// Left by unzipping an archive made on macOS.
	"__macosx": true,
}

// SkippedDirName reports whether scans skip a directory with this name below
// a library root, together with everything under it: a hidden (dot-prefixed)
// directory, as in Jellyfin, or a NAS or OS housekeeping folder. A configured
// library root is walked whatever its name.
func SkippedDirName(name string) bool {
	return strings.HasPrefix(name, ".") || ignoredDirNames[strings.ToLower(name)]
}

// SkippedFileName reports whether scans skip a file with this name (a base
// name or a full path): a hidden (dot-prefixed) file, as in Jellyfin. That
// covers the AppleDouble "._" file macOS writes beside every file it copies
// to a network share, which keeps the original's extension.
func SkippedFileName(name string) bool {
	return strings.HasPrefix(filepath.Base(name), ".")
}

// ignoreFileEntries lists only the ignore files in dir. FileIgnored runs for
// single file changes, and listing a flat library root that holds thousands
// of files for each of them would cost far more than three lookups.
func ignoreFileEntries(dir string) ([]fs.DirEntry, error) {
	entries := make([]fs.DirEntry, 0, len(ignoreFileNames))
	for _, name := range ignoreFileNames {
		info, err := fspath.Lstat(filepath.Join(dir, name))
		switch {
		case err == nil:
			entries = append(entries, fs.FileInfoToDirEntry(info))
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	return entries, nil
}

// ancestorBatch is how many entries ListAncestor reads before it looks the
// ignore files up by name.
const ancestorBatch = 512

var errWideAncestor = errors.New("directory is larger than one batch")

// ListAncestor lists dir for a caller that needs only its ignore files. A flat
// library root can hold hundreds of thousands of folders, so past the first
// batch it looks the ignore files up by name instead of reading on. complete
// is false then, and entries holds just those files. The batch it did read
// shows that the storage is there, so a name that isn't found is absent and
// not hidden by a lost mount. Entries named in offline are not looked up
// (fspath.ReadDirAround).
func ListAncestor(dir string, offline ...string) (entries []fs.DirEntry, complete bool, err error) {
	entries, err = fspath.ReadDirBatchedAround(dir, ancestorBatch, func() error { return errWideAncestor }, offline)
	if !errors.Is(err, errWideAncestor) {
		return entries, true, err
	}
	if entries, err := ignoreFileEntries(dir); err != nil || spelledExactly(dir, entries) {
		return entries, false, err
	}
	entries, err = fspath.ReadDirAround(dir, offline)
	return entries, true, err
}

// spelledExactly reports whether entries, found in dir by name, surely have
// those names there. A case-insensitive share finds .NoMedia as .nomedia, but a
// walk doesn't take it for an ignore file. Such a share also finds the name in
// upper case.
func spelledExactly(dir string, entries []fs.DirEntry) bool {
	for _, entry := range entries {
		if _, err := fspath.Lstat(filepath.Join(dir, strings.ToUpper(entry.Name()))); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// Ancestors loads rules from root through the parent of path. The caller
// supplies a cleaned path and the outermost library root containing it.
func Ancestors(path, root string, listDir func(string) ([]fs.DirEntry, error), file bool, visit func(dir string, rules []Rules, entries []fs.DirEntry) bool) ([]Rules, bool, error) {
	return ancestors(path, root, func(inherited []Rules, dir string) directoryRead {
		return readDirectory(inherited, dir, listDir)
	}, file, visit, nil)
}

// directoryRead is one directory's listing and the rules its children inherit.
type directoryRead struct {
	fileRules
	entries []fs.DirEntry
}

func readDirectory(inherited []Rules, dir string, listDir func(string) ([]fs.DirEntry, error)) (read directoryRead) {
	read.entries, read.err = listDir(dir)
	if read.err != nil {
		read.err = fmt.Errorf("read ignore ancestor %s: %w", dir, read.err)
		return read
	}
	read.rules, read.ignored, read.err = Directory(inherited, dir, dir, read.entries)
	return read
}

func ancestors(path, root string, readDir func(inherited []Rules, dir string) directoryRead, file bool, visit func(dir string, rules []Rules, entries []fs.DirEntry) bool, cache FileFilter) ([]Rules, bool, error) {
	var parents []string
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if dir != root && filepath.Dir(dir) == dir {
			return nil, false, fmt.Errorf("%s is outside library root %s", path, root)
		}
		parents = append(parents, dir)
		if dir == root {
			break
		}
	}
	var rules []Rules
	for i := len(parents) - 1; i >= 0; i-- {
		dir := parents[i]
		key := directory{root, dir}
		if state, ok := cache[key]; ok {
			if state.err != nil {
				return nil, false, state.err
			}
			if state.ignored {
				return state.rules, true, nil
			}
			rules = state.rules
			continue
		}
		if dir != root && SkippedDirName(filepath.Base(dir)) {
			return rules, true, nil
		}
		if Match(rules, dir, true) {
			return rules, true, nil
		}
		inherited := rules
		read := readDir(inherited, dir)
		if cache != nil {
			// Each child must append to its own copy of these rules.
			read.rules = read.rules[:len(read.rules):len(read.rules)]
			cache[key] = read.fileRules
		}
		if read.err != nil {
			return nil, false, read.err
		}
		rules = read.rules
		if read.ignored {
			return rules, true, nil
		}
		if visit != nil && visit(dir, rules, read.entries) {
			return inherited, false, nil
		}
	}

	// A scope is a directory unless the filesystem says otherwise.
	isDir := !file
	if !file {
		if info, err := fspath.Stat(path); err == nil {
			isDir = info.IsDir()
		}
	}
	if isDir && SkippedDirName(filepath.Base(path)) {
		return rules, true, nil
	}
	return rules, Match(rules, path, isDir), nil
}

// FileIgnored reports whether the rules from root down exclude file.
func FileIgnored(file, root string) (bool, error) {
	if file == root {
		return false, nil
	}
	_, ignored, err := Ancestors(file, root, ignoreFileEntries, true, nil)
	return ignored, err
}

// FileFilter reuses the inherited rules for files in the same directory
// during one batch. A nested library can have different rules for that
// directory, so the configured root is part of the key. A directory that
// cannot be read stays unreadable for the batch. An entry without a directory
// records that something under the root did not answer in time.
type FileFilter map[directory]fileRules

type directory struct{ root, dir string }
type fileRules struct {
	rules   []Rules
	ignored bool
	err     error
}

// FileIgnored is the package's FileIgnored for one file of a batch, for cleanup
// that must finish even when the storage is gone or on a hung mount. A
// directory that is missing, empty or too slow to answer counts as unreadable.
func (f FileFilter) FileIgnored(ctx context.Context, file, root string) (bool, error) {
	return f.fileIgnored(ctx, file, root, func(dir string) ([]fs.DirEntry, error) {
		entries, err := ignoreFileEntries(dir)
		if err == nil && len(entries) == 0 {
			// A lost mount leaves an empty directory with nothing below it,
			// where every ignore file looks absent.
			err = checkNotEmpty(dir)
		}
		return entries, err
	})
}

func checkNotEmpty(dir string) error {
	d, err := fspath.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	_, err = d.Readdirnames(1)
	return err
}

func (f FileFilter) fileIgnored(ctx context.Context, file, root string, listDir func(string) ([]fs.DirEntry, error)) (bool, error) {
	if file == root {
		return false, nil
	}
	stalled := directory{root: root}
	_, ignored, err := ancestors(file, root, func(inherited []Rules, dir string) directoryRead {
		// Every title folder can hang on its own, so wait only once per root.
		if state, ok := f[stalled]; ok {
			return directoryRead{fileRules: state}
		}
		// Nothing can interrupt a read blocked by a hung mount, so leave it
		// behind. Allow a spun-down disk the time root probes give a listing.
		ctx, cancel := context.WithTimeout(ctx, rootcheck.DefaultListTimeout)
		defer cancel()
		done := make(chan directoryRead, 1)
		go func() { done <- readDirectory(inherited, dir, listDir) }()
		select {
		case read := <-done:
			return read
		case <-ctx.Done():
			f[stalled] = fileRules{err: fmt.Errorf("read ignore ancestor %s: %w", dir, ctx.Err())}
			return directoryRead{fileRules: f[stalled]}
		}
	}, true, nil, f)
	return ignored, err
}

// Filesystem ignore conventions honored during scans:
//
//   - .nomedia: a directory containing this marker file is skipped entirely,
//     together with everything under it.
//   - .ignore: Jellyfin semantics. An empty file, or one without a valid
//     pattern, skips its directory like .nomedia. Otherwise each line is a
//     gitignore pattern matched against paths relative to the file's
//     directory, and only matching entries are skipped.
//   - .siloignore: per-directory glob file with Plex .plexignore semantics —
//     patterns are matched against paths relative to the directory holding the
//     file, apply to that directory and every descendant, nested files stack
//     with inherited ones, and a pattern matching a directory name prunes the
//     whole subtree.

const (
	IgnoreFileName      = ".ignore"
	IgnoreMarkerNoMedia = ".nomedia"
	siloIgnoreFileName  = ".siloignore"
)

var ignoreFileNames = []string{IgnoreMarkerNoMedia, IgnoreFileName, siloIgnoreFileName}

// IsIgnoreFile reports whether name (a base name) is one of the ignore files
// above. They are hidden files the scan reads as rules rather than skipping.
func IsIgnoreFile(name string) bool {
	return slices.Contains(ignoreFileNames, name)
}

// Rules is one parsed ignore file: the logical path of the directory it
// lives in plus its patterns. A .siloignore holds glob patterns
// (filepath.Match semantics, so `*` matches within one path segment and `/`
// is literal); an .ignore holds gitignore patterns.
type Rules struct {
	basePath    string
	patterns    []string
	gitPatterns []gitIgnorePattern
}

// gitIgnorePattern is one parsed .ignore line.
type gitIgnorePattern struct {
	segments []string // slash-separated glob segments; "**" spans any depth
	negate   bool     // "!" re-includes a path an earlier pattern excluded
	dirOnly  bool     // a trailing "/" matches directories only
	anchored bool     // a "/" before the end matches from the file's directory
}

// Directory applies a directory's own ignore files. skip reports that the
// directory is excluded entirely, together with everything under it: it holds
// .nomedia, or an .ignore without a valid pattern. Otherwise rules is the rule
// set its children inherit. Only regular files count as ignore files. One the
// listing names but that cannot be read is an error: treating it as absent
// would import what it excludes, then retire all of it once it reads again.
// One removed since the listing is absent.
func Directory(inherited []Rules, dirLogicalPath, dirPhysicalPath string, entries []fs.DirEntry) (rules []Rules, skip bool, err error) {
	var hasIgnore, hasSiloIgnore bool
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		switch entry.Name() {
		case IgnoreMarkerNoMedia:
			return inherited, true, nil
		case IgnoreFileName:
			hasIgnore = true
		case siloIgnoreFileName:
			hasSiloIgnore = true
		}
	}
	rules = inherited
	if hasIgnore {
		content, ok, err := readIgnoreFile(dirPhysicalPath, IgnoreFileName)
		if err != nil {
			return inherited, false, err
		}
		if ok {
			patterns := parseGitIgnorePatterns(content)
			if len(patterns) == 0 {
				return inherited, true, nil
			}
			rules = append(rules, Rules{basePath: dirLogicalPath, gitPatterns: patterns})
		}
	}
	if hasSiloIgnore {
		content, _, err := readIgnoreFile(dirPhysicalPath, siloIgnoreFileName)
		if err != nil {
			return inherited, false, err
		}
		if patterns := parseIgnorePatterns(content); len(patterns) > 0 {
			rules = append(rules, Rules{basePath: dirLogicalPath, patterns: patterns})
		}
	}
	return rules, false, nil
}

// readIgnoreFile reads the named ignore file in dir. ok is false when the file
// no longer exists.
func readIgnoreFile(dir, name string) (content string, ok bool, err error) {
	data, err := fspath.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read ignore file: %w", err)
	}
	return ignoreFileText(data), true, nil
}

// ignoreFileText returns ignore-file content in fspath encoding, the form the
// names it is matched against take, so a pattern holding the raw bytes of a
// non-UTF-8 name still matches that name.
func ignoreFileText(content []byte) string { return fspath.Encode(string(content)) }

// parseIgnorePatterns converts .siloignore file content into match patterns.
// Blank lines and `#` comments are dropped, the rest is kept verbatim.
func parseIgnorePatterns(content string) []string {
	var patterns []string
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}

// parseGitIgnorePatterns converts .ignore file content into gitignore
// patterns. Like Jellyfin, it trims each line and drops invalid patterns; the
// caller treats a file left with none as a whole-directory marker.
func parseGitIgnorePatterns(content string) []gitIgnorePattern {
	var patterns []gitIgnorePattern
	for _, line := range parseIgnorePatterns(content) {
		var pattern gitIgnorePattern
		if rest, ok := strings.CutPrefix(line, "!"); ok {
			pattern.negate = true
			line = rest
		}
		if rest, ok := strings.CutSuffix(line, "/"); ok {
			pattern.dirOnly = true
			line = rest
		}
		pattern.anchored = strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		pattern.segments = strings.Split(line, "/")
		valid := true
		for i, segment := range pattern.segments {
			if segment == "**" {
				continue
			}
			translated, ok := gitGlobSegment(segment)
			if _, err := path.Match(translated, ""); !ok || err != nil || segment == "" {
				valid = false
				break
			}
			pattern.segments[i] = translated
		}
		if valid {
			patterns = append(patterns, pattern)
		}
	}
	return patterns
}

// posixClasses maps the POSIX character classes gitignore accepts inside a
// bracket expression to path.Match ranges.
var posixClasses = map[string]string{
	"alnum":  "0-9A-Za-z",
	"alpha":  "A-Za-z",
	"blank":  " \t",
	"cntrl":  "\x00-\x1f\x7f",
	"digit":  "0-9",
	"graph":  `\!-\~`,
	"lower":  "a-z",
	"print":  ` -\~`,
	"punct":  "\\!-\\/\\:-\\@\\[-\\`\\{-\\~",
	"space":  " \t\n\v\f\r",
	"upper":  "A-Z",
	"xdigit": "0-9A-Fa-f",
}

// gitGlobSegment rewrites one gitignore glob segment into path.Match syntax.
// Only bracket expressions differ: gitignore also negates with "!", accepts
// POSIX classes such as [:digit:], and reads a leading "]" and a leading or
// trailing "-" literally. ok is false for a malformed bracket expression.
func gitGlobSegment(segment string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case '\\':
			b.WriteString(segment[i:min(i+2, len(segment))])
			i++
		case '[':
			class, n, ok := gitBracketExpression(segment[i:])
			if !ok {
				return "", false
			}
			b.WriteString(class)
			i += n - 1
		default:
			b.WriteByte(segment[i])
		}
	}
	return b.String(), true
}

// gitBracketExpression translates the bracket expression at the start of s and
// returns it with the number of bytes of s it consumed.
func gitBracketExpression(s string) (string, int, bool) {
	var b strings.Builder
	b.WriteByte('[')
	i := 1
	if i < len(s) && (s[i] == '!' || s[i] == '^') {
		b.WriteByte('^')
		i++
	}
	for first := true; i < len(s); first = false {
		switch c := s[i]; {
		case c == ']' && !first:
			b.WriteByte(']')
			return b.String(), i + 1, true
		case c == ']' || (c == '-' && (first || (i+1 < len(s) && s[i+1] == ']'))):
			b.WriteByte('\\')
			b.WriteByte(c)
			i++
		case c == '\\' && i+1 < len(s):
			b.WriteString(s[i : i+2])
			i += 2
		case strings.HasPrefix(s[i:], "[:"):
			end := strings.Index(s[i+2:], ":]")
			if end < 0 {
				return "", 0, false
			}
			ranges, ok := posixClasses[s[i+2:i+2+end]]
			if !ok {
				return "", 0, false
			}
			b.WriteString(ranges)
			i += end + 4
		default:
			b.WriteByte(c)
			i++
		}
	}
	return "", 0, false
}

// match reports whether the pattern matches rel, a slash-separated path
// relative to the .ignore file's directory. An unanchored pattern matches the
// entry's own name at any depth.
func (p gitIgnorePattern) match(rel []string, isDir bool) bool {
	if p.dirOnly && !isDir {
		return false
	}
	if !p.anchored {
		return matchGlobSegments(p.segments, rel[len(rel)-1:])
	}
	return matchGlobSegments(p.segments, rel)
}

// matchGlobSegments matches path segments against glob segments, where "**"
// matches zero or more whole segments. A trailing "**" matches only entries
// strictly inside the preceding directory.
func matchGlobSegments(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			rest := pattern[1:]
			if len(rest) == 0 {
				return len(name) > 0
			}
			for i := range len(name) + 1 {
				if matchGlobSegments(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pattern[0], name[0]); !ok {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// Match reports whether logicalPath matches the inherited rules.
// Patterns apply to the entry's own path relative to each rule's directory;
// matching directories are pruned by the caller, which is what excludes whole
// subtrees. Any .siloignore match excludes the entry. Among .ignore patterns
// the last match wins, so a deeper file or a later "!" line can re-include it.
func Match(rules []Rules, logicalPath string, isDir bool) bool {
	gitIgnored := false
	for _, rule := range rules {
		rel, err := filepath.Rel(rule.basePath, logicalPath)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		for _, pattern := range rule.patterns {
			if ok, _ := filepath.Match(pattern, rel); ok {
				return true
			}
		}
		if len(rule.gitPatterns) == 0 {
			continue
		}
		segments := strings.Split(filepath.ToSlash(rel), "/")
		for _, pattern := range rule.gitPatterns {
			if pattern.match(segments, isDir) {
				gitIgnored = !pattern.negate
			}
		}
	}
	return gitIgnored
}

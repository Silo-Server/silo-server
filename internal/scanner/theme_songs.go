package scanner

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

// scanThemeSongs discovers theme files under scope. Directories under an
// offline root are left alone with their cached themes: the scan that found
// the root unreachable already protected it, and listing a hung mount would
// block the scan until the mount answers.
func (s *Scanner) scanThemeSongs(ctx context.Context, folder *models.MediaFolder, scope string, exact bool, offline []string) error {
	if !supportsThemeSongs(folder.Type) {
		return nil
	}
	listings := scanWalkListings(ctx)
	discovery := themeDiscovery{roots: compactScanRoots(folder.Paths), offline: offline, ffprobe: s.ffprobePath, ancestors: make(map[themeIgnoreKey]themeIgnoreState), readDir: listings.readAndRemember, readAncestor: listings.readAncestor, themeless: listings.listedWithoutTheme, probe: ProbeFile}
	return discovery.scan(ctx, themesongs.NewRepository(s.fileRepo.Pool()), folder.ID, scope, exact)
}

func supportsThemeSongs(folderType string) bool {
	kind := librarykind.Of(folderType)
	return kind.Movie || kind.TV || kind.Mixed
}

// Theme discovery follows a completed media scan. A theme database failure
// must not turn that scan into a failed ingest, but cancellation still stops it.
func (s *Scanner) scanOptionalThemeSongs(ctx context.Context, folder *models.MediaFolder, scope string, exact bool, offline []string) error {
	err := s.scanThemeSongs(ctx, folder, scope, exact, offline)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		slog.WarnContext(ctx, "scanner: optional theme scan failed", "component", "scanner", "folder_id", folder.ID, "scope", scope, "error", err)
	}
	return nil
}

func (d *themeDiscovery) scan(ctx context.Context, repo *themesongs.Repository, folderID int, scope string, exact bool) error {
	directories := []string{scope}
	if !exact {
		var err error
		directories, err = repo.Directories(ctx, folderID, scope)
		if err != nil {
			return err
		}
	}
	cachedDirectories, err := repo.ScanFiles(ctx, folderID, scope, exact)
	if err != nil {
		return err
	}
	for _, directory := range directories {
		root := scopeLibraryRoot(directory, d.roots)
		// Skip owners under an offline root, and owners holding one (such as
		// a theme-music folder configured as its own root), keeping their
		// cached themes.
		if root == "" || pathWithinAnyRoot(directory, d.offline) || anyPathWithinRoots(d.offline, []string{directory}) {
			continue
		}
		cached := cachedDirectories[directory]
		// The walk saw no theme here and none is stored, so there is nothing
		// to find or remove.
		if len(cached) == 0 && d.themeless != nil && d.themeless(directory) {
			continue
		}
		files, err := d.discover(ctx, directory, cached)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.WarnContext(ctx, "scanner: theme directory could not be read; preserving its themes", "component", "scanner", "directory", directory, "error", err)
			continue
		}
		observed := make(map[string]themesongs.File, len(files))
		for _, file := range files {
			observed[file.Path] = file
		}
		if maps.EqualFunc(cached, observed, sameThemeFile) {
			continue
		}
		if err := repo.Replace(ctx, folderID, directory, files); err != nil {
			return err
		}
	}
	return repo.PruneOrphans(ctx, folderID, scope, exact)
}

func sameThemeFile(a, b themesongs.File) bool {
	a.ID, b.ID = "", ""
	a.FolderID, b.FolderID = 0, 0
	a.Modified, b.Modified = a.Modified.UTC(), b.Modified.UTC()
	return a == b
}

type themeIgnoreKey struct{ directory, root string }

type themeIgnoreState struct {
	rules   []ignoreRules
	ignored bool
	err     error
}

// themeDiscovery's roots are compacted (compactScanRoots): a full scan walks a
// root nested in another as part of the outer one, so the outer root's ignore
// files and skipped folder names apply below the nested root too.
type themeDiscovery struct {
	roots     []string
	offline   []string // roots the scan found unreachable; never read
	ffprobe   string
	ancestors map[themeIgnoreKey]themeIgnoreState
	readDir   func(string) ([]os.DirEntry, error)
	// readAncestor lists a directory only for its ignore files.
	readAncestor func(string) ([]os.DirEntry, error)
	// themeless reports whether this scan already listed a directory and
	// found no theme in it. Nil when nothing was listed.
	themeless func(string) bool
	// probe is ProbeFile; a test replaces it to act inside the window between
	// the listing and the check that follows the probe.
	probe func(ctx context.Context, ffprobePath, filePath string) (*ProbeData, error)
}

// ancestorRules reads each ancestor once per pass. Retaining only the rules
// avoids keeping a large library root listing alive for the entire scan.
func (d *themeDiscovery) ancestorRules(directory, root string) themeIgnoreState {
	if !pathWithinAnyRoot(directory, []string{root}) {
		return themeIgnoreState{err: themesongs.ErrUnavailable}
	}
	if state, ok := d.ancestors[themeIgnoreKey{directory, root}]; ok {
		return state
	}
	var state themeIgnoreState
	if directory != root {
		state = d.ancestorRules(filepath.Dir(directory), root)
	}
	if state.err == nil && !state.ignored {
		if (directory != root && SkippedDirName(filepath.Base(directory))) || ignoreRulesMatch(state.rules, directory, true) {
			state.ignored = true
		} else {
			var entries []os.DirEntry
			entries, state.err = d.readAncestor(directory)
			if state.err == nil {
				inherited := append([]ignoreRules(nil), state.rules...)
				state.rules, state.ignored, state.err = dirIgnoreRules(inherited, directory, directory, entries)
			}
		}
	}
	d.ancestors[themeIgnoreKey{directory, root}] = state
	return state
}

func isThemeFileName(name string) bool {
	return strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), "theme")
}

func isThemeFolderName(name string) bool { return strings.EqualFold(name, "theme-music") }

// isThemeEntry reports whether discover would look at entry; a directory
// without one holds no theme.
func isThemeEntry(entry os.DirEntry) bool {
	return isThemeFileName(entry.Name()) || isThemeFolderName(entry.Name())
}

func (d *themeDiscovery) discover(ctx context.Context, directory string, cached map[string]themesongs.File) ([]themesongs.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := scopeLibraryRoot(directory, d.roots)
	var state themeIgnoreState
	if root != "" && root != directory {
		if SkippedDirName(filepath.Base(directory)) {
			return []themesongs.File{}, nil
		}
		state = d.ancestorRules(filepath.Dir(directory), root)
	}
	rules, ignored, err := state.rules, state.ignored, state.err
	if err != nil {
		return nil, err
	}
	if ignored || ignoreRulesMatch(rules, directory, true) {
		return []themesongs.File{}, nil
	}
	entries, err := d.readDir(directory)
	if err != nil {
		return nil, err
	}
	rules, ignored, err = dirIgnoreRules(append([]ignoreRules(nil), rules...), directory, directory, entries)
	if err != nil {
		return nil, err
	}
	if ignored {
		return []themesongs.File{}, nil
	}
	files := []themesongs.File{}
	add := func(path string, entry os.DirEntry, rules []ignoreRules) error {
		if themesongs.Container(path) == "" || !entry.Type().IsRegular() || ignoreRulesMatch(rules, path, false) {
			return nil
		}
		// A theme.mp3 inside theme-music belongs to its parent directory,
		// even when this directory also contains a scanned video file.
		if owner, ok := themesongs.OwnerDirectory(path); !ok || owner != directory {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return nil
		}
		if prior, ok := cached[path]; ok && prior.Size == info.Size() && prior.Modified.Equal(info.ModTime().Truncate(time.Microsecond)) {
			files = append(files, prior)
			return nil
		}
		probe, err := d.probe(ctx, d.ffprobe, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A failed probe cannot make the rest of this directory unobservable.
			// Retain an existing record for this file only; playback rechecks its stat.
			if prior, ok := cached[path]; ok {
				files = append(files, prior)
			}
			slog.WarnContext(ctx, "scanner: theme probe failed", "component", "scanner", "path", path, "error", err)
			return nil
		}
		if len(probe.AudioTracks) == 0 || len(probe.VideoTracks) > 0 {
			return nil
		}
		// Never compare inode numbers: a network file system can renumber a file
		// between two calls while nothing changed. Lstat reports a swapped-in link
		// as a link, which is not a regular file.
		after, err := fspath.Lstat(path)
		if err != nil {
			return err
		}
		if !after.Mode().IsRegular() || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
			return themesongs.ErrUnavailable
		}
		title := fspath.Display(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
		if strings.EqualFold(title, "theme") {
			title = "Theme"
		}
		files = append(files, themesongs.File{Song: themesongs.Song{Title: title, DurationSeconds: probe.Duration, Container: themesongs.Container(path)}, AudioCodec: probe.CodecAudio, AudioChannels: probe.AudioChannels, BitrateKbps: probe.Bitrate, SampleRate: probe.AudioTracks[0].SampleRate, OwnerPath: directory, Path: path, Size: info.Size(), Modified: info.ModTime().Truncate(time.Microsecond)})
		return nil
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := filepath.Join(directory, entry.Name())
		if isThemeFileName(entry.Name()) {
			if err := add(path, entry, rules); err != nil {
				return nil, err
			}
		}
		if !entry.IsDir() || !isThemeFolderName(entry.Name()) || ignoreRulesMatch(rules, path, true) {
			continue
		}
		children, err := d.readDir(path)
		if err != nil {
			return nil, err
		}
		childRules, skip, err := dirIgnoreRules(rules, path, path, children)
		if err != nil {
			return nil, err
		}
		if skip {
			continue
		}
		for _, child := range children {
			if err := add(filepath.Join(path, child.Name()), child, childRules); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

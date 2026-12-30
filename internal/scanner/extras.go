package scanner

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// extraCandidate is a walked file classified as a local extra rather than
// primary content. Extras bypass root/group inference and matching entirely:
// they bind to their parent item purely by directory structure.
type extraCandidate struct {
	Path string
	Kind models.ExtraKind
	// SupplementalDir is the classified ancestor directory (Trailers/,
	// Featurettes/, ...); empty when the file was classified by its filename
	// suffix (-trailer, -behindthescenes, ...).
	SupplementalDir string
}

// extrasDirAncestorDepth bounds how far above a file the walk looks for a
// supplemental directory name. Two levels covers "Movie/Extras/file.mkv" and
// "Movie/Extras/Subdir/file.mkv" without letting a library that happens to
// live inside a directory named "Extras" classify everything beneath it.
const extrasDirAncestorDepth = 2

// showEvidenceDepth bounds how far below a folder a series classifier looks
// for an episode whose series root is that folder: three path components
// cover "Show/Season 01/Disc 1/episode.mkv".
const showEvidenceDepth = 3

// extrasClassifier classifies walked paths as local extras using the
// library's structure. A convention-named directory ("Other", "Trailers",
// "Extras", ...) only counts as an extras dir when it is owned by a title
// folder: a directory that holds media of its own (the movie file beside the
// extras dir) or, outside movie libraries, a folder that belongs to a show
// (see walkedShowFolder). Convention names used as content-scope folders at any
// depth ("movies/other/<Movie>/...", "tv/Kids/Shorts/<files>") own no media
// directly and are no show's folder, so the titles beneath them stay primary.
type extrasClassifier struct {
	folderType   string
	libraryRoots []string
	rootSet      map[string]bool
	// walkRoots are the roots the walked path list covers. A title folder
	// outside them (a subtree scan of the extras dir itself) has unknown
	// contents, so its ownership is probed from the filesystem instead.
	walkRoots []string
	// probedOwners caches filesystem ownership probes by owner directory.
	probedOwners map[string]bool
	// dirFiles marks directories that directly contain a walked media file.
	dirFiles map[string]bool
	// walkedPaths are the paths the scan walked; sortedPaths is a sorted copy,
	// built when a series classifier first lists the files below a candidate
	// show folder.
	walkedPaths []string
	sortedPaths []string
	// showFolders caches walkedShowFolder answers by directory.
	showFolders map[string]bool
	// probeFS switches ownership checks to bounded os.ReadDir probes for
	// single-file (watch event) scans, which have no walked path list.
	probeFS bool
	// Deferred attachments must retry an inconclusive ownership probe.
	probeErr error
}

// newExtrasClassifier builds a classifier from the paths a scan walked under
// walkRoots.
func newExtrasClassifier(folderType string, libraryRoots, walkRoots, walkedPaths []string) *extrasClassifier {
	c := &extrasClassifier{
		folderType:   folderType,
		libraryRoots: libraryRoots,
		rootSet:      walkRootSet(libraryRoots),
		walkRoots:    walkRoots,
		probedOwners: make(map[string]bool),
		dirFiles:     make(map[string]bool, len(walkedPaths)),
		walkedPaths:  walkedPaths,
		showFolders:  make(map[string]bool),
	}
	for _, p := range walkedPaths {
		c.dirFiles[filepath.Dir(p)] = true
	}
	return c
}

// newWatchExtrasClassifier builds a classifier for single-file scans; title
// ownership is probed from the filesystem instead of a walked path list.
func newWatchExtrasClassifier(folderType string, libraryRoots []string) *extrasClassifier {
	return &extrasClassifier{
		folderType:   folderType,
		libraryRoots: libraryRoots,
		rootSet:      walkRootSet(libraryRoots),
		showFolders:  make(map[string]bool),
		probeFS:      true,
	}
}

// classify reports whether the walked path is a local extra.
//
// Directory names win over filename suffixes. Outside movie libraries, a file
// carrying a parseable SxxExx episode token under a show's own Extras/ folder,
// or classified only by its filename suffix, is not an extra: series
// "Extras/SxxExx" files keep their documented episode mapping. In any other
// extras folder ("other/", "Trailers/", a season's "Extras/", "Extras/Behind
// The Scenes/") the episode token is part of the extra's name, so a deleted
// scene numbered S01E05 never becomes a second version of the real episode.
func (c *extrasClassifier) classify(path string) (extraCandidate, bool) {
	candidate := extraCandidate{Path: path}
	var pathContext *naming.PathContext

	dir := filepath.Dir(path)
	for depth := 0; depth < extrasDirAncestorDepth; depth++ {
		label := normalizeScannerDirLabel(filepath.Base(dir))
		if kind, ok := extrasDirKinds[label]; ok {
			if c.titleDirOwns(dir) {
				candidate.Kind = kind
				candidate.SupplementalDir = dir
			}
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if candidate.SupplementalDir == "" {
		kind, ok := naming.ParseExtraSuffix(path)
		if !ok {
			return extraCandidate{}, false
		}
		candidate.Kind = models.NormalizeExtraKind(kind)
	} else if !librarykind.IsMovie(c.folderType) {
		// A folder named like an extras folder that holds episodes in season
		// folders (Kids/Shorts/Season 01/Shorts S01E01.mkv) is a show of its
		// own. Without an episode code, a season-like folder inside a show's
		// extras (Trailers/S01/Preview.mkv) holds extras.
		pathContext = c.pathContext(path)
		if pathContext.HasEpisodePattern && pathContext.HasSeasonStructure && cleanRoot(pathContext) == candidate.SupplementalDir {
			return extraCandidate{}, false
		}
	}

	// Preserve the documented series behavior: an episode-tokened file under
	// a show's Extras/ is an episode (S00 a special), not an extra. A file
	// marked only by its suffix also needs a season, from its name (S01E05,
	// 1x05) or its season folder: the 03 in "Season 03 Recap-trailer.mp4"
	// beside the season folders is a bare number, not an episode.
	if !librarykind.IsMovie(c.folderType) && keepsEpisodeToken(candidate, pathContext) {
		if pathContext == nil {
			pathContext = c.pathContext(path)
		}
		if pathContext.Type == seriesBaseType && pathContext.EpisodeNum > 0 &&
			(candidate.SupplementalDir != "" || pathContext.SeasonKnown) {
			return extraCandidate{}, false
		}
	}

	return candidate, true
}

// keepsEpisodeToken reports whether an episode token in the candidate's file
// name still makes it an episode: only its filename suffix marked it, or it
// sits under an Extras/ folder that its show folder holds directly (the file's
// series root is the folder holding Extras/).
func keepsEpisodeToken(candidate extraCandidate, pathContext *naming.PathContext) bool {
	if candidate.SupplementalDir == "" {
		return true
	}
	switch normalizeScannerDirLabel(filepath.Base(candidate.SupplementalDir)) {
	case extraDirLabel, extrasDirLabel:
	default:
		return false
	}
	owner := firstNonSupplementalAncestor(candidate.SupplementalDir)
	return owner == filepath.Dir(candidate.SupplementalDir) && cleanRoot(pathContext) == owner
}

// pathContext is naming's reading of file in this library.
func (c *extrasClassifier) pathContext(file string) *naming.PathContext {
	return naming.ResolvePathContext(file, c.folderType, c.libraryRoots...)
}

// cleanRoot is ctx's content root as a cleaned OS path, or "" without one.
func cleanRoot(ctx *naming.PathContext) string {
	if ctx == nil || ctx.RootPath == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(ctx.RootPath))
}

// titleDirOwns reports whether the matched supplemental directory is owned by
// a title folder: the first non-supplemental ancestor must lie strictly inside
// a library root and must hold media of its own or, outside movie libraries,
// belong to a show (see walkedShowFolder). A library root that is itself named like an extras dir
// ("/media/shorts") has its owner above the library, which owns nothing.
func (c *extrasClassifier) titleDirOwns(supplementalDir string) bool {
	owner := firstNonSupplementalAncestor(supplementalDir)
	if c.rootSet[owner] || !pathWithinAnyRoot(owner, c.libraryRoots) {
		return false
	}
	if c.probeFS || !pathWithinAnyRoot(owner, c.walkRoots) {
		return c.probeOwner(owner)
	}
	if c.dirFiles[owner] {
		return true
	}
	return !librarykind.IsMovie(c.folderType) && c.walkedShowFolder(owner)
}

// walkedShowFolder reports whether dir, inside the walk roots, belongs to a
// show and so owns the extras folders inside it: a file within
// showEvidenceDepth below it resolves to dir, or to a show above it, as its
// series root (see showEvidence). A category folder such as Kids/ holds shows
// whose episodes resolve to their own folders, so its Shorts/ or Clips/ folder
// stays a content folder. probeOwner applies the same test from the
// filesystem.
func (c *extrasClassifier) walkedShowFolder(dir string) bool {
	if owns, ok := c.showFolders[dir]; ok {
		return owns
	}
	if c.sortedPaths == nil {
		c.sortedPaths = append([]string(nil), c.walkedPaths...)
		sort.Strings(c.sortedPaths)
	}
	owns := false
	prefix := dir + string(filepath.Separator)
	for i := sort.SearchStrings(c.sortedPaths, prefix); !owns && i < len(c.sortedPaths) && strings.HasPrefix(c.sortedPaths[i], prefix); {
		var skip string
		owns, skip = c.showEvidence(c.sortedPaths[i], dir)
		if skip == "" {
			i++
			continue
		}
		// Every path below skip sorts before skip followed by the character
		// after the separator.
		i = sort.SearchStrings(c.sortedPaths, skip+string(filepath.Separator+1))
	}
	c.showFolders[dir] = owns
	return owns
}

// showEvidence reports what file, below dir, says about dir belonging to a
// title: the file resolves to dir as its content root, to a show folder above
// dir (dir is a season or disc folder of that show), or to a folder inside dir
// under dir's own title and year (a version folder, Alien (1979)/1080p/, or a
// wrapper, Show/Show/Season 01/; not a franchise folder, Doctor Who/Doctor Who
// (2005)/), so dir owns its extras folders. A file that resolves to a folder
// directly inside dir under another title marks that folder as a show of its
// own, none of whose other files can resolve to dir, so the caller can skip
// them (skip names it); this keeps a category folder of many shows to about
// one file per show. A file more than showEvidenceDepth path components
// below dir, or inside one of dir's own extras folders
// (Kids/Extras/Show S01E01.mkv resolves to Kids), says nothing.
func (c *extrasClassifier) showEvidence(file, dir string) (owns bool, skip string) {
	rel, err := filepath.Rel(dir, file)
	if err != nil || strings.Count(rel, string(filepath.Separator)) >= showEvidenceDepth {
		return false, ""
	}
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if extrasDirKinds[normalizeScannerDirLabel(part)] != "" {
			return false, ""
		}
	}
	ctx := c.pathContext(file)
	root := cleanRoot(ctx)
	sep := string(filepath.Separator)
	switch {
	case root == "":
		return false, ""
	case root == dir:
		return true, ""
	case strings.HasPrefix(dir, root+sep) && !c.rootSet[root] && pathWithinAnyRoot(root, c.libraryRoots):
		return true, ""
	case !strings.HasPrefix(root, dir+sep):
		return false, ""
	}
	// root lies inside dir.
	dirTitle, dirYear, _ := naming.ParseInferFolderTitleYear(filepath.Base(dir))
	if ctx.Year == dirYear && naming.InferTitlesCoherent(ctx.Title, dirTitle) {
		return true, ""
	}
	if filepath.Dir(root) == dir && strings.HasPrefix(file, root+sep) {
		return false, root
	}
	return false, ""
}

// probeOwner reports from the filesystem whether owner holds media of its
// own or, outside movie libraries, belongs to a show. The probe applies the
// library walk's skip and ignore rules, so it only counts files a full scan
// would have walked.
func (c *extrasClassifier) probeOwner(owner string) bool {
	if owns, ok := c.probedOwners[owner]; ok {
		return owns
	}
	owns := false
	rules, ignored, err := scanRootIgnoreRules(owner, c.libraryRoots)
	c.probeErr = err
	if err != nil || ignored {
		return false
	}
	if librarykind.IsMovie(c.folderType) {
		owns, _ = c.walkMedia(owner, 1, rules, func(string) (bool, string) { return true, "" })
	} else {
		owns, _ = c.walkMedia(owner, showEvidenceDepth, rules, func(file string) (bool, string) {
			if filepath.Dir(file) == owner {
				return true, ""
			}
			return c.showEvidence(file, owner)
		})
	}
	if owns {
		c.probeErr = nil
	}
	if c.probedOwners != nil {
		c.probedOwners[owner] = owns
	}
	return owns
}

// walkMedia is the probeFS counterpart of the walked path list. It calls
// visit, in name order, for each file the library walk (walkLogicalTree) would
// collect within depth levels below dir. visit ends the walk by returning
// stop, or abandons the rest of a folder above the file by naming it in skip.
// walkMedia reports whether visit ended the walk, and returns a skip that
// names dir or a folder above it so its caller can abandon that folder too.
func (c *extrasClassifier) walkMedia(dir string, depth int, inherited []ignoreRules, visit func(file string) (stop bool, skip string)) (bool, string) {
	mode := walkModeFor(c.folderType)
	if mode == walkModeMovie && shouldSkipMovieSupplementalDir(dir) {
		return false, ""
	}
	entries, err := fspath.ReadDir(dir)
	if err != nil {
		c.probeErr = err
		return false, ""
	}
	rules, ignored, err := dirIgnoreRules(inherited, dir, dir, entries)
	if err != nil {
		c.probeErr = err
		return false, ""
	}
	if ignored {
		return false, ""
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		if ignoreRulesMatch(rules, child, entry.IsDir()) {
			continue
		}
		isDir := entry.IsDir()
		if entry.Type()&os.ModeSymlink != 0 {
			// The library walk follows directory symlinks, so a symlinked
			// season folder holds the show's episodes too.
			info, err := fspath.Stat(child)
			if err != nil {
				c.probeErr = err
				continue
			}
			isDir = info.IsDir()
			if isDir && ignoreRulesMatch(rules, child, true) {
				continue
			}
		}
		if isDir {
			if depth > 1 && !SkippedDirName(entry.Name()) {
				if stop, skip := c.walkMedia(child, depth-1, rules, visit); stop {
					return true, ""
				} else if skip != "" && skip != child {
					return false, skip
				}
			}
			continue
		}
		if mode == walkModeMovie && shouldSkipMovieSupplementalFile(child) {
			continue
		}
		if !mode.acceptsPath(child) {
			continue
		}
		if stop, skip := visit(child); stop {
			return true, ""
		} else if skip != "" {
			return false, skip
		}
	}
	return false, ""
}

// firstNonSupplementalAncestor walks up from a supplemental directory past any
// chained convention names ("Extras/Behind The Scenes/") and returns the
// cleaned directory that owns the supplemental chain.
func firstNonSupplementalAncestor(supplementalDir string) string {
	dir := filepath.Dir(filepath.Clean(supplementalDir))
	for extrasDirKinds[normalizeScannerDirLabel(filepath.Base(dir))] != "" {
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	return dir
}

// walkRootSet builds the cleaned-path set used for scope checks against the
// library's configured roots.
func walkRootSet(roots []string) map[string]bool {
	set := make(map[string]bool, len(roots))
	for _, root := range roots {
		set[filepath.Clean(root)] = true
	}
	return set
}

// partitionExtraPaths splits the paths walked under walkRoots into primary
// content and extras. Primary paths feed the existing root/group inference and
// matching pipeline untouched; extras are processed separately and never
// influence identity.
func partitionExtraPaths(paths []string, folderType string, libraryRoots, walkRoots []string) ([]string, []extraCandidate) {
	classifier := newExtrasClassifier(folderType, libraryRoots, walkRoots, paths)
	primary := paths[:0:0]
	var extras []extraCandidate
	for _, p := range paths {
		if candidate, ok := classifier.classify(p); ok {
			extras = append(extras, candidate)
			continue
		}
		primary = append(primary, p)
	}
	return primary, extras
}

// extrasScanStats aggregates processExtraFiles outcomes for the scan result.
type extrasScanStats struct {
	New       int
	Updated   int
	Unchanged int
	Deferred  []extraCandidate
	Errors    int
}

func (stats extrasScanStats) addTo(result *ScanResult) {
	result.New += stats.New
	result.Updated += stats.Updated
	result.Unchanged += stats.Unchanged
	result.Errors += stats.Errors
	result.deferredExtras = append(result.deferredExtras, stats.Deferred...)
}

// RetryDeferredExtras gives files whose parent was unknown during the walk
// one more chance after the match queue drains. Ambiguous owners still wait
// for a future scan.
func (s *Scanner) RetryDeferredExtras(ctx context.Context, folder *models.MediaFolder, result *ScanResult) error {
	if result == nil || len(result.deferredExtras) == 0 {
		return nil
	}
	extras := result.deferredExtras
	kind := librarykind.Of(folder.Type)
	if s.movieQueueSyncer != nil && (kind.Movie || kind.Mixed) {
		handedOff, err := s.movieQueueSyncer.DeferMovieExtras(ctx, folder.ID, s.extraPathsForMovie(ctx, folder, extras))
		if err != nil {
			slog.WarnContext(ctx, "scanner: deferring extras to movie matcher", "folder_id", folder.ID, "error", err)
		}
		extras = slices.DeleteFunc(extras, func(e extraCandidate) bool { return handedOff[e.Path] })
	}
	err := s.processScopeExtras(ctx, folder, extras, result, &deferredAttachment{})
	result.deferredExtras = nil
	return err
}

// Only paths matching the query's literal stem followed by a dot can
// participate in a filename lookup. Sending the whole directory for every
// trailer would make flat library scans quadratic in the number of extras.
func stemExclusions(paths []string, base string) []string {
	prefix := base + "."
	start, _ := slices.BinarySearch(paths, prefix)
	end := start
	for end < len(paths) && strings.HasPrefix(paths[end], prefix) {
		end++
	}
	return nonNil(paths[start:end])
}

func extraPathsByLookupDir(extras []extraCandidate) map[string][]string {
	// A late extra may already own a primary row from an earlier scan that
	// imported it as its own (unmatched) item. Those rows would make the title
	// folder look ambiguous to the parent lookup and defer the extra forever,
	// so the lookup for each folder leaves out every extra in this batch that
	// lies beneath it.
	batchByLookupDir := make(map[string][]string)
	for _, candidate := range extras {
		batchByLookupDir[extraParentLookupDir(candidate)] = nil
	}
	for _, candidate := range extras {
		for dir := filepath.Dir(candidate.Path); ; {
			if _, ok := batchByLookupDir[dir]; ok {
				batchByLookupDir[dir] = append(batchByLookupDir[dir], candidate.Path)
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	for _, paths := range batchByLookupDir {
		slices.Sort(paths)
	}
	return batchByLookupDir
}

// Prefer the matching filename even when a sibling finishes matching first.
// Only non-root directories can fall back to ownership by directory.
func (s *Scanner) extraPathsForMovie(ctx context.Context, folder *models.MediaFolder, extras []extraCandidate) func([]string) map[string][]string {
	return func(movies []string) map[string][]string {
		rootSet := walkRootSet(folder.Paths)
		dirs, stems := map[string][]string{}, map[string][]string{}
		// A newly classified extra can still have an old movie claim.
		// Its own conversion must not wait for that claim to complete.
		converting := make(map[string]bool, len(extras))
		for _, extra := range extras {
			converting[extra.Path] = true
		}
		for _, movie := range movies {
			if converting[movie] {
				continue
			}
			// findExtraParentsForStem accepts any dot-delimited suffix.
			for stem := movie; filepath.Ext(stem) != ""; {
				stem = strings.TrimSuffix(stem, filepath.Ext(stem))
				stems[stem] = append(stems[stem], movie)
			}
			for dir := filepath.Dir(movie); !rootSet[dir] && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
				dirs[dir] = append(dirs[dir], movie)
			}
		}
		batchByLookupDir := extraPathsByLookupDir(extras)
		byMovie := make(map[string][]string)
		for _, extra := range extras {
			dir := extraParentLookupDir(extra)
			owners := dirs[dir]
			if extra.SupplementalDir == "" {
				stem := extraParentStem(extra.Path)
				named := stems[filepath.Join(dir, stem)]
				if len(named) > 0 {
					owners = named
				}
				if len(owners) > 0 && s.linkedExtraOwner(ctx, folder.ID, dir, stem, extra.Path, batchByLookupDir[dir]) {
					continue
				}
			}
			for _, movie := range owners {
				byMovie[movie] = append(byMovie[movie], extra.Path)
			}
		}
		return byMovie
	}
}

// A linked movie can take its trailer immediately, even if a sibling is pending.
func (s *Scanner) linkedExtraOwner(ctx context.Context, folderID int, dir, stem, extraPath string, excludePaths []string) bool {
	if stem == "" {
		return false
	}
	base := filepath.Join(dir, stem)
	parents, err := findExtraParentsForStem(ctx, s.fileRepo.pool, folderID, []string{extraPath}, []string{base}, stemExclusions(excludePaths, base))
	return err == nil && parents[extraPath].id != ""
}

// A missing entry can also mean that an ancestor symlink lost its target.
// Check the nearest surviving directory entry before retiring the path.
func checkMissingExtra(extra extraCandidate) error {
	owner := extraParentLookupDir(extra)
	for dir := filepath.Dir(extra.Path); dir != owner && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if _, err := fspath.Lstat(dir); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		_, err := fspath.Stat(dir)
		return err
	}
	_, err := fspath.Stat(owner)
	return err
}

// Recheck each path independently so an unavailable extra cannot prevent
// delivery of another one from the same movie.
func (c *extrasClassifier) deferredExtra(path string) (extraCandidate, bool, error) {
	if !pathWithinAnyRoot(path, c.libraryRoots) {
		return extraCandidate{}, false, nil
	}
	ignored, err := FileIgnored(path, c.libraryRoots)
	if err != nil || ignored {
		return extraCandidate{}, false, err
	}
	c.probeErr = nil
	extra, ok := c.classify(path)
	if c.probeErr != nil || !ok {
		return extraCandidate{}, false, c.probeErr
	}
	// A missing entry is obsolete. Keep symlinks so a failed target
	// lookup in processExtraFiles triggers a retry.
	if _, err := fspath.Lstat(path); os.IsNotExist(err) {
		return extraCandidate{}, false, checkMissingExtra(extra)
	} else if err != nil {
		return extraCandidate{}, false, err
	}
	return extra, true, nil
}

// An immediate retry runs after the membership sweep too, but only a
// queue worker has a claim to check and a set of owners to notify.
type deferredAttachment struct {
	batch   *models.MovieExtraBatch
	parents map[string]struct{}
}

// AttachMovieExtras processes only the paths discovered by the original walk.
// Recheck the current roots, ignore rules and ownership before acknowledgement.
func (s *Scanner) AttachMovieExtras(ctx context.Context, batch models.MovieExtraBatch) (map[string]struct{}, error) {
	folderID, paths := batch.FolderID, batch.Paths
	folder, err := s.folderRepo.GetByID(ctx, folderID)
	if err != nil || folder == nil || !folder.Enabled {
		return nil, err
	}
	kind := librarykind.Of(folder.Type)
	if !kind.Movie && !kind.Mixed {
		return nil, nil
	}
	classifier := newWatchExtrasClassifier(folder.Type, folder.Paths)
	var extras []extraCandidate
	var failures int
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		extra, ok, err := classifier.deferredExtra(path)
		if err != nil {
			slog.WarnContext(ctx, "scanner: checking deferred extra", "path", path, "error", err)
			failures++
		} else if ok {
			extras = append(extras, extra)
		}
	}
	existing, err := s.loadExtraScanState(ctx, folderID, extras)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]struct{})
	stats := s.processExtraFiles(ctx, folder, extras, existing, nil, &deferredAttachment{&batch, parents})
	unresolved, err := s.unclaimedExtras(ctx, batch, stats.Deferred)
	if err != nil {
		return parents, err
	}
	if failures+stats.Errors > 0 || unresolved > 0 {
		return parents, fmt.Errorf("attaching movie extras: %d file errors, %d unresolved owners", failures+stats.Errors, unresolved)
	}
	return parents, ctx.Err()
}

// processExtraFiles ingests classified extras: bind to a parent item, upsert
// the media_extras entity, and upsert the backing media_files row (probe data
// included) with extra_id set and content/episode ids cleared. Files whose
// parent cannot be resolved yet (parent unmatched or ambiguous) are skipped;
// library ingest retries these after matching. sidecars is the
// walk's directory listing, used to find extras' images; nil reads each
// extras folder instead.
func (s *Scanner) processExtraFiles(
	ctx context.Context,
	folder *models.MediaFolder,
	extras []extraCandidate,
	existingByPath map[string]*scanStateFile,
	sidecars SidecarListing,
	deferred *deferredAttachment,
) extrasScanStats {
	var stats extrasScanStats
	if len(extras) == 0 || s.extraRepo == nil {
		return stats
	}

	// Parent binding is scoped by the library's configured roots, not the
	// (possibly narrower) walk roots of a scoped scan: a movie folder targeted
	// directly by a subtree scan must still bind its own extras.
	rootSet := walkRootSet(folder.Paths)

	batchByLookupDir := extraPathsByLookupDir(extras)

	stillDirs := newExtraStillDirs(sidecars)
	pending := slices.Values(extras)
	if deferred == nil {
		pending = s.extrasNeedingWork(ctx, folder.ID, extras, existingByPath, rootSet, batchByLookupDir, stillDirs, &stats)
	}
	for candidate := range pending {
		if ctx.Err() != nil {
			return stats
		}

		info, err := fspath.Stat(candidate.Path)
		if err != nil {
			slog.WarnContext(ctx, "scanner: extra stat failed", "component", "scanner", "path", candidate.Path, "error", err)
			stats.Errors++
			continue
		}

		lookup := extraParentLookup{folder.ID, candidate, rootSet, batchByLookupDir[extraParentLookupDir(candidate)]}
		parent, err := lookup.resolve(ctx, s.fileRepo.pool)
		if err != nil {
			slog.WarnContext(ctx, "scanner: extra parent lookup failed", "component", "scanner", "path", candidate.Path, "error", err)
			stats.Errors++
			continue
		}
		if parent.ambiguous {
			continue
		}
		parentID := parent.id
		if parentID == "" {
			slog.DebugContext(ctx, "scanner: extra parent unresolved, deferring", "component", "scanner",
				"path", candidate.Path, "kind", candidate.Kind)
			stats.Deferred = append(stats.Deferred, candidate)
			continue
		}
		existing := existingByPath[candidate.Path]

		// Always refresh the parent, classification and still image, even
		// when the backing video is unchanged.
		extra := newMediaExtra(candidate, parentID, existing)
		var file *models.MediaFile
		if !extraFileUnchanged(existing, extra.ContentID, info.Size(), normalizeFileModifiedAt(info.ModTime())) {
			file = s.prepareExtraFile(ctx, lookup, info, extra.ContentID, existing)
		}
		stillSource, err := s.saveExtra(ctx, extra, file, deferred, lookup)
		if errors.Is(err, errExtraLinkChanged) {
			// Immediate attachments have no queue retry. Rebuild the file
			// once from fresh state, keeping the full batch's exclusions.
			file, err = s.reloadExtraFile(ctx, lookup, parentID)
			if err == nil {
				extra.ContentID = file.ExtraID
				stillSource, err = s.saveExtra(ctx, extra, file, deferred, lookup)
			}
		}
		if err != nil {
			slog.WarnContext(ctx, "scanner: extra upsert failed", "component", "scanner", "path", candidate.Path, "error", err)
			stats.Errors++
			continue
		}
		s.syncExtraStill(ctx, extra.ContentID, candidate.Path, stillSource, stillDirs)

		if file == nil {
			stats.Unchanged++
		} else if existing == nil {
			stats.New++
		} else {
			stats.Updated++
		}
	}

	stats.log(ctx, folder.ID)
	return stats
}

// extraBatchSize is how many extras a scan checks with one set of statements.
const extraBatchSize = 500

// extrasNeedingWork yields the extras to handle one by one and finishes the
// others, which need no write: the file is unchanged, and the item that owns it
// now, its kind and its title are the stored ones. The owner is looked up on
// every scan, because a rematch moves the title an extra belongs to, and the
// scan's clean-up deletes the extras of an item that lost its files. New and
// changed files come first, since probing them takes time and the owners found
// before it could be out of date by then.
func (s *Scanner) extrasNeedingWork(ctx context.Context, folderID int, extras []extraCandidate, existingByPath map[string]*scanStateFile, rootSet map[string]bool, batchByLookupDir map[string][]string, stillDirs *extraStillDirs, stats *extrasScanStats) iter.Seq[extraCandidate] {
	// Only an extra that still has a row as a primary file can count toward
	// an owner. Naming all of them would make each lookup compare every row
	// with the whole library's extras.
	primaryByLookupDir := make(map[string][]string)
	for dir, paths := range batchByLookupDir {
		for _, path := range paths {
			if existing := existingByPath[path]; existing != nil && existing.ExtraID == "" {
				primaryByLookupDir[dir] = append(primaryByLookupDir[dir], path)
			}
		}
	}
	return func(yield func(extraCandidate) bool) {
		// Those without a link always need work. Handling them first keeps them
		// from causing another look at the others.
		linked := make([]extraCandidate, 0, len(extras))
		for _, candidate := range extras {
			if ctx.Err() != nil {
				return
			}
			if existing := existingByPath[candidate.Path]; existing != nil && existing.ExtraID != "" {
				linked = append(linked, candidate)
			} else if !yield(candidate) {
				return
			}
		}
		var sameFile []extraParentLookup
		for batch := range slices.Chunk(linked, extraBatchSize) {
			unchanged, ok := settleAtOnce(ctx, s.workerCount(), batch, func(candidate extraCandidate) bool {
				return linkedExtraFileUnchanged(ctx, candidate.Path, existingByPath[candidate.Path])
			}, yield)
			if !ok {
				return
			}
			for _, candidate := range unchanged {
				sameFile = append(sameFile, extraParentLookup{folderID, candidate, rootSet, primaryByLookupDir[extraParentLookupDir(candidate)]})
			}
		}
		for batch := range slices.Chunk(sameFile, extraBatchSize) {
			// Storing a picture takes time, so do that before looking up the
			// owners.
			if s.imageCacher != nil {
				stored := s.storedExtras(ctx, folderID, batch, existingByPath)
				if _, ok := settleAtOnce(ctx, s.workerCount(), batch, func(lookup extraParentLookup) bool {
					path := lookup.candidate.Path
					extra, ok := stored[existingByPath[path].ExtraID]
					return !ok || stillDirs.find(ctx, path).matches(extra.StillSource)
				}, func(lookup extraParentLookup) bool {
					path := lookup.candidate.Path
					extra := stored[existingByPath[path].ExtraID]
					s.syncExtraStill(ctx, extra.ContentID, path, extra.StillSource, stillDirs)
					return true
				}); !ok {
					return
				}
			}
			// Writing the changed ones takes time too, so check the rest again
			// after it.
			for len(batch) > 0 {
				// In this order, a rematch in between shows as a new owner.
				stored := s.storedExtras(ctx, folderID, batch, existingByPath)
				parents, err := resolveExtraParents(ctx, s.fileRepo.pool, batch)
				if err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "scanner: looking up the owners of extras failed", "component", "scanner", "folder_id", folderID, "error", err)
				}
				var unchanged []extraParentLookup
				for _, lookup := range batch {
					if ctx.Err() != nil {
						return
					}
					path := lookup.candidate.Path
					if storedAsScanned(lookup.candidate, parents[path], existingByPath[path], stored) {
						unchanged = append(unchanged, lookup)
					} else if !yield(lookup.candidate) {
						return
					}
				}
				if len(unchanged) == len(batch) {
					stats.Unchanged += len(batch)
					break
				}
				batch = unchanged
			}
		}
	}
}

// settleAtOnce returns the items of batch that need no work. Every look at one
// may wait for a network share, so up to workers of them run at once. The other
// items go to handle one by one, in order. That takes time, so the rest is
// looked at again after it. ok is false when ctx was canceled or handle returned
// false.
func settleAtOnce[T any](ctx context.Context, workers int, batch []T, settled, handle func(T) bool) (rest []T, ok bool) {
	for {
		isSettled := make([]bool, len(batch))
		var looks errgroup.Group
		looks.SetLimit(workers)
		for i, item := range batch {
			looks.Go(func() error {
				isSettled[i] = ctx.Err() == nil && settled(item)
				return nil
			})
		}
		_ = looks.Wait()
		rest = nil
		for i, item := range batch {
			if ctx.Err() != nil {
				return nil, false
			}
			if isSettled[i] {
				rest = append(rest, item)
			} else if !handle(item) {
				return nil, false
			}
		}
		if len(rest) == len(batch) {
			return rest, true
		}
		batch = rest
	}
}

// linkedExtraFileUnchanged reports whether existing, the row of the extra at
// path, describes the file on disk.
func linkedExtraFileUnchanged(ctx context.Context, path string, existing *scanStateFile) bool {
	info, err := fspath.StatContext(ctx, path)
	return err == nil && extraFileUnchanged(existing, existing.ExtraID, info.Size(), normalizeFileModifiedAt(info.ModTime()))
}

// storedExtras returns the stored entities of batch by content id. It logs a
// failure and returns none, which leaves every extra to be handled by itself.
func (s *Scanner) storedExtras(ctx context.Context, folderID int, batch []extraParentLookup, existingByPath map[string]*scanStateFile) map[string]models.MediaExtra {
	ids := make([]string, 0, len(batch))
	for _, lookup := range batch {
		ids = append(ids, existingByPath[lookup.candidate.Path].ExtraID)
	}
	stored, err := s.extraRepo.GetByIDs(ctx, ids)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "scanner: reading stored extras failed", "component", "scanner", "folder_id", folderID, "error", err)
	}
	return stored
}

// storedAsScanned reports whether stored holds the extra as a scan would store
// it now, under parent.
func storedAsScanned(candidate extraCandidate, parent extraParent, existing *scanStateFile, stored map[string]models.MediaExtra) bool {
	if parent.id == "" || parent.ambiguous {
		return false
	}
	want := newMediaExtra(candidate, parent.id, existing)
	got, ok := stored[want.ContentID]
	want.StillSource = got.StillSource
	return ok && got == want
}

func (s *Scanner) probeExtraFile(ctx context.Context, mf *models.MediaFile, existing *scanStateFile) {
	hints := s.gatherHints(mf.FilePath)
	probe, probeSource, probeRejected := s.probeFile(ctx, mf.FilePath, probeRejectionStands(existing, mf.FileSize, *mf.FileModifiedAt))

	mf.FileHash = hints.FileHash
	if probe != nil {
		applyProbeData(mf, probe, probeSource)
	} else if probeRejected {
		markProbeRejected(mf)
	}
	if mf.SubtitleTracks == nil {
		mf.SubtitleTracks = []models.SubtitleTrack{}
	}
	if mf.ExternalSubtitles == nil {
		mf.ExternalSubtitles = []models.ExternalSubtitle{}
	}
}

var errExtraLinkChanged = errors.New("movie extra file link changed")

// A merge can cascade through the former owner and clear the file link
// after the scan snapshot. Retry with fresh file state in that case.
func checkExtraLink(ctx context.Context, tx pgx.Tx, folderID int, path, extraID string) error {
	tag, err := tx.Exec(ctx, `SELECT 1 FROM media_files WHERE media_folder_id=$1
		AND file_path=$2 AND extra_id=$3 AND missing_since IS NULL FOR SHARE`, folderID, path, extraID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errExtraLinkChanged
	}
	return nil
}

func (s *Scanner) saveExtra(ctx context.Context, extra models.MediaExtra, file *models.MediaFile, deferred *deferredAttachment, lookup extraParentLookup) (string, error) {
	if deferred == nil {
		source, err := s.extraRepo.Upsert(ctx, extra)
		if err == nil && file != nil {
			_, err = s.fileRepo.Upsert(ctx, *file)
		}
		return source, err
	}

	// A successor can take over during probing. Hold the claim only for
	// the catalog writes so the old worker cannot undo its replacement.
	var source, former string
	var orphanedImageDirs []string
	batch := deferred.batch
	err := pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
		if batch != nil && batch.FileID != 0 {
			tag, err := tx.Exec(ctx, `SELECT 1 FROM movie_match_queue
			WHERE media_file_id=$1 AND media_folder_id=$2 AND lease_token=$3
			  AND ($3 <> '' OR updated_at=$4) FOR NO KEY UPDATE`,
				batch.FileID, batch.FolderID, batch.LeaseToken, batch.UpdatedAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errors.New("movie extra claim superseded")
			}
		}
		var err error
		source, former, err = s.extraRepo.UpsertTx(ctx, tx, extra)
		if err != nil {
			return err
		}
		// Different movie jobs can share a path. Recheck after the upsert
		// serializes their writes, including when the file is unchanged.
		current, err := lookup.resolve(ctx, tx)
		if err != nil {
			return err
		}
		if current.id != extra.ParentID {
			return errors.New("movie extra owner changed")
		}
		// Record moves with the claim so recovery can still notify the
		// previous owners after the catalog only shows the new one.
		if batch != nil && batch.FileID != 0 && former != "" && former != extra.ParentID {
			if _, err := tx.Exec(ctx, `UPDATE movie_match_queue
				SET extra_former_owners = array_append(extra_former_owners, $2)
				WHERE media_file_id=$1 AND NOT ($2 = ANY(extra_former_owners))`, batch.FileID, former); err != nil {
				return err
			}
		}
		if file == nil {
			return checkExtraLink(ctx, tx, lookup.folderID, lookup.candidate.Path, extra.ContentID)
		}
		orphanedImageDirs, err = s.saveDeferredExtraFile(ctx, tx, *file)
		return err
	})
	if err != nil {
		return "", err
	}
	if s.artworkStore != nil {
		for _, dir := range orphanedImageDirs {
			_, _ = s.artworkStore.DeletePrefix(ctx, dir)
		}
	}
	if deferred.parents != nil {
		deferred.parents[extra.ParentID] = struct{}{}
		if former != "" {
			deferred.parents[former] = struct{}{}
		}
	}
	return source, nil
}

// The scan's membership sweep can finish before a deferred conversion.
// Preserve the old links until conversion and cleanup commit together.
func (s *Scanner) saveDeferredExtraFile(ctx context.Context, tx pgx.Tx, file models.MediaFile) ([]string, error) {
	var primaryID int
	var contentID, episodeID string
	err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(content_id, ''), COALESCE(episode_id, '')
		FROM media_files WHERE file_path=$1 AND media_folder_id=$2 AND extra_id IS NULL
		FOR NO KEY UPDATE`, file.FilePath, file.MediaFolderID).Scan(&primaryID, &contentID, &episodeID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, err := s.fileRepo.UpsertTx(ctx, tx, file); err != nil {
		return nil, err
	}
	// Conversion keeps the file ID, but the matcher can no longer claim it.
	if primaryID != 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM movie_match_queue WHERE media_file_id=$1", primaryID); err != nil {
			return nil, err
		}
	}
	return s.libraryRepo.ReconcileConvertedFileTx(ctx, tx, file.MediaFolderID, contentID, episodeID)
}

// newMediaExtra is the entity a scan stores for an extra owned by parentID.
func newMediaExtra(candidate extraCandidate, parentID string, existing *scanStateFile) models.MediaExtra {
	return models.MediaExtra{
		ContentID: extraContentID(candidate.Path, parentID, existing),
		ParentID:  parentID,
		Kind:      candidate.Kind,
		Title:     naming.ExtraTitleFromFile(candidate.Path),
	}
}

// extraContentID is the content id for an extra backed by path: the id its
// file row already carries, so rescans converge after the parent's id changes,
// or contentid.ForLocal(path). A file first scanned as primary content can
// have given an unmatched local parent that same id (a trailer that was the
// first file of its show), and the parent wins the watch lookup, so the extra
// takes an id derived from the path under a separate marker instead.
func extraContentID(path, parentID string, existing *scanStateFile) string {
	if existing != nil && existing.ExtraID != "" && existing.ExtraID != parentID {
		return existing.ExtraID
	}
	id := contentid.ForLocal(path)
	if id == parentID {
		id = contentid.ForLocal(path + "\x00extra")
	}
	return id
}

type extraParentLookup struct {
	folderID     int
	candidate    extraCandidate
	rootSet      map[string]bool
	excludePaths []string
}

// resolve finds the content id of the item owning an extra.
func (l extraParentLookup) resolve(ctx context.Context, db rowsQueryer) (extraParent, error) {
	parents, err := resolveExtraParents(ctx, db, []extraParentLookup{l})
	return parents[l.candidate.Path], err
}

// resolveExtraParents finds the content ids of the items owning a folder's
// extras, by extra path. An extra without an entry has no owner.
//
// Directory-classified extras bind to the directory containing the
// supplemental folder ("Movie (2020)/" for "Movie (2020)/Extras/x.mkv"),
// requiring that directory to hold exactly one item. Suffix-classified files
// first try the sibling primary file sharing their stem ("Movie A.mkv" for
// "Movie A-trailer.mkv"), so flat multi-movie folders bind correctly, then
// fall back to the unambiguous-directory rule. Library roots never bind.
// excludePaths are extra files whose rows must not count toward the
// directory's owners (see processExtraFiles).
func resolveExtraParents(ctx context.Context, db rowsQueryer, lookups []extraParentLookup) (map[string]extraParent, error) {
	var paths, bases, excluded []string
	for _, l := range lookups {
		stem := extraParentStem(l.candidate.Path)
		if l.candidate.SupplementalDir != "" || stem == "" {
			continue
		}
		base := filepath.Join(extraParentLookupDir(l.candidate), stem)
		paths, bases = append(paths, l.candidate.Path), append(bases, base)
		excluded = append(excluded, stemExclusions(l.excludePaths, base)...)
	}
	parents := make(map[string]extraParent, len(lookups))
	if len(paths) > 0 {
		var err error
		if parents, err = findExtraParentsForStem(ctx, db, lookups[0].folderID, paths, bases, nonNil(excluded)); err != nil {
			return nil, err
		}
	}

	paths, excluded = nil, nil
	var dirs []string
	seen := make(map[string]bool)
	for _, l := range lookups {
		// A pending stem still takes precedence over unrelated siblings.
		if _, ok := parents[l.candidate.Path]; ok {
			continue
		}
		dir := extraParentLookupDir(l.candidate)
		if l.rootSet[filepath.Clean(dir)] {
			// The extra (or its supplemental dir) sits at the library root — no
			// single owner.
			continue
		}
		paths, dirs = append(paths, l.candidate.Path), append(dirs, dir)
		if !seen[dir] {
			seen[dir] = true
			excluded = append(excluded, l.excludePaths...)
		}
	}
	if len(paths) == 0 {
		return parents, nil
	}
	byDir, err := findExtraParentsForDir(ctx, db, lookups[0].folderID, paths, dirs, nonNil(excluded))
	if err != nil {
		return nil, err
	}
	maps.Copy(parents, byDir)
	return parents, nil
}

// nonNil keeps an empty list from reaching PostgreSQL as NULL, which would
// reject every candidate.
func nonNil(paths []string) []string {
	if paths == nil {
		return []string{}
	}
	return paths
}

func extraParentStem(path string) string {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if idx := strings.LastIndexAny(stem, "-."); idx > 0 {
		stem = strings.TrimSpace(stem[:idx])
	}
	return stem
}

// extraParentLookupDir is the directory whose single item owns the extra: the
// title folder above a supplemental dir, or the file's own directory for a
// suffix-classified extra.
func extraParentLookupDir(candidate extraCandidate) string {
	if candidate.SupplementalDir == "" {
		return filepath.Dir(candidate.Path)
	}
	return firstNonSupplementalAncestor(candidate.SupplementalDir)
}

// extraFileUnchanged reports whether an extra's row already describes the file
// on disk, so a scan can leave it alone. A row ffprobe rejected for these same
// bytes counts as unchanged too: probing them again would only fail again.
func extraFileUnchanged(existing *scanStateFile, extraID string, fileSize int64, fileModifiedAt time.Time) bool {
	return existing != nil && existing.ExtraID == extraID &&
		existing.FileSize == fileSize &&
		existing.FileModifiedAt != nil && existing.FileModifiedAt.Equal(fileModifiedAt) &&
		(existing.ProbeUpdatedAt != nil || probeRejectionStands(existing, fileSize, fileModifiedAt)) &&
		existing.MissingSince == nil
}

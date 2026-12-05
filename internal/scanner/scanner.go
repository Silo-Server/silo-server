package scanner

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
	"github.com/Silo-Server/silo-server/internal/themesongs"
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

// ignoredMovieSupplementalDirNames holds movie-library directory names whose
// contents are never playable content (noise). Extras-shaped directories
// (Trailers/, Featurettes/, ...) are NOT in this set: they are walked and
// classified via extrasDirKinds instead of discarded. Subtitle discovery
// reads the subtitle folders (subtitleDirLabels) on its own.
var ignoredMovieSupplementalDirNames = map[string]bool{
	"sample":    true,
	"samples":   true,
	"subs":      true,
	"subtitles": true,
}

// extraDirLabel and extrasDirLabel are the normalized names of an Extras/
// folder, the one extras folder where an episode code can keep a file an
// episode (see keepsEpisodeToken).
const (
	extraDirLabel  = "extra"
	extrasDirLabel = "extras"
)

// extrasDirKinds classifies supplemental directory names (normalized via
// normalizeScannerDirLabel) into the shared extra-kind vocabulary. The set
// mirrors the Jellyfin/Plex extras folder convention ("other" included: both
// conventions document it).
//
// Deliberately absent: the plural "others", which is in neither convention.
// Convention labels can also appear as content-scope folder names ("movies/
// other/<Movie>/<file>", "movies/shorts/..."); those never classify as extras
// because extrasClassifier only honors a convention-named dir owned by a
// title folder — one that holds media of its own or belongs to a show, which
// library roots and organizational folders do not.
var extrasDirKinds = map[string]models.ExtraKind{
	extraDirLabel:       models.ExtraKindOther,
	extrasDirLabel:      models.ExtraKindOther,
	"other":             models.ExtraKindOther,
	"featurette":        models.ExtraKindFeaturette,
	"featurettes":       models.ExtraKindFeaturette,
	"behind the scenes": models.ExtraKindBehindTheScenes,
	"deleted scene":     models.ExtraKindDeletedScene,
	"deleted scenes":    models.ExtraKindDeletedScene,
	"trailer":           models.ExtraKindTrailer,
	"trailers":          models.ExtraKindTrailer,
	"teaser":            models.ExtraKindTeaser,
	"teasers":           models.ExtraKindTeaser,
	"clip":              models.ExtraKindClip,
	"clips":             models.ExtraKindClip,
	"bloopers":          models.ExtraKindBloopers,
	"interviews":        models.ExtraKindOther,
	"scenes":            models.ExtraKindOther,
	"shorts":            models.ExtraKindOther,
}

var scannerDirSeparators = strings.NewReplacer(".", " ", "_", " ", "-", " ")

func normalizeScannerDirLabel(name string) string {
	surface := strings.ToLower(strings.TrimSpace(name))
	surface = scannerDirSeparators.Replace(surface)
	return strings.Join(strings.Fields(surface), " ")
}

func shouldSkipMovieSupplementalDir(path string) bool {
	label := normalizeScannerDirLabel(filepath.Base(path))
	if label == "" {
		return false
	}
	return ignoredMovieSupplementalDirNames[label]
}

func shouldSkipMovieSupplementalFile(path string) bool {
	baseNoExt := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	surface := normalizeScannerDirLabel(baseNoExt)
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

// Scanner discovers and indexes media files in media folders.
// scannerImageCacher is the slice of imagecache.Cacher the book scanners and
// local extras use.
// Wired via SetImageCacher; nil-safe when absent.
type scannerImageCacher interface {
	audiobookCoverCacher
	ebookCoverCacher
	extraStillCacher
}

type Scanner struct {
	fileRepo             *FileRepository
	rootSnapshotRepo     *ScannedRootRepository
	groupSnapshotRepo    *ScannedGroupRepository
	rootOverrideRepo     *MediaRootOverrideRepository
	groupOverrideRepo    *MediaGroupOverrideRepository
	identityOverrideRepo *MediaIdentityOverrideRepository
	locationRepo         *ObservedLocationRepository
	groupLocationRepo    *GroupLocationRepository
	folderRepo           *catalog.FolderRepository
	libraryRepo          *catalog.LibraryItemRepository
	episodeLibraryRepo   *catalog.EpisodeLibraryRepository
	itemRepo             *catalog.ItemRepository
	personRepo           *catalog.PersonRepository
	episodeRepo          *catalog.EpisodeRepository
	extraRepo            *catalog.ExtraRepository
	ffprobePath          string
	artworkStore         blobstore.Store // artwork backend (may be nil)
	imageCacher          scannerImageCacher
	// workers is atomic so admin settings changes can resize the per-scan
	// worker pool while a scan is running (applies to the next scan).
	workers             atomic.Int32
	emptyTrashAfterScan bool
	// fileRemovalGrace is how long a file must have been marked missing before
	// emptying trash hard-deletes its row. Missing files are hidden from
	// clients immediately; the grace only delays losing per-file state so a
	// file that reappears (flapping mount, reverted upgrade) restores cheaply.
	// Membership reconciliation also holds an orphaned item for as long, so a
	// replacement file relinks to it (see catalog WithRemovalGrace).
	fileRemovalGrace     time.Duration
	markerFetcher        func(context.Context, string) *IntroCreditsMarkers
	markerPrefix         markerPrefixCache
	metadataQueue        MetadataQueueProducer
	ebookEnrichmentQueue EbookEnrichmentQueue
	movieQueueSyncer     MovieQueueSyncer
	seriesQueueSyncer    SeriesQueueSyncer
	literaryWorkLinker   LiteraryWorkLinker
	// scanBatchSize overrides defaultFullScanBatchSize when positive.
	scanBatchSize int
}

// SetImageCacher installs the imagecache.Cacher used by book scanners to push
// embedded cover art into the public assets bucket. Optional; if unset, local
// covers are not extracted.
func (s *Scanner) SetImageCacher(cacher scannerImageCacher) {
	if s == nil {
		return
	}
	s.imageCacher = cacher
}

// SetWorkers updates the scan worker pool size. Safe for concurrent use; the
// next scan run picks the new value up. Values below 1 are ignored.
func (s *Scanner) SetWorkers(workers int) {
	if s == nil || workers < 1 {
		return
	}
	s.workers.Store(int32(workers))
}

func (s *Scanner) workerCount() int { return int(s.workers.Load()) }

const scanProgressLogInterval = 10 * time.Second

// MetadataQueueProducer enqueues durable initial metadata work rows after a
// successful scan upsert.
type MetadataQueueProducer interface {
	EnqueueMovieFile(ctx context.Context, fileID int) error
	EnqueueSeriesRoot(ctx context.Context, folderID int, observedRootPath string) error
}

// EbookEnrichmentQueue durably schedules provider enrichment without running
// provider work in the scanner.
type EbookEnrichmentQueue interface {
	Enqueue(ctx context.Context, contentID string, priority int) error
	ReconcileMissing(ctx context.Context, folderID, priority, limit int) (reconciled, inspected int, wrapped bool, err error)
}

type LiteraryWorkLinker interface {
	AutoLinkContent(ctx context.Context, contentID string) (workID string, linked bool, err error)
}

func (s *Scanner) SetLiteraryWorkLinker(linker LiteraryWorkLinker) {
	if s == nil {
		return
	}
	s.literaryWorkLinker = linker
}

// MovieQueueSyncer synchronizes pending movie-file match queue state from the
// scanner's persisted file rows and hands unresolved extras to pending matches.
type MovieQueueSyncer interface {
	DeferMovieExtras(ctx context.Context, folderID int, assignPaths func([]string) map[string][]string) (map[string]bool, error)
	SyncForFolder(ctx context.Context, folderID int) error
	SyncInScope(ctx context.Context, folderID int, scopePath string) error
}

// SeriesQueueSyncer synchronizes pending series-root match queue state from
// the scanner's persisted snapshot tables.
type SeriesQueueSyncer interface {
	SyncForFolder(ctx context.Context, folderID int) error
	SyncInScope(ctx context.Context, folderID int, scopePath string) error
}

// NewScanner creates a new Scanner with the given dependencies.
func NewScanner(fileRepo *FileRepository, ffprobePath string, artworkStore blobstore.Store, workers int, emptyTrashAfterScan bool, fileRemovalGrace time.Duration) *Scanner {
	if workers < 1 {
		workers = 8
	}
	if fileRemovalGrace < 0 {
		fileRemovalGrace = 0
	}
	s := &Scanner{
		fileRepo:             fileRepo,
		rootSnapshotRepo:     NewScannedRootRepository(fileRepo.Pool()),
		groupSnapshotRepo:    NewScannedGroupRepository(fileRepo.Pool()),
		rootOverrideRepo:     NewMediaRootOverrideRepository(fileRepo.Pool()),
		groupOverrideRepo:    NewMediaGroupOverrideRepository(fileRepo.Pool()),
		identityOverrideRepo: NewMediaIdentityOverrideRepository(fileRepo.Pool()),
		locationRepo:         NewObservedLocationRepository(fileRepo.Pool()),
		groupLocationRepo:    NewGroupLocationRepository(fileRepo.Pool()),
		folderRepo:           catalog.NewFolderRepository(fileRepo.Pool()),
		libraryRepo:          catalog.NewLibraryItemRepository(fileRepo.Pool()).WithRemovalGrace(fileRemovalGrace),
		episodeLibraryRepo:   catalog.NewEpisodeLibraryRepository(fileRepo.Pool()),
		itemRepo:             catalog.NewItemRepository(fileRepo.Pool()),
		personRepo:           catalog.NewPersonRepository(fileRepo.Pool()),
		episodeRepo:          catalog.NewEpisodeRepository(fileRepo.Pool()),
		extraRepo:            catalog.NewExtraRepository(fileRepo.Pool()),
		ffprobePath:          ffprobePath,
		artworkStore:         artworkStore,
		emptyTrashAfterScan:  emptyTrashAfterScan,
		fileRemovalGrace:     fileRemovalGrace,
		markerFetcher:        nil,
	}
	s.SetWorkers(workers)
	return s
}

func (s *Scanner) SetSearchIndexProvider(provider string) {
	if s == nil || s.itemRepo == nil {
		return
	}
	s.itemRepo.WithActiveSearchProvider(provider)
}

// SetSeriesQueueSyncer installs the optional pending-series root queue synchronizer.
func (s *Scanner) SetSeriesQueueSyncer(syncer SeriesQueueSyncer) {
	if s == nil {
		return
	}
	s.seriesQueueSyncer = syncer
}

// SetMovieQueueSyncer installs the optional pending movie-file match queue synchronizer.
func (s *Scanner) SetMovieQueueSyncer(syncer MovieQueueSyncer) {
	if s == nil {
		return
	}
	s.movieQueueSyncer = syncer
}

// SetMetadataQueueProducer installs the optional inline metadata queue producer.
func (s *Scanner) SetMetadataQueueProducer(producer MetadataQueueProducer) {
	if s == nil {
		return
	}
	s.metadataQueue = producer
}

func (s *Scanner) SetEbookEnrichmentQueue(queue EbookEnrichmentQueue) {
	if s == nil {
		return
	}
	s.ebookEnrichmentQueue = queue
}

// ScanFolder walks a media folder's directory tree, discovers media files,
// probes them for technical data, and upserts them into the database.
// Files previously in the DB that no longer exist on disk are marked as missing.
//
// Audiobook libraries are handled by ScanAudiobookFolder and podcast
// libraries by ScanPodcastFolder; both bypass the per-file movie/TV
// pipeline entirely.
func (s *Scanner) ScanFolder(ctx context.Context, folder *models.MediaFolder) (*ScanResult, error) {
	watchCtx, stopWatch := s.watchFolderContext(ctx, folder.ID)
	defer stopWatch()

	if librarykind.IsAudiobook(folder.Type) {
		result, err := s.ScanAudiobookFolder(watchCtx, folder, true)
		if err != nil {
			return nil, err
		}
		if err := s.syncFolderScopedAudioLibraryState(watchCtx, folder.ID); err != nil {
			return nil, err
		}
		return result, nil
	}

	if librarykind.IsPodcast(folder.Type) {
		result, err := s.ScanPodcastFolder(watchCtx, folder)
		if err != nil {
			return nil, err
		}
		if err := s.syncFolderScopedAudioLibraryState(watchCtx, folder.ID); err != nil {
			return nil, err
		}
		return result, nil
	}

	if librarykind.IsManga(folder.Type) {
		return s.ScanMangaFolder(watchCtx, folder)
	}

	if librarykind.IsEbook(folder.Type) {
		return s.ScanEbookFolder(watchCtx, folder)
	}

	watchCtx = context.WithValue(watchCtx, walkListingsKey{}, newWalkListings())
	result, err := s.scanPaths(watchCtx, folder, folder.Paths, folder.Paths, true)
	if err == nil && result != nil && !result.EmptyRootGuarded {
		err = s.scanOptionalThemeSongs(watchCtx, folder, "", false, result.UnreachableRoots)
	}
	return result, err
}

// ScanSubtree walks a single subtree within a media folder and reconciles only
// files that live beneath that subtree. subtreePath must lie under one of
// folder's roots. A podcast library scans the whole show folder that holds
// the subtree (see scanPodcastSubtree).
func (s *Scanner) ScanSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*ScanResult, error) {
	cleanSubtree := filepath.Clean(subtreePath)
	if err := requirePathInLibrary(cleanSubtree, folder); err != nil {
		return nil, err
	}
	// A subtree scan under a skipped library root would walk nothing and
	// retire the subtree piece by piece, bypassing the empty-root guard. Only
	// a full library scan decides what happens to a skipped root's catalog,
	// so the subtree is reported as not verified.
	// Every root that holds the subtree counts, and a root nested in another
	// is also skipped when the outer root's rules exclude it.
	for _, root := range cleanScanRoots(folder.Paths) {
		if !pathWithinAnyRoot(cleanSubtree, []string{root}) {
			continue
		}
		skipped, err := libraryRootSkipped(root)
		if err != nil {
			// Without the root's rules the scope cannot tell what it excludes.
			return nil, fmt.Errorf("library root %s: %w", root, err)
		}
		if !skipped {
			// An unreadable ancestor is left to the walk, which records it
			// as a walk failure and protects the subtree.
			_, skipped, _ = scanRootIgnoreRules(root, folder.Paths)
		}
		if skipped {
			slog.InfoContext(ctx, "scanner: library root is skipped by its ignore files; leaving subtree to a full library scan", "component", "scanner",
				"folder_id", folder.ID,
				"root", root,
				"scope", cleanSubtree,
			)
			return &ScanResult{ProtectedPaths: []string{cleanSubtree}}, nil
		}
	}
	watchCtx, stopWatch := s.watchFolderContext(ctx, folder.ID)
	defer stopWatch()
	if librarykind.IsAudiobook(folder.Type) {
		// collectAudiobookRootScans widens the scope (audiobookScopeRoot); a
		// file is scanned through its folder.
		scope := filepath.Clean(subtreePath)
		if info, statErr := fspath.Stat(scope); statErr == nil && !info.IsDir() {
			scope = filepath.Dir(scope)
		}
		scanRoot, err := cleanScopedAudiobookScanRoot(scope)
		if err != nil {
			return nil, err
		}
		result, err := s.scanAudiobookPaths(watchCtx, folder, []string{scanRoot}, false, true, "")
		if err != nil {
			return nil, err
		}
		if err := s.syncFolderScopedAudioLibraryState(watchCtx, folder.ID); err != nil {
			return nil, err
		}
		return result, nil
	}
	if librarykind.IsPodcast(folder.Type) {
		return s.scanPodcastSubtree(watchCtx, folder, cleanSubtree)
	}
	if librarykind.IsManga(folder.Type) {
		return s.scanMangaPaths(watchCtx, folder, []string{cleanSubtree}, false)
	}
	if librarykind.IsEbook(folder.Type) {
		return s.scanEbookPaths(watchCtx, folder, []string{cleanSubtree}, false)
	}
	watchCtx = context.WithValue(watchCtx, walkListingsKey{}, newWalkListings())
	result, err := s.scanPaths(watchCtx, folder, []string{cleanSubtree}, []string{cleanSubtree}, false)
	if err == nil && result != nil && !result.EmptyRootGuarded {
		err = s.scanOptionalThemeSongs(watchCtx, folder, cleanSubtree, false, nil)
	}
	return result, err
}

func cleanScopedAudiobookScanRoot(path string) (string, error) {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." || clean == ".." || clean == string(filepath.Separator) ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) || !filepath.IsAbs(clean) {
		return "", fmt.Errorf("invalid audiobook scan root: %s", path)
	}
	return clean, nil
}

// walkMode tells walkLogicalTree which file extensions to surface and
// which library-specific filename heuristics (sample/extra skipping)
// to apply.
type walkMode int

const (
	walkModeVideo     walkMode = iota // bare video walk: video extensions, no movie skipping
	walkModeMovie                     // movie library: video extensions + sample/extra skipping
	walkModeAudiobook                 // audiobook library: audio extensions, no skipping
	walkModePodcast                   // podcast library: audio extensions, no skipping
	walkModeEbook                     // ebook library: ebook extensions, no skipping
)

// walkModeFor derives a walkMode from a media_folders.type string.
// Unknown types default to walkModeVideo so existing call sites that
// pass arbitrary types preserve their prior behavior.
func walkModeFor(folderType string) walkMode {
	switch {
	case librarykind.IsMovie(folderType):
		return walkModeMovie
	case librarykind.IsAudiobook(folderType):
		return walkModeAudiobook
	case librarykind.IsPodcast(folderType):
		return walkModePodcast
	case librarykind.IsEbook(folderType):
		return walkModeEbook
	case librarykind.IsManga(folderType):
		// Manga chapters are .cbz/.cbr archives, surfaced by the ebook walk.
		return walkModeEbook
	default:
		return walkModeVideo
	}
}

// acceptsPath reports whether the file at path belongs to the file types
// this walk mode is looking for. Video modes need the full path, not just the
// name: SupportsVideoFile rejects streams inside disc folder structures.
func (m walkMode) acceptsPath(path string) bool {
	switch m {
	case walkModeAudiobook, walkModePodcast:
		return SupportsAudioFile(path)
	case walkModeEbook:
		return SupportsEbookFile(path)
	default:
		return SupportsVideoFile(path)
	}
}

// walkReport is what the walk observes beyond the media files it catalogs.
type walkReport struct {
	configuredRoots []string
	ignoredRoots    []string
	// unsupported lists the video files skipped because of their type.
	unsupported []UnsupportedFile
	// unreadableEntries lists the walk failures that may be single files: an
	// entry the walk could not stat, or a symlink it could not resolve. The
	// other walk failures are directories it could not read.
	unreadableEntries []string
	// sidecars lists the local metadata and trickplay sidecars in every
	// directory a video walk read. It is nil for other library types.
	sidecars *walkSidecars
}

func (r *walkReport) noteIgnoredPath(path string) {
	if r == nil {
		return
	}
	for _, root := range r.configuredRoots {
		if pathWithinAnyRoot(root, []string{path}) {
			r.ignoredRoots = appendUniquePath(r.ignoredRoots, root)
		}
	}
}

func (r *walkReport) into(result *ScanResult) {
	if r == nil || result == nil {
		return
	}
	r.sidecars.into(result)
	result.UnsupportedFiles = r.unsupported
	result.IgnoredRoots = r.ignoredRoots
	result.UnreadableEntries = r.unreadableEntries
}

// collectWalkFile appends path to filePaths when the walk mode accepts it.
// Video walks log, at debug level, a video file they deliberately skip, and
// record video files skipped because of their type in unsupported when
// non-nil, so a title missing from the catalog can be traced to the file.
// Hidden files (SkippedFileName) are logged at debug level only.
func (m walkMode) collectWalkFile(ctx context.Context, path string, filePaths *[]string, unsupported *[]UnsupportedFile) {
	if m.acceptsPath(path) {
		*filePaths = append(*filePaths, path)
		return
	}
	if m != walkModeVideo && m != walkModeMovie {
		return
	}
	if isHiddenVideoFile(path) {
		slog.DebugContext(ctx, "scanner: skipped unsupported video file", "component", "scanner", "path", path, "reason", hiddenFileSkipReason)
		return
	}
	if reason := unsupportedVideoFileReason(path); reason != "" {
		slog.DebugContext(ctx, "scanner: skipped unsupported video file", "component", "scanner", "path", path, "reason", UnsupportedReasonMessage(reason))
		if unsupported != nil {
			*unsupported = append(*unsupported, UnsupportedFile{Path: path, Reason: reason})
		}
	}
}

func canonicalWalkPath(path string) (string, error) {
	resolved, err := fspath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(resolved)
	if err == nil {
		resolved = abs
	}
	return filepath.Clean(resolved), nil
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

// recordWalkFailure counts an entry the walk could not read or resolve.
// Callers that pass a non-nil counter (the book scanners) use it to exclude
// incompletely walked roots from missing-file reconciliation; the video walk
// passes nil and keeps its historical log-and-continue behavior.
// recordWalkFailure notes the logical path the walk could not read or resolve.
//
// The path matters, not just the count: an unreadable directory hides whatever
// was inside it, but a dangling symlink hides nothing beyond itself. Recording
// where each failure happened lets callers protect exactly the affected
// subtree instead of the whole library root — otherwise a single permanently
// broken symlink would suppress missing-file reconciliation for that root on
// every future scan, and genuinely deleted titles would never be retired.
func recordWalkFailure(failures *[]string, path string) {
	if failures != nil {
		*failures = append(*failures, path)
	}
}

// readDirectoryWithRetry tolerates transient mount/listing failures without
// slowing successful reads. Three attempts add at most 300ms of backoff;
// cancellation interrupts that wait but cannot interrupt os.ReadDir itself.
func readDirectoryWithRetry(ctx context.Context, path string, readDir func(string) ([]os.DirEntry, error)) ([]os.DirEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := readDir(path)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err == nil || attempt == 2 {
			return entries, err
		}
		timer := time.NewTimer(100 * time.Millisecond << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

const (
	parallelWalkWorkers  = 32
	parallelWalkMaxQueue = 4096
	// A small directory fits in one batch. Only two workers may read
	// beyond it at once, including time spent processing the listing.
	walkListingBatch   = 512
	wideListingWorkers = 2
)

type walkDirectoryReader func(string, int, func() error) ([]os.DirEntry, error)

type walkTask struct {
	logicalPath    string
	physicalPath   string
	rules          []ignoreRules
	parentResolved bool
	knownDir       bool
	isSymlink      bool
	filterDir      bool
}

// Callers filter inherited patterns before resolving or entering a path.
//
// The walk lists directories in parallel. When two logical paths reach one
// physical directory (a symlink alias), the sequential depth-first walk always
// kept the path that sorts first, so cataloged logical paths stay stable from
// scan to scan. Parallel workers can claim the directory in either order. A
// claim race that the later path won is detected, and only then the walk
// repeats in depth-first order (reusing cached listings when the caller
// enabled a walk listing cache). If every alias collision kept the earlier
// path, the parallel result equals the sequential one.
func walkLogicalTree(
	ctx context.Context,
	logicalPath string,
	physicalPath string,
	mode walkMode,
	visitedPhysicalDirs map[string]struct{},
	ignoreRulesStack []ignoreRules,
	filePaths *[]string,
	walkFailures *[]string,
	sidecars *walkSidecars,
	readDir walkDirectoryReader,
) error {
	var report *walkReport
	if sidecars != nil {
		report = &walkReport{sidecars: sidecars}
	}
	return walkLogicalTreeWithReport(ctx, logicalPath, physicalPath, mode, visitedPhysicalDirs, ignoreRulesStack, filePaths, walkFailures, report, readDir)
}

func walkLogicalTreeWithReport(
	ctx context.Context,
	logicalPath string,
	physicalPath string,
	mode walkMode,
	visitedPhysicalDirs map[string]struct{},
	ignoreRulesStack []ignoreRules,
	filePaths *[]string,
	walkFailures *[]string,
	report *walkReport,
	readDir walkDirectoryReader,
) error {
	root := walkTask{
		logicalPath:  logicalPath,
		physicalPath: physicalPath,
		rules:        ignoreRulesStack[:len(ignoreRulesStack):len(ignoreRulesStack)],
	}
	listings := scanWalkListings(ctx)
	walk := newLogicalTreeWalkWithReport(mode, visitedPhysicalDirs, report, readDir, listings, false)
	if err := walk.run(ctx, root); err != nil {
		return err
	}
	if walk.orderDependent {
		slog.DebugContext(ctx, "scanner: symlink alias claimed out of order; repeating walk in depth-first order", "component", "scanner", "path", logicalPath)
		walk = newLogicalTreeWalkWithReport(mode, visitedPhysicalDirs, report, readDir, listings, true)
		worker := walkWorker{logicalTreeWalk: walk}
		if err := worker.runTask(ctx, root); err != nil {
			return err
		}
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}

	for physical := range walk.claims {
		visitedPhysicalDirs[physical] = struct{}{}
	}
	slices.Sort(walk.files)
	*filePaths = append(*filePaths, walk.files...)
	if walkFailures != nil {
		slices.Sort(walk.failures)
		*walkFailures = append(*walkFailures, walk.failures...)
	}
	if report != nil {
		// Only publish the final walk, so all reported observations use the
		// winning alias and deterministic ordering.
		slices.SortFunc(walk.unsupported, func(a, b UnsupportedFile) int {
			if c := cmp.Compare(a.Path, b.Path); c != 0 {
				return c
			}
			return cmp.Compare(a.Reason, b.Reason)
		})
		report.unsupported = append(report.unsupported, walk.unsupported...)
		slices.Sort(walk.ignoredRoots)
		for _, ignored := range walk.ignoredRoots {
			report.ignoredRoots = appendUniquePath(report.ignoredRoots, ignored)
		}
		slices.Sort(walk.unreadableEntries)
		report.unreadableEntries = append(report.unreadableEntries, walk.unreadableEntries...)
		if report.sidecars != nil {
			report.sidecars.metadata.merge(walk.sidecars.metadata)
			maps.Copy(report.sidecars.trickplay, walk.sidecars.trickplay)
		}
	}
	return nil
}

type logicalTreeWalk struct {
	mode              walkMode
	readDir           walkDirectoryReader
	wideListings      chan struct{}
	listings          *walkListings
	configuredRoots   []string
	recordUnsupported bool
	// sequential runs child tasks inline in entry order: the depth-first
	// order the deterministic rerun needs.
	sequential bool
	// prior holds physical directories that earlier walk roots claimed. It is
	// read-only while this walk runs.
	prior map[string]struct{}

	mu                sync.Mutex        // protects the fields below
	claims            map[string]string // physical directory -> logical path that claimed it
	orderDependent    bool              // a later logical path won a claim race
	files             []string
	failures          []string
	unsupported       []UnsupportedFile
	ignoredRoots      []string
	unreadableEntries []string
	sidecars          *walkSidecars

	qMu       sync.Mutex
	cond      *sync.Cond
	queue     []walkTask
	maxQueue  int
	peakQueue int
	pending   int
	workers   int
	walkErr   error
	wg        sync.WaitGroup
}

func newLogicalTreeWalk(mode walkMode, prior map[string]struct{}, recordSidecars bool, readDir walkDirectoryReader, listings *walkListings, sequential bool) *logicalTreeWalk {
	w := &logicalTreeWalk{
		mode:         mode,
		readDir:      readDir,
		listings:     listings,
		sequential:   sequential,
		prior:        prior,
		claims:       make(map[string]string),
		maxQueue:     parallelWalkMaxQueue,
		wideListings: make(chan struct{}, wideListingWorkers),
	}
	if recordSidecars {
		w.sidecars = newWalkSidecars()
	}
	w.cond = sync.NewCond(&w.qMu)
	return w
}

func newLogicalTreeWalkWithReport(mode walkMode, prior map[string]struct{}, report *walkReport, readDir walkDirectoryReader, listings *walkListings, sequential bool) *logicalTreeWalk {
	w := newLogicalTreeWalk(mode, prior, report != nil && report.sidecars != nil, readDir, listings, sequential)
	if report != nil {
		w.configuredRoots = report.configuredRoots
		w.recordUnsupported = true
	}
	return w
}

// walkOrderBefore reports whether logical path a comes before b in the
// sequential depth-first walk, which visits entries in os.ReadDir (name)
// order: paths compare component by component, and an ancestor comes before
// its descendants.
func walkOrderBefore(a, b string) bool {
	for {
		ai := strings.IndexByte(a, filepath.Separator)
		bi := strings.IndexByte(b, filepath.Separator)
		ah, bh := a, b
		if ai >= 0 {
			ah = a[:ai]
		}
		if bi >= 0 {
			bh = b[:bi]
		}
		if ah != bh {
			// ReadDir sorted the raw names before fspath encoded them.
			return fspath.Decode(ah) < fspath.Decode(bh)
		}
		if ai < 0 || bi < 0 {
			return ai < 0 && bi >= 0
		}
		a, b = a[ai+1:], b[bi+1:]
	}
}

func (w *logicalTreeWalk) run(ctx context.Context, root walkTask) error {
	w.qMu.Lock()
	w.queue = append(w.queue, root)
	w.peakQueue = max(w.peakQueue, len(w.queue))
	w.pending = 1
	w.workers = 1
	w.qMu.Unlock()

	w.worker(ctx)
	w.wg.Wait()

	w.qMu.Lock()
	err := w.walkErr
	w.qMu.Unlock()
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// The sequential walk and queue overflow both descend inline. They reuse
// their worker's slot so a parent never waits for a slot held by itself.
type walkWorker struct {
	*logicalTreeWalk
	holdsWideSlot bool
}

func (w *walkWorker) beforeMore(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if w.holdsWideSlot {
		return ctx.Err()
	}
	select {
	case w.wideListings <- struct{}{}:
		w.holdsWideSlot = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// scheduleChild queues a child task when parallel queue capacity permits and
// otherwise executes it inline on the current worker. This bounds w.queue
// without blocking workers (preventing queue-full deadlocks) and runs entries
// strictly depth-first when w.sequential is set.
func (w *walkWorker) scheduleChild(ctx context.Context, task walkTask) error {
	if w.sequential {
		return w.runTask(ctx, task)
	}
	w.qMu.Lock()
	if w.walkErr != nil {
		err := w.walkErr
		w.qMu.Unlock()
		return err
	}
	if len(w.queue) < w.maxQueue {
		w.queue = append(w.queue, task)
		w.peakQueue = max(w.peakQueue, len(w.queue))
		w.pending++
		want := min(parallelWalkWorkers, len(w.queue)+1)
		spawn := max(0, want-w.workers)
		w.workers += spawn
		w.cond.Signal()
		w.qMu.Unlock()
		for range spawn {
			w.wg.Go(func() { w.worker(ctx) })
		}
		return nil
	}
	w.qMu.Unlock()
	return w.runTask(ctx, task)
}

func (w *logicalTreeWalk) setErr(err error) {
	if err == nil {
		return
	}
	w.qMu.Lock()
	if w.walkErr == nil {
		w.walkErr = err
	}
	w.queue = nil
	w.cond.Broadcast()
	w.qMu.Unlock()
}

func (w *logicalTreeWalk) worker(ctx context.Context) {
	worker := walkWorker{logicalTreeWalk: w}
	for {
		w.qMu.Lock()
		for len(w.queue) == 0 && w.pending > 0 && w.walkErr == nil {
			w.cond.Wait()
		}
		if w.walkErr != nil || len(w.queue) == 0 {
			w.qMu.Unlock()
			return
		}
		// LIFO keeps directory depth bounded while fanning out across siblings.
		last := len(w.queue) - 1
		task := w.queue[last]
		w.queue[last] = walkTask{}
		w.queue = w.queue[:last]
		w.qMu.Unlock()

		if err := worker.runTask(ctx, task); err != nil {
			w.setErr(err)
		}

		w.qMu.Lock()
		w.pending--
		if w.pending == 0 {
			w.cond.Broadcast()
		}
		w.qMu.Unlock()
	}
}

func (w *walkWorker) runTask(ctx context.Context, task walkTask) error {
	switch {
	case task.isSymlink:
		return w.followLink(ctx, task.logicalPath, task.physicalPath, task.rules, task.filterDir)
	case task.knownDir:
		return w.directory(ctx, task.logicalPath, task.physicalPath, task.rules)
	default:
		return w.path(ctx, task.logicalPath, task.physicalPath, task.rules, task.parentResolved)
	}
}

func (w *walkWorker) path(ctx context.Context, logicalPath, physicalPath string, rules []ignoreRules, parentResolved bool) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	info, err := fspath.Lstat(physicalPath)
	if err != nil {
		w.recordEntryFailure(ctx, "lstat", logicalPath, physicalPath, err)
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return w.followLink(ctx, logicalPath, physicalPath, rules, false)
	}
	if !info.IsDir() {
		w.collectFile(ctx, logicalPath)
		return nil
	}
	// The parent directory was resolved before visiting its entries. Only
	// walk roots and symlink targets need a separate full path resolution.
	if !parentResolved {
		physicalPath, err = canonicalWalkPath(physicalPath)
		if err != nil {
			w.recordFailure(ctx, "resolve directory", logicalPath, physicalPath, err)
			return nil
		}
	}
	return w.directory(ctx, logicalPath, physicalPath, rules)
}

func (w *walkWorker) directory(ctx context.Context, logicalPath, physicalPath string, rules []ignoreRules) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if _, seen := w.prior[physicalPath]; seen {
		return nil
	}
	w.mu.Lock()
	if owner, seen := w.claims[physicalPath]; seen {
		if walkOrderBefore(logicalPath, owner) {
			w.orderDependent = true
		}
		w.mu.Unlock()
		return nil
	}
	w.claims[physicalPath] = logicalPath
	w.mu.Unlock()

	if w.mode == walkModeMovie && shouldSkipMovieSupplementalDir(logicalPath) {
		return nil
	}

	if !w.holdsWideSlot {
		defer func() {
			if w.holdsWideSlot {
				<-w.wideListings
				w.holdsWideSlot = false
			}
		}()
	}
	entries, err := w.listDirectory(ctx, logicalPath, physicalPath)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		w.recordFailure(ctx, "read directory", logicalPath, physicalPath, err)
		return nil
	}
	if w.sidecars != nil {
		w.mu.Lock()
		w.sidecars.record(logicalPath, entries)
		w.mu.Unlock()
	}
	childRules, skip, err := dirIgnoreRules(rules, logicalPath, physicalPath, entries)
	if err != nil {
		w.recordFailure(ctx, "read ignore file", logicalPath, physicalPath, err)
		return nil
	}
	if skip {
		w.noteIgnoredPath(logicalPath)
		return nil
	}
	// Cap slice capacity so concurrent children appending new ignore rules
	// allocate their own backing array instead of racing on childRules.
	childRules = childRules[:len(childRules):len(childRules)]

	var localFiles []string
	var localUnsupported []UnsupportedFile
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		name := entry.Name()
		childLogical := filepath.Join(logicalPath, name)
		if ignoreRulesMatch(childRules, childLogical, entry.IsDir()) {
			w.noteIgnoredPath(childLogical)
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if err := w.scheduleChild(ctx, walkTask{
				logicalPath:  childLogical,
				physicalPath: filepath.Join(physicalPath, name),
				rules:        childRules,
				isSymlink:    true,
				filterDir:    true,
			}); err != nil {
				return err
			}
			continue
		}
		if entry.IsDir() {
			if SkippedDirName(name) {
				continue
			}
			// Parent physicalPath is already resolved and entry.IsDir() came
			// from ReadDir d_type, so no redundant Lstat is needed.
			if err := w.scheduleChild(ctx, walkTask{
				logicalPath:    childLogical,
				physicalPath:   filepath.Join(physicalPath, name),
				rules:          childRules,
				parentResolved: true,
				knownDir:       true,
			}); err != nil {
				return err
			}
			continue
		}
		if w.mode != walkModeMovie || !shouldSkipMovieSupplementalFile(childLogical) {
			var dst *[]UnsupportedFile
			if w.recordUnsupported {
				dst = &localUnsupported
			}
			w.mode.collectWalkFile(ctx, childLogical, &localFiles, dst)
		}
	}
	if len(localFiles) > 0 || len(localUnsupported) > 0 {
		w.mu.Lock()
		w.files = append(w.files, localFiles...)
		w.unsupported = append(w.unsupported, localUnsupported...)
		w.mu.Unlock()
	}
	return nil
}

func (w *walkWorker) listDirectory(ctx context.Context, logicalPath, physicalPath string) ([]os.DirEntry, error) {
	if entries, ok := w.listings.getPhysical(logicalPath, physicalPath); ok {
		return entries, nil
	}
	entries, err := readDirectoryWithRetry(ctx, physicalPath, func(path string) ([]os.DirEntry, error) {
		return w.readDir(path, walkListingBatch, func() error { return w.beforeMore(ctx) })
	})
	if err == nil && w.listings != nil {
		w.listings.setPhysical(logicalPath, physicalPath, entries)
	}
	return entries, err
}

func (w *walkWorker) followLink(ctx context.Context, logicalPath, physicalPath string, rules []ignoreRules, filterDirectory bool) error {
	resolved, err := canonicalWalkPath(physicalPath)
	if err != nil {
		w.recordEntryFailure(ctx, "resolve symlink", logicalPath, physicalPath, err)
		return nil
	}
	info, err := fspath.Stat(resolved)
	if err != nil {
		w.recordEntryFailure(ctx, "stat symlink target", logicalPath, resolved, err)
		return nil
	}
	if !info.IsDir() {
		w.collectFile(ctx, logicalPath)
		return nil
	}
	// Directory-only patterns apply once the link resolves to a directory.
	if filterDirectory {
		if SkippedDirName(filepath.Base(logicalPath)) {
			return nil
		}
		if ignoreRulesMatch(rules, logicalPath, true) {
			w.noteIgnoredPath(logicalPath)
			return nil
		}
	}
	return w.directory(ctx, logicalPath, resolved, rules)
}

func (w *logicalTreeWalk) collectFile(ctx context.Context, path string) {
	if w.mode != walkModeMovie || !shouldSkipMovieSupplementalFile(path) {
		w.mu.Lock()
		var dst *[]UnsupportedFile
		if w.recordUnsupported {
			dst = &w.unsupported
		}
		w.mode.collectWalkFile(ctx, path, &w.files, dst)
		w.mu.Unlock()
	}
}

func (w *logicalTreeWalk) noteIgnoredPath(path string) {
	if len(w.configuredRoots) == 0 {
		return
	}
	for _, root := range w.configuredRoots {
		if pathWithinAnyRoot(root, []string{path}) {
			w.mu.Lock()
			w.ignoredRoots = append(w.ignoredRoots, root)
			w.mu.Unlock()
		}
	}
}

func (w *logicalTreeWalk) recordFailure(ctx context.Context, operation, logicalPath, physicalPath string, err error) {
	slog.WarnContext(ctx, "scanner: walk failed", "component", "scanner", "operation", operation, "path", logicalPath, "physical_path", physicalPath, "error", err)
	w.mu.Lock()
	w.failures = append(w.failures, logicalPath)
	w.mu.Unlock()
}

func (w *logicalTreeWalk) recordEntryFailure(ctx context.Context, operation, logicalPath, physicalPath string, err error) {
	slog.WarnContext(ctx, "scanner: walk failed", "component", "scanner", "operation", operation, "path", logicalPath, "physical_path", physicalPath, "error", err)
	w.mu.Lock()
	w.failures = append(w.failures, logicalPath)
	w.unreadableEntries = append(w.unreadableEntries, logicalPath)
	w.mu.Unlock()
}

// collectLogicalFilePaths walks the given roots and returns the media files
// found, plus how many entries the walk could not read or resolve.
//
// walkLogicalTree deliberately swallows per-entry Lstat/ReadDir failures so one
// bad file cannot abort a scan of a million. That makes the returned list
// non-authoritative wherever a failure occurred: a mount that dies partway
// through traversal yields a short list that looks exactly like a large
// deletion.
//
// The second return value is the logical path of every entry the walk could
// not read or resolve. Callers must treat those paths as unreconcilable —
// anything cataloged at or under one of them may exist without having been
// seen. Scoping the protection to those paths rather than to the whole root
// matters: a dangling symlink is permanent, and protecting its entire library
// root would suppress missing-file reconciliation there on every future scan.
func collectLogicalFilePaths(ctx context.Context, walkRoots []string, libraryType string, libraryRoots []string) ([]string, []string, error) {
	filePaths, walkFailures, _, err := collectLogicalFilePathsWithReport(ctx, walkRoots, libraryType, libraryRoots)
	return filePaths, walkFailures, err
}

// collectLogicalFilePathsAndSidecars is collectLogicalFilePaths that also
// returns the sidecars in every directory a video walk read (nil for other
// library types).
func collectLogicalFilePathsAndSidecars(ctx context.Context, walkRoots []string, libraryType string, libraryRoots []string) ([]string, []string, *walkSidecars, error) {
	filePaths, walkFailures, report, err := collectLogicalFilePathsWithReport(ctx, walkRoots, libraryType, libraryRoots)
	return filePaths, walkFailures, report.sidecars, err
}

// collectLogicalFilePathsWithReport is collectLogicalFilePaths that also
// returns the walk report: video files skipped because of their type, ignored
// roots, unreadable entries, and for video libraries the sidecars in every
// directory it read.
func collectLogicalFilePathsWithReport(ctx context.Context, walkRoots []string, libraryType string, libraryRoots []string) ([]string, []string, walkReport, error) {
	filePaths := make([]string, 0)
	visitedPhysicalDirs := make(map[string]struct{})
	mode := walkModeFor(libraryType)
	walkFailures := make([]string, 0)
	report := walkReport{unsupported: make([]UnsupportedFile, 0)}
	if mode == walkModeVideo || mode == walkModeMovie {
		report.sidecars = newWalkSidecars()
		report.configuredRoots = cleanScanRoots(libraryRoots)
	}

	for _, rootPath := range walkRoots {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, nil, walkReport{}, err
			}
		}
		cleanRoot := filepath.Clean(rootPath)
		if cleanRoot == "" || cleanRoot == "." {
			continue
		}
		if scopeRootVanished(cleanRoot, libraryRoots) {
			slog.InfoContext(ctx, "scanner: scope no longer exists under its library root; reconciling it as empty", "component", "scanner", "path", cleanRoot)
			continue
		}
		rules, ignored, err := ancestorIgnoreRules(cleanRoot, libraryRoots, scanWalkListings(ctx).readAndRemember, false, nil)
		if err != nil {
			recordWalkFailure(&walkFailures, cleanRoot)
			slog.WarnContext(ctx, "scanner: ignore ancestor read failed", "path", cleanRoot, "error", err)
			continue
		}
		if ignored {
			report.noteIgnoredPath(cleanRoot)
			continue
		}
		if err := walkLogicalTreeWithReport(ctx, cleanRoot, cleanRoot, mode, visitedPhysicalDirs, rules, &filePaths, &walkFailures, &report, fspath.ReadDirBatched); err != nil {
			return nil, nil, walkReport{}, err
		}
	}

	return filePaths, walkFailures, report, nil
}

// scopeRootVanished reports whether a walk root below a configured library
// root is confirmed gone while its parent directory is still there: a deleted
// movie or series folder that a monitor or webhook scan is scoped to. Such a
// scope is empty, not unreadable, so its cataloged files are reconciled the way
// a full library scan would. Only ENOENT counts, and the parent must resolve to
// a directory. A missing parent (a missing library root, or storage that
// dropped further up), a dangling symlink at or above the scope, and permission
// or I/O errors stay walk failures. An unreachable or suspect-empty library
// root keeps its own protection. scope and libraryRoots are encoded paths.
func scopeRootVanished(scope string, libraryRoots []string) bool {
	root := scopeLibraryRoot(scope, libraryRoots)
	if root == "" || root == scope {
		return false
	}
	if _, err := fspath.Lstat(scope); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	parent, err := fspath.Stat(filepath.Dir(scope))
	return err == nil && parent.IsDir()
}

func (s *Scanner) scanPaths(
	ctx context.Context,
	folder *models.MediaFolder,
	walkRoots []string,
	reconcileRoots []string,
	allowEmptyRootGuard bool,
) (*ScanResult, error) {
	if err := s.ensureFolderEnabled(ctx, folder.ID); err != nil {
		return nil, err
	}
	if allowEmptyRootGuard {
		return s.scanFolderByRoots(ctx, folder, walkRoots, reconcileRoots)
	}

	ctx = withScopedScan(ctx, false)
	ctx, leftLocations := withLeftLocations(ctx)
	// Relinks commit as they happen, so repair the folders they left on
	// every exit, after the missing pass on success.
	defer s.repairLeftLocations(ctx, leftLocations, folder.ID)

	result := &ScanResult{}

	// Get existing files in this scan scope from the DB. Full library scans
	// returned above, so this is always a single subtree.
	existingFiles, err := s.fileRepo.GetScanStateByFolderAndPathPrefix(ctx, folder.ID, reconcileRoots[0])
	if err != nil {
		return nil, fmt.Errorf("getting existing files for folder %d path %q: %w", folder.ID, reconcileRoots[0], err)
	}

	// Build a set of existing file paths for quick lookup.
	existingByPath := make(map[string]*scanStateFile, len(existingFiles))
	for _, f := range existingFiles {
		existingByPath[f.FilePath] = f
	}
	existingContentStatuses, err := s.itemRepo.GetStatusByIDs(ctx, collectScanStateContentIDs(existingFiles))
	if err != nil {
		return nil, fmt.Errorf("loading item statuses for folder %d: %w", folder.ID, err)
	}

	// Phase 1: Collect all media file paths.
	reportProgress(ctx, ProgressUpdate{
		Phase:        "walking",
		Message:      "Discovering media files",
		CurrentScope: firstScope(reconcileRoots),
	})
	filePaths, walkFailures, walk, walkErr := collectLogicalFilePathsWithReport(ctx, walkRoots, folder.Type, folder.Paths)
	if walkErr != nil {
		return nil, fmt.Errorf("walking media roots: %w", walkErr)
	}
	walk.into(result)
	slog.InfoContext(ctx, "scanner: discovered files", "component", "scanner",
		"folder_id", folder.ID,
		"scope", firstScope(reconcileRoots),
		"files", len(filePaths),
		"unsupported_files", len(walk.unsupported),
	)
	if len(walkFailures) > 0 {
		logIncompleteWalk(ctx, folder.ID, reconcileRoots, walkFailures)
		if err := s.setPartialWalkWarning(ctx, folder.ID, len(walkFailures), true); err != nil {
			return nil, err
		}
	}
	reportProgress(ctx, ProgressUpdate{
		Phase:           "processing",
		Message:         "Processing discovered files",
		CurrentScope:    firstScope(reconcileRoots),
		TotalFiles:      len(filePaths),
		FilesDiscovered: len(filePaths),
	})

	// Track which paths we see on disk so we can detect missing files.
	// Extras count as seen (they own media_files rows) but are partitioned
	// out of identity inference and match processing below.
	seenPaths := make(map[string]bool, len(filePaths))
	for _, p := range filePaths {
		seenPaths[p] = true
	}
	primaryPaths, extraCandidates := partitionExtraPaths(filePaths, folder.Type, folder.Paths, walkRoots)
	// Files already known to hold no video take no part in inference.
	primaryPaths, knownNoVideo, retiredNoVideo, err := s.dropNoVideoPaths(ctx, folder, primaryPaths)
	if err != nil {
		return nil, fmt.Errorf("reading files without video: %w", err)
	}
	rootOverrides, err := s.loadRootOverrides(ctx, folder.ID, reconcileRoots)
	if err != nil {
		return nil, fmt.Errorf("loading root overrides: %w", err)
	}
	rootInference := inferRootAssignments(primaryPaths, folder.Type, folder.ID, rootOverrides, folder.Paths...)
	identityOverrides, err := s.loadIdentityOverrides(ctx, folder.ID)
	if err != nil {
		return nil, fmt.Errorf("loading identity overrides: %w", err)
	}
	groupInference := inferGroupAssignments(primaryPaths, folder.Type, folder.ID, rootInference.Assignments, identityOverrides)
	groupOverrides, err := s.loadGroupOverrides(ctx, folder.ID)
	if err != nil {
		return nil, fmt.Errorf("loading group overrides: %w", err)
	}
	applyGroupOverrides(&groupInference, groupOverrides)
	result.RootObservations = rootInference.Observations
	s.logRootInferenceDisagreements(rootInference.Assignments)

	// Probe before any reconciliation, not just before missing-marking.
	// Pruning deletes snapshots and observed/group locations the walk did not
	// see, so it is unsound for the same reasons marking is: a suspect-empty
	// mountpoint walks clean and reports no failures, and pruning against that
	// empty inventory strips metadata for media that is still there. Deciding
	// protection after these calls preserved the media rows while their
	// snapshots had already been deleted.
	protectedRoots, err := s.protectedConfiguredRoots(ctx, folder)
	if err != nil {
		return nil, err
	}
	unverifiedPaths := append(append([]string(nil), protectedRoots...), walkFailures...)
	result.ProtectedPaths = unverifiedPaths
	for _, file := range existingFiles {
		if !seenPaths[file.FilePath] && movePending(file.IdentityJSON) {
			protectedRoots = append(protectedRoots, file.FilePath)
		}
	}
	// Wherever the walk could not read, its file list is a lower bound rather
	// than an inventory, so anything cataloged under those paths must not be
	// reconciled. Only those paths are protected — a dangling symlink must not
	// exempt its whole library root forever.
	if len(walkFailures) > 0 {
		protectedRoots = append(append([]string(nil), protectedRoots...), walkFailures...)
	}
	pruneUnseen := len(walkFailures) == 0 && !anyPathWithinRoots(protectedRoots, reconcileRoots)

	allowEmptyCleanup := false
	if allowEmptyRootGuard && len(filePaths) == 0 && len(existingFiles) > 0 {
		var err error
		allowEmptyCleanup, err = s.folderRepo.ConsumeEmptyCleanupAllowance(ctx, folder.ID)
		if err != nil {
			return nil, fmt.Errorf("checking empty cleanup confirmation for folder %d: %w", folder.ID, err)
		}
		if !allowEmptyCleanup {
			result.EmptyRootGuarded = true
			if err := s.folderRepo.SetScanWarning(ctx, folder.ID,
				"empty_root",
				"Scan found 0 media files; cleanup was skipped until deletion is confirmed.",
				time.Now().UTC(),
			); err != nil {
				return nil, fmt.Errorf("recording empty-root warning for folder %d: %w", folder.ID, err)
			}
			return result, nil
		}
	}

	// Phase 2: Process files concurrently with a worker pool.
	ctx, stopWrites := s.batchScanWrites(ctx)
	defer stopWrites()
	ctx, flushSeries := s.batchSeriesQueue(ctx, folder, firstScope(reconcileRoots))
	var wg sync.WaitGroup
	var conflicts scanWriteConflicts
	pathCh := make(chan string, s.workerCount())
	var newCount, updatedCount, unchangedCount, noVideoCount, retiredCount, errorCount, processedCount atomic.Int64
	noVideoCount.Add(int64(knownNoVideo))
	retiredCount.Add(int64(retiredNoVideo))
	processedCount.Add(int64(knownNoVideo))
	subtitleCache := newExternalSubtitleDirCache(folder.Type)
	subtitleCache.walk = scanWalkListings(ctx)

	// A full scan can be reconciling even a single root. Record unchanged
	// sightings in batches once the subtree workers finish.
	var pendingMu sync.Mutex
	var pending []string
	workerCtx := context.WithValue(ctx, batchConfirmationKey{}, true)
	process := func(ctx context.Context, path string) {
		action, updateReasons, processErr := s.processFile(ctx, path, folder, existingByPath, existingContentStatuses, rootInference.Assignments[path], groupInference.Assignments[path], subtitleCache, "")
		if processErr != nil {
			conflicts.record(processErr, rootInference.Assignments[path].RootPath, groupInference.Assignments[path])
			slog.ErrorContext(ctx, "scanner: file processing failed", "component", "scanner", "path", path, "error", processErr)
			errorCount.Add(1)
			return
		}
		switch action {
		case actionNew:
			newCount.Add(1)
			slog.DebugContext(ctx, "scanner: new file added", "component", "scanner", "path", path)
		case actionUpdated:
			updatedCount.Add(1)
			slog.DebugContext(ctx, "scanner: file updated", "component", "scanner", "path", path, "reasons", updateReasons)
		case actionConfirm:
			pendingMu.Lock()
			pending = append(pending, path)
			pendingMu.Unlock()
			return
		case actionUnchanged:
			unchangedCount.Add(1)
		case actionNoVideoRetired:
			retiredCount.Add(1)
			noVideoCount.Add(1)
		case actionNoVideo:
			noVideoCount.Add(1)
		}
		processedCount.Add(1)
	}
	for range s.workerCount() {
		wg.Go(func() {
			for path := range pathCh {
				if workerCtx.Err() == nil {
					process(workerCtx, path)
				}
			}
		})
	}

	stopProgress := reportProgressEvery(ctx, scanProgressLogInterval, func() ProgressUpdate {
		processed := int(processedCount.Load())
		total := len(filePaths)
		slog.InfoContext(ctx, "scanner: processing progress", "component", "scanner",
			"folder_id", folder.ID,
			"scope", firstScope(reconcileRoots),
			"processed", processed,
			"total", total,
			"new", newCount.Load(),
			"updated", updatedCount.Load(),
			"unchanged", unchangedCount.Load(),
			"no_video", noVideoCount.Load(),
			"errors", errorCount.Load(),
		)
		return ProgressUpdate{
			Phase:           "processing",
			Message:         "Processing discovered files",
			CurrentScope:    firstScope(reconcileRoots),
			TotalFiles:      total,
			FilesDiscovered: total,
			FilesProcessed:  processed,
			New:             int(newCount.Load()),
			Updated:         int(updatedCount.Load()),
			Unchanged:       int(unchangedCount.Load()),
			Errors:          int(errorCount.Load()),
		}
	})

	for _, p := range primaryPaths {
		pathCh <- p
	}
	close(pathCh)
	wg.Wait()
	// A worker may have seen a file long before the batch is written.
	// Recheck after taking database time so a deletion during either the
	// walk or the write can still be reconciled by a later full scan. A
	// full scan that starts after this check reads a later inventory time
	// and walks the file itself, so without one the rows are only checked.
	var observedAt time.Time
	recheck := false
	if len(pending) > 0 {
		observedAt, err = s.scanInventoryTime(ctx)
		if err != nil {
			stopProgress()
			return nil, err
		}
		recheck = s.fullScanInProgress(ctx, folder.ID)
	}
	for batch := range slices.Chunk(pending, s.fullScanBatchSize()) {
		paths := batch[:0]
		for _, path := range batch {
			if ctx.Err() != nil {
				break
			}
			if !recheck {
				paths = append(paths, path)
				continue
			}
			info, err := fspath.Stat(path)
			if err == nil && info.IsDir() {
				err = errors.New("file became a directory")
			}
			if err != nil {
				slog.ErrorContext(ctx, "scanner: file confirmation failed", "component", "scanner", "path", path, "error", err)
				observeFile(actionConfirm, err)
				errorCount.Add(1)
				continue
			}
			existing := existingByPath[path]
			if info.Size() != existing.FileSize || !sameFileModifiedAt(existing.FileModifiedAt, info.ModTime()) {
				process(ctx, path)
				continue
			}
			paths = append(paths, path)
		}
		if ctx.Err() != nil {
			break
		}
		if s.confirmSightings(ctx, folder.ID, paths, &observedAt, recheck) {
			unchangedCount.Add(int64(len(paths)))
			processedCount.Add(int64(len(paths)))
			for range paths {
				observeFile(actionUnchanged, nil)
			}
			continue
		}
		// A row moved or went missing during the walk, or the batch
		// failed. Retry individually so only an unconfirmed file reindexes.
		for _, path := range paths {
			if ctx.Err() != nil {
				break
			}
			process(ctx, path)
		}
	}
	stopProgress()
	if err := flushSeries(); err != nil {
		return nil, err
	}

	result.New = int(newCount.Load())
	result.Updated = int(updatedCount.Load())
	result.Unchanged = int(unchangedCount.Load())
	result.NoVideo = int(noVideoCount.Load())
	// A retired row left the library like a vanished file's.
	result.Missing = int(retiredCount.Load())
	result.Errors = int(errorCount.Load())
	reportProgress(ctx, ProgressUpdate{
		Phase:           "reconciling",
		Message:         "Reconciling scan state",
		CurrentScope:    firstScope(reconcileRoots),
		TotalFiles:      len(filePaths),
		FilesDiscovered: len(filePaths),
		FilesProcessed:  int(processedCount.Load()),
		New:             result.New,
		Updated:         result.Updated,
		Unchanged:       result.Unchanged,
		Errors:          result.Errors,
	})

	// If the scan was cancelled, return partial results without marking
	// files as missing or deleting records — that would corrupt state.
	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	extraStats := s.processExtraFiles(ctx, folder, extraCandidates, existingByPath, result.Sidecars, nil)
	extraStats.addTo(result)

	if err := s.syncPresentPathState(ctx, folder.ID, reconcileRoots[0]); err != nil {
		return nil, fmt.Errorf("syncing present library state for folder %d: %w", folder.ID, err)
	}

	protectedRoots = append(protectedRoots, conflicts.moveSources...)
	if err := conflicts.exclude(ctx, s.fileRepo, folder.ID, &rootInference, &groupInference); err != nil {
		return nil, err
	}
	if err := s.reconcileScannedRoots(ctx, folder.ID, reconcileRoots[0], rootInference.Snapshots); err != nil {
		return nil, fmt.Errorf("reconciling scanned roots: %w", err)
	}
	pruneScope := ""
	if pruneUnseen && len(conflicts.locations) == 0 {
		pruneScope = reconcileRoots[0]
	}
	if err := s.reconcileScannedGroups(ctx, folder.ID, reconcileRoots[0], pruneScope, groupInference); err != nil {
		return nil, fmt.Errorf("reconciling scanned groups: %w", err)
	}

	// protectedRoots was resolved above, before any reconciliation ran.
	existingPresence := scanPresenceOf(existingFiles)
	s.markMissingExcludingProtected(ctx, folder.ID, existingPresence, seenPaths, protectedRoots, time.Time{}, result)
	// Count a conflicted location from the files left once vanished rows are missing.
	if err := repairConflictedLocations(ctx, s.fileRepo.Pool(), folder.ID, conflicts.locations); err != nil {
		return nil, fmt.Errorf("repairing conflicted locations: %w", err)
	}

	// Reconcile only the content this subtree's files link to, now or before
	// processing. Present-state repair above was scoped the same way.
	removedMemberships, deletedItems, orphanedImageDirs, err := s.reconcileScopedLibraryMemberships(
		ctx, folder.ID, reconcileRoots[0], existingFiles, s.emptyTrashAfterScan, protectedRoots)
	if err != nil {
		return nil, fmt.Errorf("reconciling library membership for folder %d: %w", folder.ID, err)
	}
	result.MembershipsRemoved = removedMemberships
	result.ItemsDeleted = deletedItems
	// Empty trash across the whole folder, not just this subtree: a deleted
	// directory is never scanned again, so its missing rows would otherwise
	// wait for a full library scan. Protected roots are still exempt, and the
	// reconcile above already checked the items of every missing row.
	staleFileIDs := collectStaleRemovedPathFileIDs(existingPresence, seenPaths, reconcileRoots)
	if len(filePaths) == 0 && allowEmptyCleanup {
		staleFileIDs = make([]int, 0, len(existingFiles))
		for _, existing := range existingFiles {
			staleFileIDs = append(staleFileIDs, existing.ID)
		}
	}
	s.finishDepartures(ctx, folder, departureCleanup{ids: staleFileIDs, sweep: s.emptyTrashAfterScan})
	if s.emptyTrashAfterScan {
		trashed, err := s.fileRepo.DeleteMissingByFolder(ctx, folder.ID, s.fileRemovalGrace, protectedRoots)
		if err != nil {
			return nil, fmt.Errorf("emptying trash for folder %d: %w", folder.ID, err)
		}
		if trashed > 0 {
			slog.InfoContext(ctx, "scanner: emptied trash", "component", "scanner", "folder_id", folder.ID, "deleted", trashed)
		}
		result.FilesDeleted += trashed
	}

	deletedFiles, err := s.fileRepo.DeleteByIDs(ctx, staleFileIDs)
	if err != nil {
		return nil, fmt.Errorf("deleting stale files for folder %d: %w", folder.ID, err)
	}
	result.FilesDeleted += deletedFiles

	if s.seriesQueueSyncer != nil {
		if allowEmptyRootGuard {
			if err := s.seriesQueueSyncer.SyncForFolder(ctx, folder.ID); err != nil {
				return nil, fmt.Errorf("syncing series match queue for folder %d: %w", folder.ID, err)
			}
			slog.InfoContext(ctx, "metadata: series root queue sync", "component", "scanner",
				"folder_id", folder.ID,
				"scope", "folder",
			)
		} else if len(reconcileRoots) > 0 {
			for _, scopePath := range reconcileRoots {
				if err := s.seriesQueueSyncer.SyncInScope(ctx, folder.ID, scopePath); err != nil {
					return nil, fmt.Errorf("syncing series match queue for scope %q: %w", scopePath, err)
				}
				slog.InfoContext(ctx, "metadata: series root queue sync", "component", "scanner",
					"folder_id", folder.ID,
					"scope", scopePath,
				)
			}
		}
	}
	if s.movieQueueSyncer != nil {
		if allowEmptyRootGuard {
			if err := s.movieQueueSyncer.SyncForFolder(ctx, folder.ID); err != nil {
				return nil, fmt.Errorf("syncing movie match queue for folder %d: %w", folder.ID, err)
			}
			slog.InfoContext(ctx, "metadata: movie file queue sync", "component", "scanner",
				"folder_id", folder.ID,
				"scope", "folder",
			)
		} else if len(reconcileRoots) > 0 {
			for _, scopePath := range reconcileRoots {
				if err := s.movieQueueSyncer.SyncInScope(ctx, folder.ID, scopePath); err != nil {
					return nil, fmt.Errorf("syncing movie match queue for scope %q: %w", scopePath, err)
				}
				slog.InfoContext(ctx, "metadata: movie file queue sync", "component", "scanner",
					"folder_id", folder.ID,
					"scope", scopePath,
				)
			}
		}
	}

	// Best-effort S3 image cleanup for orphaned items.
	if s.artworkStore != nil && len(orphanedImageDirs) > 0 {
		for _, dir := range orphanedImageDirs {
			_, _ = s.artworkStore.DeletePrefix(ctx, dir)
		}
	}

	return result, nil
}

type scopedScan struct {
	walkRoots      []string
	reconcileRoots []string
	// existingCount is how many files were cataloged under the scope before
	// the walk, and unseenExisting holds the ones the walk did not see: the
	// only rows reconciliation acts on. walkedFiles is how many files the
	// walk found. The walked paths and the scan state of the files that are
	// still there are not kept once the scope's files have been processed.
	existingCount  int
	unseenExisting []scanPresence
	walkedFiles    int
	// rootInference and groupInference hold the scope's snapshots; their
	// per-file Assignments are nil.
	rootInference  rootInferenceResult
	groupInference groupInferenceResult
	result         *ScanResult
	// walkFailures holds the logical paths this scope's walk could not read or
	// resolve. Anything cataloged at or under one of them may exist without
	// having been seen, so those paths are excluded from missing
	// reconciliation — and their presence also suppresses snapshot/group
	// pruning, which would otherwise prune against a partial inventory.
	walkFailures        []string
	failedMoveSources   []string
	movesUnsettled      bool
	conflictedLocations map[string]bool
	deletedContentIDs   []string
}

func (s *Scanner) scanFolderByRoots(
	ctx context.Context,
	folder *models.MediaFolder,
	walkRoots []string,
	reconcileRoots []string,
) (*ScanResult, error) {
	warning, err := s.scanWarningBeforeWalk(ctx, folder.ID, true)
	if err != nil {
		return nil, err
	}
	result := &ScanResult{}
	configuredRoots := cleanScanRoots(reconcileRoots)
	if len(configuredRoots) == 0 {
		configuredRoots = cleanScanRoots(walkRoots)
	}
	roots := compactScanRoots(configuredRoots)
	// With no usable root (every path blank or cleaning to "."), nothing is
	// walked and the empty-root guard below never fires, so the end-of-scan
	// sweep would take every cataloged file as outside the library's roots
	// and delete it. Refuse the scan before any destructive step.
	if len(roots) == 0 {
		return nil, fmt.Errorf("folder %d has no usable library path; refusing a full scan", folder.ID)
	}

	// An unreachable root (dead drive, lost mount) is temporarily offline, not
	// removed from the library: its files are left untouched below — not
	// marked missing, not trashed, not purged — for as long as it stays
	// unreachable. Marking would be enough to hide them, since every catalog
	// read filters on missing_since IS NULL. Probe every CONFIGURED path, not
	// the compacted traversal roots: a nested child mount is dropped by
	// compaction but can die independently of its reachable parent.
	unreachableRoots, suspectRoots, err := s.probeScanRoots(ctx, folder.ID, configuredRoots)
	if err != nil {
		return nil, err
	}
	result.UnreachableRoots = unreachableRoots
	unreachableSet := make(map[string]bool, len(unreachableRoots))
	for _, root := range unreachableRoots {
		unreachableSet[root] = true
	}

	// Whether the operator has armed the one-time cleanup allowance decides
	// how a suspect-empty NESTED child is treated in the walked-parent branch
	// below. That branch runs before the allowance is consumed, and a scope it
	// has already reconciled cannot be revisited — so without checking here,
	// arming the allowance would consume the confirmation while the child's
	// rows stayed protected indefinitely. Read it without consuming; the
	// consume still happens in its existing places.
	cleanupArmed, err := s.emptyCleanupArmed(ctx, folder.ID)
	if err != nil {
		return nil, err
	}

	// Protection discovered after the initial probe must reach every later
	// destructive step, not just the scope that found it. Repeatedly missing
	// one of these propagation edges is what produced several defects in this
	// area, so each source accumulates folder-wide here and every consumer
	// reads the combined set via protectedScanRoots below.
	//
	// Unreachable and suspect are tracked apart because they mean different
	// things to an operator and are reported separately.
	reprobedUnreachable := make([]string, 0)
	reprobedSuspect := make([]string, 0)
	// unreadablePaths are paths some scope's walk could not read. Rows beneath
	// them were never verified this scan, so they must survive the sweep just
	// as an offline root's do.
	unreadablePaths := make([]string, 0)
	var moveSources []string
	movesUnsettled := false
	conflictedLocations := make(map[string]bool)
	var staleSnapshots bool
	var pendingMissing []scanPresence
	// Scoped scans record sightings only while this lock shows a full scan
	// that could miss a restored file. Take it before the inventory time.
	ctx, leftLocations := withLeftLocations(ctx)
	defer s.repairLeftLocations(ctx, leftLocations, folder.ID)
	inventory, err := s.fileRepo.holdFullScanInventory(ctx, folder.ID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := inventory.Release(ctx); err != nil {
			slog.WarnContext(ctx, "scanner: releasing full scan inventory lock failed", "component", "scanner",
				"folder_id", folder.ID, "error", err)
		}
	}()
	inventoryAt, err := s.scanInventoryTime(ctx)
	if err != nil {
		return nil, err
	}

	var pendingScopes []*scopedScan
	var pendingRoots []string
	totalExisting := 0
	seenAnyFiles := false
	allowEmptyCleanup := false

	for _, root := range roots {
		reportProgress(ctx, ProgressUpdate{
			Phase:        "walking",
			Message:      "Scanning library root",
			CurrentScope: root,
		})
		scopeWalkRoots := []string{root}
		if unreachableSet[root] {
			// Keep the catalog inventory for reporting even when the root
			// cannot be walked.
			scopeWalkRoots = nil
		}
		scope, err := s.scanScope(ctx, folder, scopeWalkRoots, []string{root})
		if err != nil {
			return nil, err
		}
		totalExisting += scope.existingCount
		staleSnapshots = staleSnapshots || len(scope.conflictedLocations) > 0
		maps.Copy(conflictedLocations, scope.conflictedLocations)
		mergeScanResult(result, scope.result)

		if ctx.Err() != nil {
			return result, ctx.Err()
		}

		for _, unreadable := range scope.walkFailures {
			unreadablePaths = appendUniquePath(unreadablePaths, unreadable)
		}
		if scope.walkedFiles > 0 {
			seenAnyFiles = true
			beforeErrors := scope.result.Errors
			// Pass both protected sets even though this scope walked files: a
			// nested child mount compacted into this root can be dead, or can
			// be a suspect-empty mountpoint, and either way its rows fall
			// inside this scope's existing files. Without them the child's
			// catalog gets marked missing on the parent's success.
			//
			// Suspect-empty children are protected unless the operator has
			// explicitly confirmed cleanup — that confirmation is the
			// deliberate way to retire an emptied root, and honouring it here
			// is what stops the allowance being consumed to no effect.
			// Unreachable roots are protected either way: an outage is never
			// a confirmation to erase a root's catalog.
			scopeProtected := append([]string(nil), unreachableRoots...)
			// A move can cross roots. Protect its old path in later scopes
			// and in the final trash sweep without reporting a walk failure.
			moveSources = append(moveSources, scope.failedMoveSources...)
			movesUnsettled = movesUnsettled || scope.movesUnsettled
			scopeProtected = append(scopeProtected, moveSources...)
			if !cleanupArmed {
				scopeProtected = append(scopeProtected, suspectRoots...)
			}
			freshUnreachable, freshSuspect, err := s.reprobeScopeRoots(ctx, folder.ID, configuredRoots, scope, cleanupArmed)
			if err != nil {
				return nil, err
			}
			scopeProtected = append(scopeProtected, freshUnreachable...)
			scopeProtected = append(scopeProtected, freshSuspect...)
			// A root discovered offline here must stay protected for the rest
			// of the scan, not just for this scope: the folder-wide membership
			// reconcile and trash sweep below run off these sets too. Without
			// that, rows under a child that dropped mid-scan and are already
			// past the removal grace get hard-deleted by the very scan that
			// noticed the outage.
			for _, protectedRoot := range freshUnreachable {
				reprobedUnreachable = appendUniquePath(reprobedUnreachable, protectedRoot)
			}
			for _, protectedRoot := range freshSuspect {
				reprobedSuspect = appendUniquePath(reprobedSuspect, protectedRoot)
			}
			if slices.Contains(freshUnreachable, root) {
				// Skip reconciliation, but keep retirements already committed
				// during file processing in the scan totals.
				scope.result.MissingSkippedProtected = len(scope.unseenExisting)
			} else {
				if err := s.applyScopedScan(ctx, folder, scope, false, scopeProtected, inventoryAt); err != nil {
					return nil, err
				}
				// A later root can contain the destination of a move from
				// this one. Defer only rows not already counted as protected.
				pendingMissing = append(pendingMissing, scope.unseenExisting...)
			}
			mergeCleanupResult(result, scope.result, beforeErrors)
			continue
		}

		pendingScopes = append(pendingScopes, scope)
		pendingRoots = append(pendingRoots, root)
	}

	// Recheck every configured path in a pending scope, even if it has no
	// catalog rows yet. A child can be reachable through a parent that
	// cannot be listed, so use each path's own initial probe.
	var recheck []string
	for _, root := range configuredRoots {
		if !unreachableSet[root] && pathWithinAnyRoot(root, pendingRoots) {
			recheck = append(recheck, root)
		}
	}
	dropped, suspect, err := s.probeScanRoots(ctx, folder.ID, recheck)
	if err != nil {
		return nil, err
	}
	reprobedUnreachable = append(reprobedUnreachable, dropped...)
	for _, root := range suspect {
		suspectRoots = appendUniquePath(suspectRoots, root)
	}

	// A root that dropped mid-scan is as much an outage as one that failed the
	// initial probe; report it so the folder warning and scan result do not
	// present a partial scan as clean. Each keeps its own classification —
	// reporting a suspect-empty child as unreachable would hand an operator
	// contradictory failure information.
	for _, protectedRoot := range reprobedUnreachable {
		unreachableRoots = appendUniquePath(unreachableRoots, protectedRoot)
		suspectRoots = removePath(suspectRoots, protectedRoot)
	}
	result.UnreachableRoots = unreachableRoots
	allRootsUnreachable := len(unreachableRoots) > 0 && len(unreachableRoots) == len(configuredRoots)
	if !seenAnyFiles && totalExisting > 0 && !allRootsUnreachable {
		var err error
		allowEmptyCleanup, err = s.folderRepo.ConsumeEmptyCleanupAllowance(ctx, folder.ID)
		if err != nil {
			return nil, fmt.Errorf("checking empty cleanup confirmation for folder %d: %w", folder.ID, err)
		}
		if !allowEmptyCleanup {
			result.EmptyRootGuarded = true
			result.ProtectedPaths = slices.Concat(unreachableRoots, suspectRoots, unreadablePaths)
			if err := s.folderRepo.SetScanWarning(ctx, folder.ID,
				"empty_root",
				"Scan found 0 media files; cleanup was skipped until deletion is confirmed.",
				time.Now().UTC(),
			); err != nil {
				return nil, fmt.Errorf("recording empty-root warning for folder %d: %w", folder.ID, err)
			}
			if err := s.setPartialWalkWarning(ctx, folder.ID, len(unreadablePaths), true); err != nil {
				return nil, err
			}
			return result, nil
		}
	}

	finishWithDeadRoots := func() (*ScanResult, error) {
		if err := s.folderRepo.SetScanWarning(ctx, folder.ID,
			"dead_root",
			deadRootWarningMessage(len(configuredRoots), unreachableRoots, suspectRoots),
			time.Now().UTC(),
		); err != nil {
			return nil, fmt.Errorf("recording dead-root warning for folder %d: %w", folder.ID, err)
		}
		if err := s.setPartialWalkWarning(ctx, folder.ID, len(unreadablePaths), true); err != nil {
			return nil, err
		}
		return result, nil
	}

	// During a total outage even rows outside the configured roots may belong
	// to a library being moved. Defer cleanup until a root is reachable.
	if allRootsUnreachable {
		result.ProtectedPaths = slices.Concat(unreachableRoots, unreadablePaths)
		// Count only files the walk did not see, as missing-file
		// reconciliation would have done.
		for _, pending := range pendingScopes {
			result.MissingSkippedProtected += len(pending.unseenExisting)
		}
		logProtectedMissingSkips(ctx, folder.ID, result.MissingSkippedProtected, unreachableRoots)
		return finishWithDeadRoots()
	}

	// A reachable root that is a LITERALLY empty directory while rows remain
	// cataloged under it carries the lost-mount signature: the mountpoint
	// survived, its contents vanished with the mount (NFS/SMB drop, dead
	// bind-mount source), and the reachability probe cannot tell it from an
	// intentionally emptied root. Treat such roots as suspect: their rows are
	// only marked missing, and the sweep/purge below exempts them until the
	// operator confirms cleanup or the files return. A root that still has
	// entries but no media files walked its files genuinely deleted and keeps
	// the historical purge path. When the whole folder walked empty the
	// allowance was already consumed above; the mixed case (other roots
	// healthy) consumes it here so a confirmed single-root cleanout still
	// completes.
	if seenAnyFiles && len(suspectRoots) > 0 {
		var err error
		allowEmptyCleanup, err = s.folderRepo.ConsumeEmptyCleanupAllowance(ctx, folder.ID)
		if err != nil {
			return nil, fmt.Errorf("checking empty cleanup confirmation for folder %d: %w", folder.ID, err)
		}
	}
	if allowEmptyCleanup {
		suspectRoots = nil
	}
	if !allowEmptyCleanup {
		for _, protectedRoot := range reprobedSuspect {
			suspectRoots = appendUniquePath(suspectRoots, protectedRoot)
		}
	}
	result.SuspectEmptyRoots = suspectRoots

	// The single protected set every later destructive step reads: offline
	// roots, suspect-empty roots, and paths no walk could read. Anything that
	// discovers protection must land here, or the trash sweep will delete rows
	// this scan never verified.
	unverifiedPaths := append(append([]string(nil), unreachableRoots...), suspectRoots...)
	for _, unreadable := range unreadablePaths {
		unverifiedPaths = appendUniquePath(unverifiedPaths, unreadable)
	}
	result.ProtectedPaths = unverifiedPaths
	protectedScanRoots := append(append([]string(nil), unreachableRoots...), suspectRoots...)
	if movesUnsettled {
		// A file whose source lookup failed may resume any held move.
		// Spare them all, as for a move that failed after finding its source.
		held, err := s.fileRepo.heldMoveSources(ctx, folder.ID)
		if err != nil {
			return nil, err
		}
		moveSources = append(moveSources, held...)
	}
	protectedScanRoots = append(protectedScanRoots, moveSources...)
	for _, unreadable := range unreadablePaths {
		protectedScanRoots = appendUniquePath(protectedScanRoots, unreadable)
	}
	// Without the lock for the whole walk, a scoped scan may have skipped
	// the sighting of a file restored meanwhile. Leave cleanup to the next scan.
	if err := s.checkFullScanInventory(ctx, inventory); err != nil {
		return result, err
	}
	var deletedContentIDs []string
	for _, pending := range pendingScopes {
		beforeErrors := pending.result.Errors
		// forceDeleteAll only ever fires for confirmed cleanup, and even then
		// rows under a probe-dead root must survive: an outage is not a
		// confirmation to erase that root's catalog.
		if err := s.applyScopedScan(ctx, folder, pending, allowEmptyCleanup, protectedScanRoots, inventoryAt); err != nil {
			return nil, err
		}
		deletedContentIDs = append(deletedContentIDs, pending.deletedContentIDs...)
		mergeCleanupResult(result, pending.result, beforeErrors)
	}

	if ctx.Err() != nil {
		return result, ctx.Err()
	}

	reportProgress(ctx, ProgressUpdate{
		Phase:        "reconciling",
		Message:      "Reconciling library state",
		CurrentScope: "folder",
	})
	s.markMissingExcludingProtected(ctx, folder.ID, pendingMissing, nil, protectedScanRoots, inventoryAt, result)
	// Every missing pass has run, including the one deferred across roots.
	if err := repairConflictedLocations(ctx, s.fileRepo.Pool(), folder.ID, conflictedLocations); err != nil {
		return nil, fmt.Errorf("repairing conflicted locations for folder %d: %w", folder.ID, err)
	}
	if err := s.syncPresentLibraryState(ctx, folder.ID); err != nil {
		return nil, fmt.Errorf("syncing present library state for folder %d: %w", folder.ID, err)
	}

	// Reuse the same protected set the scoped cleanup used, so membership
	// removal and the trash sweep below honour roots the mid-loop re-probe
	// found offline. Rebuilding from only the initial probe here would let a
	// child that dropped during this scan have its already-missing rows hard
	// deleted once they pass the removal grace — by the very scan that
	// noticed the outage.
	protectedRoots := protectedScanRoots
	// A missing mark is undone by the next sighting. The deletes below are
	// not, so the lock must still have covered the whole missing pass.
	if err := s.checkFullScanInventory(ctx, inventory); err != nil {
		return result, err
	}
	removedMemberships, deletedItems, orphanedImageDirs, err := s.reconcileLibraryMemberships(ctx, folder.ID, false, protectedRoots, s.libraryRepo.WithScanInventory(inventoryAt, deletedContentIDs))
	if err != nil {
		return nil, fmt.Errorf("reconciling library membership for folder %d: %w", folder.ID, err)
	}
	result.MembershipsRemoved = removedMemberships
	result.ItemsDeleted = deletedItems
	staleOutsideRoots, err := s.fileRepo.ListIDsOutsideRoots(ctx, folder.ID, roots)
	if err != nil {
		return nil, fmt.Errorf("listing stale files outside configured roots for folder %d: %w", folder.ID, err)
	}
	// Only a sweep without protected roots can delete a held source, and
	// only one whose hold predates the inventory.
	heldBefore := inventoryAt
	if len(protectedRoots) != 0 {
		heldBefore = time.Time{}
	}
	s.finishDepartures(ctx, folder, departureCleanup{ids: staleOutsideRoots, sweep: s.emptyTrashAfterScan, heldBefore: heldBefore})
	if s.emptyTrashAfterScan {
		trashed, err := s.fileRepo.deleteMissingByFolder(ctx, folder.ID, s.fileRemovalGrace, protectedRoots, inventoryAt)
		if err != nil {
			return nil, fmt.Errorf("emptying trash for folder %d: %w", folder.ID, err)
		}
		if trashed > 0 {
			slog.InfoContext(ctx, "scanner: emptied trash", "component", "scanner", "folder_id", folder.ID, "deleted", trashed)
		}
		result.FilesDeleted += trashed
	}

	deletedOutsideRoots, err := s.fileRepo.DeleteByIDs(ctx, staleOutsideRoots)
	if err != nil {
		return nil, fmt.Errorf("deleting stale files outside configured roots for folder %d: %w", folder.ID, err)
	}
	result.FilesDeleted += deletedOutsideRoots

	if !staleSnapshots && len(protectedScanRoots) == 0 && s.rootSnapshotRepo != nil {
		allSeenRoots := make([]string, 0, len(result.RootObservations))
		for _, obs := range result.RootObservations {
			allSeenRoots = append(allSeenRoots, obs.RootPath)
		}
		if err := s.rootSnapshotRepo.DeleteMissingByFolder(ctx, folder.ID, allSeenRoots); err != nil {
			return nil, fmt.Errorf("deleting missing scanned roots for folder %d: %w", folder.ID, err)
		}
	}

	// Configured roots include offline and protected paths. Only snapshots
	// outside that full set belong to paths removed from the library. Each sweep
	// also checks that the library paths are still the ones this scan loaded.
	if s.groupSnapshotRepo != nil {
		if err := s.groupSnapshotRepo.DeleteOutsideRoots(ctx, folder.ID, roots, folder.Paths); err != nil {
			return nil, fmt.Errorf("pruning scanned groups outside configured roots for folder %d: %w", folder.ID, err)
		}
	}
	if s.locationRepo != nil {
		if err := s.locationRepo.DeleteOutsideRoots(ctx, folder.ID, roots, folder.Paths); err != nil {
			return nil, fmt.Errorf("pruning observed locations outside configured roots for folder %d: %w", folder.ID, err)
		}
	}
	if s.groupLocationRepo != nil {
		if err := s.groupLocationRepo.DeleteOutsideRoots(ctx, folder.ID, roots, folder.Paths); err != nil {
			return nil, fmt.Errorf("pruning group locations outside configured roots for folder %d: %w", folder.ID, err)
		}
	}

	if s.seriesQueueSyncer != nil {
		reportProgress(ctx, ProgressUpdate{
			Phase:        "queue_sync",
			Message:      "Syncing series match queue",
			CurrentScope: "folder",
		})
		if err := s.seriesQueueSyncer.SyncForFolder(ctx, folder.ID); err != nil {
			return nil, fmt.Errorf("syncing series match queue for folder %d: %w", folder.ID, err)
		}
		slog.InfoContext(ctx, "metadata: series root queue sync", "component", "scanner",
			"folder_id", folder.ID,
			"scope", "folder",
		)
	}
	if s.movieQueueSyncer != nil {
		reportProgress(ctx, ProgressUpdate{
			Phase:        "queue_sync",
			Message:      "Syncing movie match queue",
			CurrentScope: "folder",
		})
		if err := s.movieQueueSyncer.SyncForFolder(ctx, folder.ID); err != nil {
			return nil, fmt.Errorf("syncing movie match queue for folder %d: %w", folder.ID, err)
		}
		slog.InfoContext(ctx, "metadata: movie file queue sync", "component", "scanner",
			"folder_id", folder.ID,
			"scope", "folder",
		)
	}

	if s.artworkStore != nil && len(orphanedImageDirs) > 0 {
		for _, dir := range orphanedImageDirs {
			_, _ = s.artworkStore.DeletePrefix(ctx, dir)
		}
	}

	switch {
	case len(unreachableRoots) > 0 || len(suspectRoots) > 0:
		return finishWithDeadRoots()
	case len(unreadablePaths) > 0:
		if err := s.setPartialWalkWarning(ctx, folder.ID, len(unreadablePaths), false); err != nil {
			return nil, err
		}
	case seenAnyFiles || allowEmptyCleanup:
		if err := s.folderRepo.UpdateScanWarningIfUnchanged(ctx, folder.ID, warning, catalog.ScanWarning{}); err != nil {
			return nil, fmt.Errorf("clearing scan warning for folder %d: %w", folder.ID, err)
		}
	default:
		if err := s.clearPartialWalkWarning(ctx, folder.ID, warning); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// probeScanRoots checks reachability and emptiness in one bounded batch.
// Only a reachable, empty directory with cataloged files suggests a lost mount.
func (s *Scanner) probeScanRoots(ctx context.Context, folderID int, configuredRoots []string) ([]string, []string, error) {
	configuredProbes := rootcheck.ProbeManyWithTimeout(ctx, configuredRoots, rootcheck.DefaultProbeTimeout)
	unreachableRoots := make([]string, 0)
	emptyRoots := make([]string, 0)
	for i, root := range configuredRoots {
		probe := configuredProbes[i]
		if !probe.Reachable {
			logUnreachableRoot(ctx, folderID, root, probe)
			unreachableRoots = append(unreachableRoots, root)
			continue
		}
		if probe.Empty {
			emptyRoots = append(emptyRoots, root)
		}
	}
	// Ask only whether the catalog holds anything under each empty root.
	// Loading the rows to count them decoded every file row of a dropped
	// mount in full, with its track, chapter and marker JSON, on every scan
	// for as long as the drive stayed missing.
	suspectRoots, err := s.fileRepo.ListRootsWithCatalogedFiles(ctx, folderID, emptyRoots)
	if err != nil {
		return nil, nil, fmt.Errorf("listing files under empty roots: %w", err)
	}
	if suspectRoots == nil {
		suspectRoots = make([]string, 0)
	}
	return unreachableRoots, suspectRoots, nil
}

// probeUnreachableRoots returns the subset of roots that are currently
// unreachable (missing, not a directory, unlistable, or hung past the probe
// timeout), in input order. The timeout matters because probes run on scan
// hot paths (including per-file autoscan events): a wedged mount must degrade
// into the protected "unreachable" path instead of stalling the scanner.
func probeUnreachableRoots(ctx context.Context, folderID int, roots []string) []string {
	var unreachable []string
	probes := rootcheck.ProbeManyWithTimeout(ctx, roots, rootcheck.DefaultProbeTimeout)
	for i, root := range roots {
		if probe := probes[i]; !probe.Reachable {
			logUnreachableRoot(ctx, folderID, root, probe)
			unreachable = append(unreachable, root)
		}
	}
	return unreachable
}

func logUnreachableRoot(ctx context.Context, folderID int, root string, probe rootcheck.Result) {
	slog.WarnContext(ctx, "scanner: library root unreachable", "component", "scanner",
		"folder_id", folderID,
		"root", root,
		"error_code", probe.ErrorCode,
		"error", probe.ErrorMessage,
	)
}

func appendUniquePath(paths []string, path string) []string {
	for _, existing := range paths {
		if existing == path {
			return paths
		}
	}
	return append(paths, path)
}

func removePath(paths []string, path string) []string {
	for i, existing := range paths {
		if existing == path {
			return append(paths[:i], paths[i+1:]...)
		}
	}
	return paths
}

// suspectEmptyRoots returns configured roots that probe as reachable but
// LITERALLY empty directories while the database still holds rows (all
// missing-marked) under them. That is the signature of a mount that dropped
// out leaving its bare mountpoint directory behind (NFS/SMB drop, dead
// bind-mount source) — a reachability probe cannot tell it apart from an
// intentionally emptied root, so destructive cleanup under these roots is
// deferred until the operator confirms or the files return. A root that
// still has directory entries keeps the historical purge path.
func (s *Scanner) suspectEmptyRoots(ctx context.Context, folderID int, configuredRoots, unreachableRoots []string) ([]string, error) {
	if s == nil || s.fileRepo == nil {
		return nil, nil
	}
	unreachableSet := make(map[string]bool, len(unreachableRoots))
	for _, root := range unreachableRoots {
		unreachableSet[root] = true
	}
	emptyRoots := make([]string, 0, len(configuredRoots))
	probes := rootcheck.ProbeManyWithTimeout(ctx, configuredRoots, rootcheck.DefaultProbeTimeout)
	for i, root := range configuredRoots {
		if unreachableSet[root] {
			continue
		}
		if probe := probes[i]; probe.Reachable && probe.Empty {
			emptyRoots = append(emptyRoots, root)
		}
	}
	if len(emptyRoots) == 0 {
		return nil, nil
	}
	// Any cataloged row under an empty-but-reachable root makes it suspect,
	// not just a root whose rows are already all missing. Requiring the
	// latter made this protection reactive: on the first scan after a mount
	// dropped, the rows are still live, the root is not classified suspect,
	// and the scan marks everything missing — the exact outage this guards
	// against, recognised only in time to protect the wreckage.
	suspect, err := s.fileRepo.ListRootsWithCatalogedFiles(ctx, folderID, emptyRoots)
	if err != nil {
		return nil, fmt.Errorf("listing suspect-empty roots for folder %d: %w", folderID, err)
	}
	if len(suspect) > 0 {
		slog.WarnContext(ctx, "scanner: empty roots still hold cataloged files; protecting them from cleanup", "component", "scanner",
			"folder_id", folderID,
			"roots", suspect,
		)
	}
	return suspect, nil
}

// protectedConfiguredRoots probes the folder's configured root paths
// (uncompacted, so a nested child mount is probed independently of its
// reachable parent) and returns every root that must be exempted from
// destructive cleanup right now: probe-unreachable roots plus suspect-empty
// ones. Callers must pass a folder whose Paths is the full configured list.
func (s *Scanner) protectedConfiguredRoots(ctx context.Context, folder *models.MediaFolder) ([]string, error) {
	configuredRoots := cleanScanRoots(folder.Paths)
	unreachableRoots := probeUnreachableRoots(ctx, folder.ID, configuredRoots)
	suspectRoots, err := s.suspectEmptyRoots(ctx, folder.ID, configuredRoots, unreachableRoots)
	if err != nil {
		return nil, err
	}
	return append(unreachableRoots, suspectRoots...), nil
}

// configuredFolderPaths returns the folder's full configured root list for
// dead-root protection. Scoped scans (ScanSubtree, ScanFile) pass a folder
// clone whose Paths holds only the scanned subtree, but the cleanup they
// trigger is folder-wide, so protection must consider every configured root:
// reload them instead of trusting the possibly-scoped clone.
func (s *Scanner) configuredFolderPaths(ctx context.Context, folder *models.MediaFolder) ([]string, error) {
	if s.folderRepo == nil {
		return folder.Paths, nil
	}
	full, err := s.folderRepo.GetByID(ctx, folder.ID)
	if err != nil {
		return nil, fmt.Errorf("loading configured paths for folder %d: %w", folder.ID, err)
	}
	if full == nil || len(full.Paths) == 0 {
		// No persisted paths (fresh row, tests): the caller's view is all
		// there is to probe.
		return folder.Paths, nil
	}
	return full.Paths, nil
}

func deadRootWarningMessage(totalRoots int, unreachableRoots, suspectRoots []string) string {
	parts := make([]string, 0, 2)
	if len(unreachableRoots) > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d roots unreachable: %s",
			len(unreachableRoots), totalRoots, strings.Join(unreachableRoots, ", ")))
	}
	if len(suspectRoots) > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d roots returned no files while the library still has cataloged files (lost mount?): %s",
			len(suspectRoots), totalRoots, strings.Join(suspectRoots, ", ")))
	}
	return strings.Join(parts, "; ")
}

func (s *Scanner) scanScope(
	ctx context.Context,
	folder *models.MediaFolder,
	walkRoots []string,
	reconcileRoots []string,
) (*scopedScan, error) {
	result := &ScanResult{}
	// List what is cataloged under the scope before walking it, so a file
	// another scan adds meanwhile is never taken for one the walk missed.
	existing, err := s.fileRepo.ListScanPresenceByFolderAndPathPrefix(ctx, folder.ID, reconcileRoots[0])
	if err != nil {
		return nil, fmt.Errorf("getting existing files for folder %d path %q: %w", folder.ID, reconcileRoots[0], err)
	}

	filePaths, walkFailures, walk, walkErr := collectLogicalFilePathsWithReport(ctx, walkRoots, folder.Type, folder.Paths)
	if walkErr != nil {
		return nil, fmt.Errorf("walking media roots for %q: %w", reconcileRoots[0], walkErr)
	}
	walk.into(result)
	slog.InfoContext(ctx, "scanner: discovered files", "component", "scanner",
		"folder_id", folder.ID,
		"scope", firstScope(reconcileRoots),
		"files", len(filePaths),
		"unsupported_files", len(walk.unsupported),
	)
	if len(walkFailures) > 0 {
		logIncompleteWalk(ctx, folder.ID, reconcileRoots, walkFailures)
	}

	// Extras count as seen (so reconciliation keeps their rows) but are
	// partitioned out of identity inference and match processing.
	unseenExisting := unseenScanPresence(existing, filePaths)
	existingCount := len(existing)
	primaryPaths, extraCandidates := partitionExtraPaths(filePaths, folder.Type, folder.Paths, walkRoots)
	run, err := s.newScopeRun(ctx, folder, reconcileRoots, len(filePaths))
	if err != nil {
		return nil, err
	}
	reportProgress(ctx, run.progress("processing", "Processing discovered files"))

	if err := s.processPrimaryPaths(ctx, run, primaryPaths); err != nil {
		return nil, err
	}
	rootInference, groupInference := run.inference()
	if err := run.conflicts.exclude(ctx, s.fileRepo, folder.ID, &rootInference, &groupInference); err != nil {
		return nil, err
	}
	result.RootObservations = append(result.RootObservations, rootInference.Observations...)

	result.New = int(run.newCount.Load())
	result.Updated = int(run.updatedCount.Load())
	result.Unchanged = int(run.unchangedCount.Load())
	result.NoVideo = int(run.noVideoCount.Load())
	// A retired row left the library like a vanished file's.
	result.Missing = int(run.retiredCount.Load())
	result.Errors = int(run.errorCount.Load())
	reportProgress(ctx, run.progress("reconciling", "Reconciling scan state"))

	if err := s.processScopeExtras(ctx, folder, extraCandidates, result, nil); err != nil {
		return nil, err
	}

	return &scopedScan{
		walkRoots:           append([]string(nil), walkRoots...),
		reconcileRoots:      append([]string(nil), reconcileRoots...),
		existingCount:       existingCount,
		unseenExisting:      unseenExisting,
		walkedFiles:         run.totalFiles,
		rootInference:       rootInference,
		groupInference:      groupInference,
		result:              result,
		walkFailures:        walkFailures,
		failedMoveSources:   run.conflicts.moveSources,
		movesUnsettled:      run.conflicts.movesUnsettled,
		conflictedLocations: run.conflicts.locations,
	}, nil
}

// applyScopedScan reconciles one root's scope. forceDeleteAll (confirmed
// empty cleanup) hard-deletes the scope's rows instead of marking them
// missing — except rows under protectedRoots (probe-dead roots, including a
// nested dead child inside this scope's root): an outage is never a
// confirmation to erase that root's catalog.
func (s *Scanner) applyScopedScan(
	ctx context.Context,
	folder *models.MediaFolder,
	scope *scopedScan,
	forceDeleteAll bool,
	protectedRoots []string,
	inventoryAt time.Time,
) error {
	if scope == nil || scope.result == nil {
		return nil
	}

	// Snapshot and group reconciliation prune whatever this walk did not see.
	// That is only sound against a complete inventory: after a partial walk it
	// would delete root snapshots, observed locations and group locations for
	// the portion that could not be read, corrupting later metadata matching
	// even though the media_files rows themselves stay protected below.
	// Upserting what we did see is always safe; pruning is what must wait for
	// a scan that read the whole tree.
	// Pruning deletes whatever this walk did not observe, so it is only sound
	// when the walk actually observed the scope. Three cases must suppress it:
	// an incomplete walk (some of the tree was unreadable), a scope that was
	// never walked at all (an unreachable root gets nil walkRoots), and a
	// scope containing a protected path (a suspect-empty child compacted into
	// a populated parent). In each case the observed set is a lower bound, and
	// pruning against it deletes snapshots, observed locations and group
	// locations for media that is still there — corrupting later matching even
	// though the media_files rows themselves are protected.
	//
	// Keeping stale metadata is harmless by comparison: the next complete scan
	// prunes it.
	pruneUnseen := len(scope.conflictedLocations) == 0 && len(scope.walkFailures) == 0 &&
		len(scope.walkRoots) > 0 &&
		!anyPathWithinRoots(protectedRoots, scope.reconcileRoots)
	if err := s.reconcileScannedRoots(ctx, folder.ID, "", scope.rootInference.Snapshots); err != nil {
		return fmt.Errorf("reconciling scanned roots for scope %q: %w", scope.reconcileRoots[0], err)
	}
	pruneScope := ""
	if pruneUnseen {
		pruneScope = scope.reconcileRoots[0]
	}
	if err := s.reconcileScannedGroups(ctx, folder.ID, "", pruneScope, scope.groupInference); err != nil {
		return fmt.Errorf("reconciling scanned groups for scope %q: %w", scope.reconcileRoots[0], err)
	}

	// Populated roots reconcile missing paths together after the walk.
	// Empty roots already run then, with the confirmed cleanup policy.
	if scope.walkedFiles > 0 {
		return nil
	}

	// Wherever this scope's walk could not read, its picture of the disk is a
	// lower bound. Protect exactly those paths from missing-marking rather
	// than the whole scope, so one unreadable entry cannot permanently exempt
	// a healthy root.
	if len(scope.walkFailures) > 0 {
		protectedRoots = append(append([]string(nil), protectedRoots...), scope.walkFailures...)
	}
	if !forceDeleteAll {
		s.markMissingExcludingProtected(ctx, folder.ID, scope.unseenExisting, nil, protectedRoots, inventoryAt, scope.result)
		return nil
	}

	// Delete directly: marking missing first would advance updated_at past
	// the inventory cutoff, just like a concurrent scan restoring the file.
	ids := make([]int, 0, len(scope.unseenExisting))
	for _, existing := range scope.unseenExisting {
		if pathWithinAnyRoot(existing.FilePath, protectedRoots) {
			scope.result.MissingSkippedProtected++
			continue
		}
		ids = append(ids, existing.ID)
	}
	logProtectedMissingSkips(ctx, folder.ID, scope.result.MissingSkippedProtected, protectedRoots)
	s.finishDepartures(ctx, folder, departureCleanup{ids: ids, idsBefore: inventoryAt, idsSpareHeld: len(protectedRoots) != 0})
	deleted, missing, contentIDs, err := s.fileRepo.deleteEmptyRootFiles(ctx, ids, inventoryAt, len(protectedRoots) != 0)
	if err != nil {
		return fmt.Errorf("deleting stale files for scope %q: %w", scope.reconcileRoots[0], err)
	}
	scope.deletedContentIDs = contentIDs
	scope.result.FilesDeleted += deleted
	scope.result.Missing += missing

	return nil
}

func mergeScanResult(dst *ScanResult, src *ScanResult) {
	if dst == nil || src == nil {
		return
	}
	dst.deferredExtras = append(dst.deferredExtras, src.deferredExtras...)
	dst.New += src.New
	dst.Updated += src.Updated
	dst.Unchanged += src.Unchanged
	dst.NoVideo += src.NoVideo
	dst.Errors += src.Errors
	dst.MissingSkippedProtected += src.MissingSkippedProtected
	dst.RootObservations = append(dst.RootObservations, src.RootObservations...)
	dst.UnsupportedFiles = append(dst.UnsupportedFiles, src.UnsupportedFiles...)
	dst.IgnoredRoots = append(dst.IgnoredRoots, src.IgnoredRoots...)
	dst.UnreadableEntries = append(dst.UnreadableEntries, src.UnreadableEntries...)
	dst.EmptyRootGuarded = dst.EmptyRootGuarded || src.EmptyRootGuarded
	if src.Sidecars != nil {
		if dst.Sidecars == nil {
			dst.Sidecars = make(SidecarListing, len(src.Sidecars))
		}
		dst.Sidecars.merge(src.Sidecars)
	}
	if src.TrickplaySidecars != nil {
		if dst.TrickplaySidecars == nil {
			dst.TrickplaySidecars = make(TrickplaySidecarListing, len(src.TrickplaySidecars))
		}
		maps.Copy(dst.TrickplaySidecars, src.TrickplaySidecars)
	}
}

// markMissingExcludingProtected marks every cataloged file the walk did not
// see as missing, except those under a protected root.
//
// Protection is the whole point: catalog reads filter on
// missing_since IS NULL, so marking a file is user-visible deletion. A root
// that is unreachable, is a suspect-empty mountpoint, or whose walk came back
// incomplete tells us nothing about whether its files exist, and hiding them
// on that basis turns a storage blip into a library outage.
//
// Shared by the folder scan and the scoped scan so the two cannot drift.
func (s *Scanner) markMissingExcludingProtected(
	ctx context.Context,
	folderID int,
	existingFiles []scanPresence,
	seenPaths map[string]bool,
	protectedRoots []string,
	inventoryAt time.Time,
	result *ScanResult,
) {
	now := time.Now().UTC()
	for _, existing := range existingFiles {
		if seenPaths[existing.FilePath] {
			continue
		}
		if pathWithinAnyRoot(existing.FilePath, protectedRoots) {
			result.MissingSkippedProtected++
			continue
		}
		// A file already marked by an earlier scan is waiting out the removal
		// grace period; it is not news to this scan, so it is not counted.
		if existing.MissingSince != nil {
			continue
		}
		var err error
		if inventoryAt.IsZero() {
			err = s.fileRepo.markMissing(ctx, existing.ID, existing.FilePath, now, true)
		} else {
			// A scoped scan can restore the same path while other roots walk.
			err = s.fileRepo.markMissingWrittenBefore(ctx, existing.ID, existing.FilePath, now, inventoryAt, len(protectedRoots) != 0)
		}
		if err != nil {
			if errors.Is(err, ErrFileNotFound) {
				// The row was moved, protected or deleted after the walk.
				continue
			}
			slog.ErrorContext(ctx, "scanner: failed to mark file missing", "component", "scanner",
				"path", existing.FilePath,
				"error", err,
			)
			result.Errors++
			continue
		}
		result.Missing++
	}
	logProtectedMissingSkips(ctx, folderID, result.MissingSkippedProtected, protectedRoots)
}

// reprobeScopeRoots checks the configured children folded into a populated
// root. A failed walk or file read can mean the root itself disappeared
// after listing, even if the scanner already read some of its files.
func (s *Scanner) reprobeScopeRoots(
	ctx context.Context,
	folderID int,
	configuredRoots []string,
	scope *scopedScan,
	cleanupArmed bool,
) (unreachable []string, suspect []string, err error) {
	parent := firstScope(scope.reconcileRoots)
	complete := scope.result.Errors == 0 && len(scope.walkFailures) == 0
	var recheck []string
	for _, root := range configuredRoots {
		if root == parent && complete {
			continue
		}
		if pathWithinAnyRoot(root, scope.reconcileRoots) {
			recheck = append(recheck, root)
		}
	}
	if cleanupArmed {
		return probeUnreachableRoots(ctx, folderID, recheck), nil, nil
	}
	return s.probeScanRoots(ctx, folderID, recheck)
}

// emptyCleanupArmed reports whether the operator has armed the folder's
// one-time empty-root cleanup allowance, WITHOUT consuming it.
//
// Consumption stays where it was, gated on what the scan actually found. This
// is only a read, so a scan that never reaches a consume path leaves the
// allowance armed for the next one.
func (s *Scanner) emptyCleanupArmed(ctx context.Context, folderID int) (bool, error) {
	if s == nil || s.folderRepo == nil || folderID <= 0 {
		return false, nil
	}
	folder, err := s.folderRepo.GetByID(ctx, folderID)
	if err != nil {
		return false, fmt.Errorf("reading cleanup allowance for folder %d: %w", folderID, err)
	}
	if folder == nil {
		return false, nil
	}
	return folder.AllowEmptyCleanupOnce, nil
}

// anyPathWithinRoots reports whether any of paths lies at or under one of
// roots. Used to detect a protected path inside a scope about to be pruned.
func anyPathWithinRoots(paths, roots []string) bool {
	for _, path := range paths {
		if pathWithinAnyRoot(path, roots) {
			return true
		}
	}
	return false
}

// logIncompleteWalk reports that a scope's traversal could not read part of
// its tree, so its file list is a lower bound rather than an inventory.
func logIncompleteWalk(ctx context.Context, folderID int, reconcileRoots []string, walkFailures []string) {
	slog.WarnContext(ctx, "scanner: walk could not read part of this scope; affected paths excluded from missing-file reconciliation",
		"component", "scanner",
		"folder_id", folderID,
		"scope", firstScope(reconcileRoots),
		"walk_failures", len(walkFailures),
		"unreadable_paths", truncatePaths(walkFailures, 10),
	)
}

const partialWalkWarningCode = "partial_walk"

func (s *Scanner) setPartialWalkWarning(ctx context.Context, folderID, failures int, preserveWarning bool) error {
	if s.folderRepo == nil || failures == 0 {
		return nil
	}
	warning, err := s.folderRepo.GetScanWarning(ctx, folderID)
	if err != nil {
		return fmt.Errorf("reading scan warning for folder %d: %w", folderID, err)
	}
	pathLabel := "paths"
	if failures == 1 {
		pathLabel = "path"
	}
	code := partialWalkWarningCode
	message := fmt.Sprintf("Scan could not read or resolve %d %s; some files were not scanned. Unreadable paths were protected from missing-file cleanup.", failures, pathLabel)
	if preserveWarning && warning.Code != nil && *warning.Code != partialWalkWarningCode {
		// Preserve stronger warnings raised by this scan's cleanup, or a
		// prior folder warning when only a subtree was scanned.
		code = *warning.Code
		if warning.Message != nil {
			previous, _, _ := strings.Cut(*warning.Message, "\nPartial scan: ")
			message = previous + "\nPartial scan: " + message
		}
	}
	// A warning published after the read takes precedence over this update.
	replacement := catalog.ScanWarning{Code: &code, Message: &message, At: new(time.Now().UTC())}
	if err := s.folderRepo.UpdateScanWarningIfUnchanged(ctx, folderID, warning, replacement); err != nil {
		return fmt.Errorf("recording partial-walk warning for folder %d: %w", folderID, err)
	}
	return nil
}

// Snapshot before walking: a scoped scan may publish a warning while a full
// scan is running. Only the warning this scan observed can be cleared afterward.
func (s *Scanner) scanWarningBeforeWalk(ctx context.Context, folderID int, fullScan bool) (catalog.ScanWarning, error) {
	if s.folderRepo == nil || !fullScan {
		return catalog.ScanWarning{}, nil
	}
	warning, err := s.folderRepo.GetScanWarning(ctx, folderID)
	if err != nil {
		return catalog.ScanWarning{}, fmt.Errorf("reading scan warning for folder %d: %w", folderID, err)
	}
	return warning, nil
}

// A healthy full walk clears a stale partial warning, including when it found
// no media. Preserve empty/dead-root warnings raised by the cleanup guards.
func (s *Scanner) clearPartialWalkWarning(ctx context.Context, folderID int, warning catalog.ScanWarning) error {
	if s.folderRepo == nil {
		return nil
	}
	if warning.Code != nil && *warning.Code == partialWalkWarningCode {
		if err := s.folderRepo.UpdateScanWarningIfUnchanged(ctx, folderID, warning, catalog.ScanWarning{}); err != nil {
			return fmt.Errorf("clearing partial-walk warning for folder %d: %w", folderID, err)
		}
	} else if warning.Code != nil && warning.Message != nil {
		// Remove only the recovered suffix, retaining the stronger warning's
		// timestamp and cleanup allowance. Compare the whole original warning
		// atomically so a concurrent warning cannot be rewritten here.
		if message, _, found := strings.Cut(*warning.Message, "\nPartial scan: "); found {
			replacement := warning
			replacement.Message = &message
			if err := s.folderRepo.UpdateScanWarningIfUnchanged(ctx, folderID, warning, replacement); err != nil {
				return fmt.Errorf("clearing partial-walk warning suffix for folder %d: %w", folderID, err)
			}
		}
	}
	return nil
}

// truncatePaths bounds a path list for logging; an outage can produce
// thousands and the first few identify the affected subtree well enough.
func truncatePaths(paths []string, limit int) []string {
	if len(paths) <= limit {
		return paths
	}
	return paths[:limit]
}

// logProtectedMissingSkips reports files a scan declined to mark missing
// because their root was offline. This is the signal an operator needs to tell
// "my library shrank" from "my mount dropped": without it the scan looks
// clean while silently covering for absent storage.
func logProtectedMissingSkips(ctx context.Context, folderID, skipped int, protectedRoots []string) {
	if skipped == 0 {
		return
	}
	slog.WarnContext(ctx, "scanner: left files untouched under offline roots", "component", "scanner",
		"folder_id", folderID,
		"files_skipped", skipped,
		"protected_roots", protectedRoots,
	)
}

func firstScope(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return scopes[0]
}

func mergeCleanupResult(dst *ScanResult, src *ScanResult, priorErrors int) {
	if dst == nil || src == nil {
		return
	}
	dst.Missing += src.Missing
	dst.MissingSkippedProtected += src.MissingSkippedProtected
	dst.FilesDeleted += src.FilesDeleted
	if src.Errors > priorErrors {
		dst.Errors += src.Errors - priorErrors
	}
}

// cleanScanRoots normalizes and dedupes configured root paths WITHOUT
// removing nested roots. Reachability must be probed against every
// configured path: a child mount (/media/drive under /media) is dropped by
// compactScanRoots for traversal, but can die independently and its files
// must still be protected from deletion.
func cleanScanRoots(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, rawPath := range paths {
		if strings.TrimSpace(rawPath) == "" {
			continue
		}
		path := filepath.Clean(rawPath)
		if path == "" || path == "." || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

func compactScanRoots(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, rawPath := range paths {
		if strings.TrimSpace(rawPath) == "" {
			continue
		}
		path := filepath.Clean(rawPath)
		if path == "" || path == "." {
			continue
		}
		if pathWithinAnyRoot(path, out) {
			continue
		}
		filtered := out[:0]
		for _, existing := range out {
			if pathWithinAnyRoot(existing, []string{path}) {
				continue
			}
			filtered = append(filtered, existing)
		}
		out = append(filtered, path)
	}
	return out
}

// syncPresentLibraryState repairs the catalog memberships owned by every
// present media file in a folder.
func (s *Scanner) syncPresentLibraryState(ctx context.Context, folderID int) error {
	return s.syncPresentState(ctx, folderID, presentStateScope{})
}

// syncPresentFileState repairs the catalog memberships owned by one present
// media file. Single-file Autoscan work must not pay the folder-wide cost of
// syncPresentLibraryState: a large library can contain hundreds of thousands
// of files while this path has exactly one changed row to reconcile.
func (s *Scanner) syncPresentFileState(ctx context.Context, folderID int, filePath string) error {
	if strings.TrimSpace(filePath) == "" {
		return fmt.Errorf("syncing present file state: empty file path")
	}
	return s.syncPresentState(ctx, folderID, presentStateScope{filePath: filePath})
}

// syncPresentPathState repairs only the files at or beneath a scan's root.
func (s *Scanner) syncPresentPathState(ctx context.Context, folderID int, pathPrefix string) error {
	if strings.TrimSpace(pathPrefix) == "" {
		return fmt.Errorf("syncing present path state: empty path prefix")
	}
	return s.syncPresentState(ctx, folderID, presentStateScope{pathPrefix: pathPrefix})
}

// presentStateScope narrows present-state repair to one file or one subtree.
// The zero value covers the whole folder.
type presentStateScope struct {
	filePath   string
	pathPrefix string
}

// predicate returns the SQL filter on mf.file_path and its arguments, numbered
// from $2 because $1 is always the folder ID.
func (scope presentStateScope) predicate() (string, []any) {
	switch {
	case scope.filePath != "":
		return "\n\t\t  AND mf.file_path = $2", []any{scope.filePath}
	case scope.pathPrefix != "":
		clauses, args := pathscope.RangeCoverageClauses("mf.file_path", []string{scope.pathPrefix}, 2)
		return "\n\t\t  AND (" + strings.Join(clauses, " OR ") + ")", args
	default:
		return "", nil
	}
}

// syncPresentState shares the repair statements across folder, path and file
// scans. Appending a concrete path predicate lets PostgreSQL use the folder/path
// index instead of planning an optional filter over the whole library.
func (s *Scanner) syncPresentState(ctx context.Context, folderID int, scope presentStateScope) error {
	return retryPresentState(ctx, func() error {
		return s.syncPresentStateOnce(ctx, folderID, scope)
	})
}

func (s *Scanner) syncPresentStateOnce(ctx context.Context, folderID int, scope presentStateScope) error {
	filePredicate, scopeArgs := scope.predicate()
	args := append([]any{folderID}, scopeArgs...)

	statements := []struct {
		desc string
		sql  string
	}{
		{
			desc: "clearing dangling content links",
			sql: `
		UPDATE media_files mf
		SET content_id = NULL,
			updated_at = NOW()
		WHERE mf.media_folder_id = $1` + filePredicate + `
		  AND mf.missing_since IS NULL
		  AND mf.content_id IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM media_items mi
			WHERE mi.content_id = mf.content_id
		  )
	`,
		},
		{
			desc: "clearing dangling episode links",
			sql: `
		UPDATE media_files mf
		SET episode_id = NULL,
			updated_at = NOW()
		WHERE mf.media_folder_id = $1` + filePredicate + `
		  AND mf.missing_since IS NULL
		  AND mf.episode_id IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM episodes e
			WHERE e.content_id = mf.episode_id
		  )
	`,
		},
		{
			desc: "restoring folder memberships",
			sql: `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		SELECT DISTINCT mf.content_id, mf.media_folder_id, NOW()
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1` + filePredicate + `
		  AND mf.missing_since IS NULL
		  AND mf.content_id IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = mf.content_id AND mil.media_folder_id = mf.media_folder_id
		  )
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`,
		},
	}

	// One transaction: a crash part-way through must not leave a row with some
	// links cleared and its memberships unrepaired.
	tx, err := s.fileRepo.Pool().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning present state repair: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	for _, stmt := range statements {
		if _, err := tx.Exec(ctx, stmt.sql, args...); err != nil {
			return fmt.Errorf("%s: %w", stmt.desc, err)
		}
	}
	var linkedSeriesIDs []string
	if err := tx.QueryRow(ctx, restoreEpisodeMembershipsSQL(filePredicate), args...).Scan(&linkedSeriesIDs); err != nil {
		return fmt.Errorf("restoring episode folder memberships: %w", err)
	}
	spannedSeriesIDs, err := catalog.InsertSpannedEpisodeMemberships(ctx, tx, "mf.media_folder_id = $1"+filePredicate, args...)
	if err != nil {
		return err
	}
	linkedSeriesIDs = append(linkedSeriesIDs, spannedSeriesIDs...)
	// New links move the series' membership denorms ("Latest Episodes",
	// issue #202; "Latest Episode Air Date", issue #2741). Recompute them in
	// a later statement: one that waited on a concurrent air-date
	// correction's series lock would still apply the older episode dates.
	if err := catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, linkedSeriesIDs); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing present state repair: %w", err)
	}
	return nil
}

func (s *Scanner) syncFolderScopedAudioLibraryState(ctx context.Context, folderID int) error {
	if err := s.syncPresentLibraryState(ctx, folderID); err != nil {
		return err
	}

	if _, err := s.fileRepo.Pool().Exec(ctx, `
		INSERT INTO media_item_roots (media_folder_id, canonical_root_path, content_id)
		SELECT DISTINCT ON (mf.media_folder_id, mf.canonical_root_path)
			mf.media_folder_id, mf.canonical_root_path, mf.content_id
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1
		  AND mf.missing_since IS NULL
		  AND mf.content_id IS NOT NULL
		  AND COALESCE(mf.canonical_root_path, '') <> ''
		  AND mi.type IN ('audiobook', 'podcast')
		ON CONFLICT (media_folder_id, canonical_root_path)
		DO UPDATE SET content_id = EXCLUDED.content_id,
			last_seen_at = NOW()
	`, folderID); err != nil {
		return fmt.Errorf("restoring folder-scoped audio roots: %w", err)
	}

	return nil
}

// reconcileScopedLibraryMemberships revisits only content touched by a scoped
// scan: the links its files had before processing (processing can replace or
// clear them when a file becomes an extra or its inferred identity changes)
// and the links they have now. Presence is still checked across the whole
// folder, so a version outside the scope keeps its item available.
//
// Links changed outside the scanner are not visible here, so whatever
// relinks a file must remove the memberships it leaves stale (filesplit.Move
// does). trashFollows adds the items and episodes of every missing file in the
// folder, so the folder-wide trash sweep that follows cannot delete a file row
// before its item's orphan check and its episode's membership check have run.
func (s *Scanner) reconcileScopedLibraryMemberships(ctx context.Context, folderID int, pathPrefix string, previous []*scanStateFile, trashFollows bool, protectedRoots []string) (int, int, []string, error) {
	contentIDs, episodeIDs, err := s.fileRepo.ListMembershipTargets(ctx, folderID, pathPrefix, trashFollows)
	if err != nil {
		return 0, 0, nil, err
	}
	contentIDs = append(contentIDs, collectScanStateContentIDs(previous)...)
	for _, file := range previous {
		if file != nil && file.EpisodeID != "" {
			episodeIDs = append(episodeIDs, file.EpisodeID)
		}
	}
	slices.Sort(contentIDs)
	slices.Sort(episodeIDs)
	if s.episodeLibraryRepo != nil {
		if _, err := s.episodeLibraryRepo.RemoveStaleEpisodeMemberships(ctx, folderID, slices.Compact(episodeIDs)); err != nil {
			return 0, 0, nil, err
		}
	}
	return s.libraryRepo.ReconcileItemMemberships(ctx, folderID, slices.Compact(contentIDs), protectedRoots)
}

// reconcileLibraryMemberships removes memberships for content with no
// remaining non-missing files in the folder and purges orphaned items.
// restoreEpisodes also re-inserts episode memberships from present files;
// pass false when syncPresentLibraryState already did that for this scan.
// unreachableRoots exempts items whose files sit under a currently
// unreachable library root from the orphan purge (membership removal still
// happens so the items stay hidden); pass nil when every root is reachable.
func (s *Scanner) reconcileLibraryMemberships(ctx context.Context, folderID int, restoreEpisodes bool, unreachableRoots []string, repo *catalog.LibraryItemRepository) (int, int, []string, error) {
	if s.episodeLibraryRepo != nil {
		reconcileEpisodes := s.episodeLibraryRepo.RemoveStaleFolderMemberships
		if restoreEpisodes {
			reconcileEpisodes = s.episodeLibraryRepo.ReconcileFolderMembership
		}
		if _, err := reconcileEpisodes(ctx, folderID); err != nil {
			return 0, 0, nil, err
		}
	}
	return repo.ReconcileFolderMembership(ctx, folderID, unreachableRoots)
}

// sweepMissingAndReconcile finishes an audio/ebook/podcast missing-file pass:
// it reconciles library memberships, empties trash (when enabled), and
// best-effort deletes orphaned S3 image dirs. The folder-wide sweep and
// orphan purge must not destroy rows/items whose files sit under a currently
// unreachable or suspect-empty library root (see the video scanner's
// dead-root protection): unreachable is not removed. The folder argument may
// be a scoped clone (ScanSubtree/ScanFile), so the configured roots are
// reloaded and probed uncompacted — a nested child mount can die
// independently of its reachable parent. confirmedCleanup skips the
// suspect-empty exemption for a scan the operator explicitly confirmed.
// unreadablePaths preserves files under failed walk entries through both
// membership reconciliation and trash removal, even if already marked missing.
// Counts are returned for the caller's flavor-specific logging.
func (s *Scanner) sweepMissingAndReconcile(ctx context.Context, folder *models.MediaFolder, confirmedCleanup bool, unreadablePaths ...string) (trashed, removedMemberships, deletedItems int, err error) {
	protectedRoots, err := s.sweepProtectedRoots(ctx, folder, confirmedCleanup, unreadablePaths)
	if err != nil {
		return 0, 0, 0, err
	}
	return s.sweepMissingWithProtectedRoots(ctx, folder, protectedRoots)
}

// sweepProtectedRoots returns the paths sweepMissingAndReconcile exempts from
// destructive cleanup: unreadablePaths, every unreachable configured root, and,
// unless confirmedCleanup, every suspect-empty one. A caller that also needs
// them before marking files missing computes them once and passes them to
// sweepMissingWithProtectedRoots.
func (s *Scanner) sweepProtectedRoots(ctx context.Context, folder *models.MediaFolder, confirmedCleanup bool, unreadablePaths []string) ([]string, error) {
	configuredPaths, err := s.configuredFolderPaths(ctx, folder)
	if err != nil {
		return nil, err
	}
	configuredRoots := cleanScanRoots(configuredPaths)
	protectedRoots := probeUnreachableRoots(ctx, folder.ID, configuredRoots)
	protectedRoots = append(protectedRoots, unreadablePaths...)
	if !confirmedCleanup {
		suspectRoots, serr := s.suspectEmptyRoots(ctx, folder.ID, configuredRoots, protectedRoots)
		if serr != nil {
			return nil, serr
		}
		protectedRoots = append(protectedRoots, suspectRoots...)
	}
	return protectedRoots, nil
}

// sweepMissingWithProtectedRoots is sweepMissingAndReconcile with the
// protected roots already computed by sweepProtectedRoots.
func (s *Scanner) sweepMissingWithProtectedRoots(ctx context.Context, folder *models.MediaFolder, protectedRoots []string) (trashed, removedMemberships, deletedItems int, err error) {
	var orphanedImageDirs []string
	removedMemberships, deletedItems, orphanedImageDirs, err = s.reconcileLibraryMemberships(ctx, folder.ID, true, protectedRoots, s.libraryRepo)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("reconciling library membership for folder %d: %w", folder.ID, err)
	}
	if s.emptyTrashAfterScan {
		s.finishDepartures(ctx, folder, departureCleanup{sweep: true})
		trashed, err = s.fileRepo.DeleteMissingByFolder(ctx, folder.ID, s.fileRemovalGrace, protectedRoots)
		if err != nil {
			return 0, removedMemberships, deletedItems, &TrashError{
				Err:                fmt.Errorf("emptying trash for folder %d: %w", folder.ID, err),
				MembershipsRemoved: removedMemberships,
				ItemsDeleted:       deletedItems,
			}
		}
	}
	if s.artworkStore != nil && len(orphanedImageDirs) > 0 {
		for _, dir := range orphanedImageDirs {
			_, _ = s.artworkStore.DeletePrefix(ctx, dir)
		}
	}
	return trashed, removedMemberships, deletedItems, nil
}

func collectStaleRemovedPathFileIDs(existingFiles []scanPresence, seenPaths map[string]bool, roots []string) []int {
	ids := make([]int, 0)
	for _, existing := range existingFiles {
		if seenPaths[existing.FilePath] {
			continue
		}
		if pathWithinAnyRoot(existing.FilePath, roots) {
			continue
		}
		ids = append(ids, existing.ID)
	}
	return ids
}

func collectScanStateContentIDs(files []*scanStateFile) []string {
	contentIDs := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file == nil || strings.TrimSpace(file.ContentID) == "" {
			continue
		}
		if _, ok := seen[file.ContentID]; ok {
			continue
		}
		seen[file.ContentID] = struct{}{}
		contentIDs = append(contentIDs, file.ContentID)
	}
	return contentIDs
}

func pathWithinAnyRoot(path string, roots []string) bool {
	cleanPath := filepath.Clean(path)
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, cleanPath)
		if err != nil {
			continue
		}
		if rel == "." || rel == "" {
			return true
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// ErrPathOutsideLibrary reports a scoped scan of a path that is not under any
// of the library's configured roots.
var ErrPathOutsideLibrary = errors.New("path is outside the library")

// requirePathInLibrary returns ErrPathOutsideLibrary unless path lies
// lexically under one of folder's roots. Walks keep the logical path below a
// symlinked root, so this covers every path the catalog records. A physical
// or aliased path that only resolves into a root is refused: scanning it would
// record a second row for a file the catalog already holds under its logical
// path.
func requirePathInLibrary(path string, folder *models.MediaFolder) error {
	if pathWithinAnyRoot(path, folder.Paths) {
		return nil
	}
	return fmt.Errorf("%w: library %d, path %s", ErrPathOutsideLibrary, folder.ID, path)
}

type explicitFileRequestKey struct{}

// WithExplicitFileRequest marks ctx as an admin's scan request for an exact
// file path. ScanFile then scans the file even if the library's ignore files
// exclude it.
func WithExplicitFileRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, explicitFileRequestKey{}, true)
}

// audiobookFileScanIgnores reports how an audiobook file scan applies the
// library's ignore files to the books it rebuilds. A scan Silo starts on its
// own applies them. When an admin named this file explicitly, the admin's
// file is scanned rather than refused, as when the request is resolved: if
// the ignore files exclude it, it is admitted past them and nothing else they
// exclude is (admit); if one of them cannot be read, the rules are unknown and
// the rebuild reads no ignore files (honor is false).
func audiobookFileScanIgnores(ctx context.Context, file string, libraryRoots []string) (honor bool, admit string) {
	if explicit, _ := ctx.Value(explicitFileRequestKey{}).(bool); !explicit {
		return true, ""
	}
	ignored, err := FileIgnored(file, libraryRoots)
	switch {
	case err != nil:
		return false, ""
	case ignored:
		return true, file
	}
	return true, ""
}

// ScanFile scans a single file and upserts it into the database. filePath
// must lie under one of folder's roots.
func (s *Scanner) ScanFile(ctx context.Context, filePath string, folder *models.MediaFolder) error {
	if err := requirePathInLibrary(filepath.Clean(filePath), folder); err != nil {
		return err
	}
	var stopWatch context.CancelFunc
	ctx, stopWatch = s.watchFolderContext(ctx, folder.ID)
	defer stopWatch()
	if err := s.ensureFolderEnabled(ctx, folder.ID); err != nil {
		return err
	}

	cleanFile := filepath.Clean(filePath)
	if librarykind.IsAudiobook(folder.Type) {
		if !SupportsAudioFile(cleanFile) {
			return fmt.Errorf("unrecognized audio extension: %s", strings.ToLower(filepath.Ext(cleanFile)))
		}
		// Widen before checking the folder exists, so a file in a deleted
		// disc folder still rebuilds its book.
		widened, _ := audiobookScopeRoot(filepath.Dir(cleanFile), folder.Paths)
		scanRoot, err := cleanScopedAudiobookScanRoot(widened)
		if err != nil {
			return err
		}
		honorIgnores, admit := audiobookFileScanIgnores(ctx, cleanFile, folder.Paths)
		if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, cleanFile); handled {
			if err != nil {
				return err
			}
			if info, statErr := fspath.Stat(scanRoot); statErr == nil && info.IsDir() {
				if _, err := s.scanAudiobookPaths(ctx, folder, []string{scanRoot}, false, honorIgnores, admit); err != nil {
					return err
				}
			} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat audiobook directory %s: %w", scanRoot, statErr)
			}
			return s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
		}
		if _, err := s.scanAudiobookPaths(ctx, folder, []string{scanRoot}, false, honorIgnores, admit); err != nil {
			return err
		}
		return s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
	}
	if librarykind.IsManga(folder.Type) {
		if !SupportsEbookFile(cleanFile) {
			return fmt.Errorf("unrecognized manga extension: %s", strings.ToLower(filepath.Ext(cleanFile)))
		}
		if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, cleanFile); handled {
			return err
		}
		_, err := s.scanMangaPaths(ctx, folder, []string{cleanFile}, false)
		return err
	}
	if librarykind.IsEbook(folder.Type) {
		if !SupportsEbookFile(cleanFile) {
			return fmt.Errorf("unrecognized ebook extension: %s", strings.ToLower(filepath.Ext(cleanFile)))
		}
		if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, cleanFile); handled {
			return err
		}
		_, err := s.scanEbookPaths(ctx, folder, []string{cleanFile}, false)
		return err
	}
	// Verify the file extension is recognized.
	if dir, ok := themesongs.OwnerDirectory(cleanFile); ok && supportsThemeSongs(folder.Type) {
		if !pathWithinAnyRoot(dir, folder.Paths) {
			return fmt.Errorf("theme owner is outside the library")
		}
		return s.scanThemeSongs(ctx, folder, dir, true, nil)
	}
	if !SupportsVideoFile(cleanFile) {
		if isHiddenVideoFile(cleanFile) {
			return fmt.Errorf("unsupported video file %s: %s", cleanFile, hiddenFileSkipReason)
		}
		if reason := unsupportedVideoFileReason(cleanFile); reason != "" {
			return fmt.Errorf("unsupported video file %s: %s", cleanFile, UnsupportedReasonMessage(reason))
		}
		return fmt.Errorf("unrecognized video extension: %s", strings.ToLower(filepath.Ext(cleanFile)))
	}
	if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, cleanFile); handled {
		if err != nil {
			return err
		}
		return s.syncVanishedVideoQueues(ctx, folder.ID, cleanFile)
	}

	// Look up only this specific file instead of loading the entire folder.
	existingByPath := make(map[string]*scanStateFile, 1)
	existing, err := s.fileRepo.GetByPath(ctx, filePath)
	if err == nil {
		existingByPath[filePath] = scanStateFromMediaFile(existing)
	}

	// A local extra (Trailers/ dir, -trailer suffix, ...) bypasses identity
	// inference and matching entirely.
	if candidate, isExtra := newWatchExtrasClassifier(folder.Type, folder.Paths).classify(cleanFile); isExtra {
		stats := s.processExtraFiles(ctx, folder, []extraCandidate{candidate}, existingByPath, nil, nil)
		// File scans have no later folder drain to hand off a pending owner.
		var result ScanResult
		stats.addTo(&result)
		if err := s.RetryDeferredExtras(ctx, folder, &result); err != nil {
			return err
		}
		if result.Errors > 0 {
			return fmt.Errorf("processing extra file %s failed", cleanFile)
		}
		// The Upsert above already nulled this row's content/episode links as
		// part of converting it into an extra. What still needs repair is the
		// library membership: if this was the last primary file behind an
		// item, the folder membership must go away too. Only the row's former
		// links can have changed, so reconcile just those.
		protectedRoots, err := s.protectedConfiguredRoots(ctx, folder)
		if err != nil {
			return err
		}
		if _, _, _, err := s.reconcileScopedLibraryMemberships(
			ctx, folder.ID, cleanFile, []*scanStateFile{existingByPath[filePath]}, false, protectedRoots); err != nil {
			return fmt.Errorf("reconciling library membership after extra file scan: %w", err)
		}
		return nil
	}
	// Keep the probe and imported edition when a nested library takes
	// over an unchanged file. Only the original owner can finish repairs.
	if existing != nil && existing.MediaFolderID != folder.ID {
		row := existingByPath[filePath]
		if movePending(row.IdentityJSON) || providerCheckPending(row) {
			return errScanIdentityChanged
		}
		row.transferFrom = existing.MediaFolderID
	}
	// A file already known to hold no video is left out before anything is
	// inferred from its path.
	if kept, _, _, err := s.dropNoVideoPaths(ctx, folder, []string{filePath}); err != nil {
		return fmt.Errorf("reading files without video: %w", err)
	} else if len(kept) == 0 {
		return s.reconcileRetiredNoVideoFile(ctx, folder, cleanFile, existingByPath[filePath])
	}
	existingContentStatuses, err := s.itemRepo.GetStatusByIDs(ctx, collectScanStateContentIDs([]*scanStateFile{existingByPath[filePath]}))
	if err != nil {
		return fmt.Errorf("loading item statuses for file: %w", err)
	}

	rootOverrides, err := s.loadRootOverrides(ctx, folder.ID, []string{filepath.Dir(filePath)})
	if err != nil {
		return fmt.Errorf("loading root overrides for file: %w", err)
	}
	rootInference := inferRootAssignments([]string{filePath}, folder.Type, folder.ID, rootOverrides, folder.Paths...)
	s.logRootInferenceDisagreements(rootInference.Assignments)

	identityOverrides, err := s.loadIdentityOverrides(ctx, folder.ID)
	if err != nil {
		return fmt.Errorf("loading identity overrides for file: %w", err)
	}
	groupInference := inferGroupAssignments([]string{filePath}, folder.Type, folder.ID, rootInference.Assignments, identityOverrides)
	groupOverrides, err := s.loadGroupOverrides(ctx, folder.ID)
	if err != nil {
		return fmt.Errorf("loading group overrides for file: %w", err)
	}
	applyGroupOverrides(&groupInference, groupOverrides)
	previous := existingByPath[filePath]
	if previous != nil && previous.transferFrom != 0 {
		// The previous group belongs to the other library.
		previous = nil
	}
	ctx = withScopedScan(ctx, false)
	scanID := rand.Text()
	action, reasons, err := s.processFile(ctx, filePath, folder, existingByPath, existingContentStatuses,
		rootInference.Assignments[cleanFile], groupInference.Assignments[cleanFile], newExternalSubtitleDirCache(folder.Type), scanID)
	if err != nil {
		return err
	}
	if action == actionNoVideo || action == actionNoVideoRetired {
		// Nothing was cataloged, so no root or group is recorded for the path.
		return s.reconcileRetiredNoVideoFile(ctx, folder, cleanFile, existingByPath[filePath])
	}
	if err := seedFileSnapshots(ctx, s.fileRepo.Pool(), folder, rootInference.Snapshots, groupInference, previous, scanID, providerCheckPending(previous) || slices.Contains(reasons, "moved")); err != nil {
		return fmt.Errorf("recording snapshots for file: %w", err)
	}
	scopePath := filepath.Dir(filePath)
	if err := s.syncPresentFileState(ctx, folder.ID, filePath); err != nil {
		return fmt.Errorf("syncing present library state for file: %w", err)
	}
	if s.seriesQueueSyncer != nil {
		if err := s.seriesQueueSyncer.SyncInScope(ctx, folder.ID, scopePath); err != nil {
			return fmt.Errorf("syncing series match queue for file: %w", err)
		}
		slog.InfoContext(ctx, "metadata: series root queue sync", "component", "scanner",
			"folder_id", folder.ID,
			"scope", scopePath,
		)
	}
	if s.movieQueueSyncer != nil {
		if err := s.movieQueueSyncer.SyncInScope(ctx, folder.ID, filepath.Clean(filePath)); err != nil {
			return fmt.Errorf("syncing movie match queue for file: %w", err)
		}
		slog.InfoContext(ctx, "metadata: movie file queue sync", "component", "scanner",
			"folder_id", folder.ID,
			"scope", filepath.Clean(filePath),
		)
	}
	return s.scanOptionalThemeSongs(ctx, folder, filepath.Dir(filePath), true, nil)
}

// reconcileRetiredNoVideoFile finishes a single-file scan that left the file
// out for having no video. Only the title of the row at the path, retired now
// or by an earlier scan, can have lost its last file, so only its memberships
// are reconciled, and the row waits for a folder scan's trash sweep. An
// earlier scan's row is reconciled again because its own reconcile may have
// failed after the row was marked. A file that never had a row needs nothing.
func (s *Scanner) reconcileRetiredNoVideoFile(ctx context.Context, folder *models.MediaFolder, filePath string, retired *scanStateFile) error {
	if retired == nil {
		return nil
	}
	protectedRoots, err := s.protectedConfiguredRoots(ctx, folder)
	if err != nil {
		return err
	}
	if _, _, _, err := s.reconcileScopedLibraryMemberships(ctx, folder.ID, filePath, []*scanStateFile{retired}, false, protectedRoots); err != nil {
		return fmt.Errorf("reconciling library membership after leaving out file without video: %w", err)
	}
	return s.syncVanishedVideoQueues(ctx, folder.ID, filePath)
}

func (s *Scanner) reconcileVanishedFileIfNeeded(ctx context.Context, folder *models.MediaFolder, filePath string) (bool, error) {
	if gone, err := mediaFileGone(filePath); err != nil || !gone {
		return err != nil, err
	}
	if s == nil || s.fileRepo == nil || folder == nil {
		return true, fmt.Errorf("reconcile vanished file: scanner repositories not configured")
	}
	outcome, err := s.markVanishedFile(ctx, folder, filePath)
	switch {
	case err != nil:
		return true, err
	case outcome == vanishedFileRestored:
		return false, nil
	case outcome == vanishedFileUncataloged || outcome == vanishedFileMovePending:
		return true, nil
	}
	if _, _, _, err := s.sweepMissingAndReconcile(ctx, folder, false); err != nil {
		return true, err
	}
	if librarykind.IsManga(folder.Type) {
		if _, err := s.deleteOrphanedMangaSeries(ctx, folder.ID); err != nil {
			return true, err
		}
	}
	if librarykind.IsEbook(folder.Type) || librarykind.IsManga(folder.Type) {
		s.reconcileMissingEbookEnrichment(ctx, folder.ID)
	}
	return true, nil
}

// mediaFileGone reports whether no file exists at filePath.
func mediaFileGone(filePath string) (bool, error) {
	_, err := fspath.Stat(filePath)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, os.ErrNotExist):
		return true, nil
	default:
		return true, fmt.Errorf("stat media file %s: %w", filePath, err)
	}
}

type vanishedFileOutcome int

const (
	vanishedFileNeedsSweep  vanishedFileOutcome = iota // marked missing or already missing
	vanishedFileRestored                               // the file is back on disk
	vanishedFileUncataloged                            // no row records the path
	vanishedFileMovePending                            // a destination scan must retry the move
)

// markVanishedFile marks missing the row of a file found gone from disk.
//
// The file can come back once it is checked, and a single-file scan of a book
// can then see its row unchanged and skip it before this mark. That scan
// writes the row (confirmUnchangedFiles), so only a row written before the
// check is marked. Any other write since the check also leaves the row
// unmarked, so the check runs once more with a new time: a file still gone
// is then marked. If the row is written again before that mark too, the scan
// fails rather than report success with the file still listed.
func (s *Scanner) markVanishedFile(ctx context.Context, folder *models.MediaFolder, filePath string) (vanishedFileOutcome, error) {
	const attempts = 2
	for attempt := 1; attempt <= attempts; attempt++ {
		checkedAt, err := s.scanInventoryTime(ctx)
		if err != nil {
			return vanishedFileNeedsSweep, fmt.Errorf("reconcile vanished file: %w", err)
		}
		if gone, err := mediaFileGone(filePath); err != nil {
			return vanishedFileNeedsSweep, err
		} else if !gone {
			return vanishedFileRestored, nil
		}
		file, err := s.fileRepo.GetByPath(ctx, filePath)
		if errors.Is(err, ErrFileNotFound) {
			return vanishedFileUncataloged, nil
		}
		if err != nil {
			return vanishedFileNeedsSweep, fmt.Errorf("loading vanished media file %s: %w", filePath, err)
		}
		if file.MediaFolderID != folder.ID {
			return vanishedFileNeedsSweep, fmt.Errorf("vanished media file %s belongs to library %d, not %d", filePath, file.MediaFolderID, folder.ID)
		}
		if movePending(file.IdentityJSON) {
			return vanishedFileMovePending, nil
		}
		if file.MissingSince == nil {
			err = s.fileRepo.MarkMissingWrittenBefore(ctx, file.ID, file.FilePath, time.Now().UTC(), checkedAt)
			if errors.Is(err, ErrFileNotFound) {
				continue
			}
			if err != nil {
				return vanishedFileNeedsSweep, fmt.Errorf("marking vanished media file %s missing: %w", filePath, err)
			}
		}
		previous := scanStateFromMediaFile(file)
		if providerCheckPending(previous) {
			if err := retryDeparture(ctx, s.fileRepo.Pool(), folder, previous); err != nil {
				return vanishedFileNeedsSweep, err
			}
			// A restored path may next be discovered by a nested library.
			// Finish the pending check while its original owner still has the row.
			return vanishedFileNeedsSweep, recheckGroupSnapshot(ctx, s.fileRepo.Pool(), folder, previous, &previous.IdentityJSON)
		}
		return vanishedFileNeedsSweep, reconcileDepartedSnapshot(ctx, s.fileRepo.Pool(), folder, previous)
	}
	return vanishedFileNeedsSweep, fmt.Errorf("marking vanished media file %s missing: its row changed during each of %d attempts", filePath, attempts)
}

func (s *Scanner) syncVanishedVideoQueues(ctx context.Context, folderID int, filePath string) error {
	if s.seriesQueueSyncer != nil {
		if err := s.seriesQueueSyncer.SyncInScope(ctx, folderID, filepath.Dir(filePath)); err != nil {
			return fmt.Errorf("syncing series match queue after vanished file: %w", err)
		}
	}
	if s.movieQueueSyncer != nil {
		if err := s.movieQueueSyncer.SyncInScope(ctx, folderID, filepath.Clean(filePath)); err != nil {
			return fmt.Errorf("syncing movie match queue after vanished file: %w", err)
		}
	}
	return nil
}

func (s *Scanner) watchFolderContext(ctx context.Context, folderID int) (context.Context, context.CancelFunc) {
	cancel := func() {}
	if ctx == nil || folderID <= 0 || s == nil || s.folderRepo == nil {
		return ctx, cancel
	}

	watchCtx, cancel := context.WithCancel(ctx)
	enabled, err := s.folderEnabledState(watchCtx, folderID)
	if err != nil {
		slog.WarnContext(ctx, "scanner: failed to load folder state", "component", "scanner", "folder_id", folderID, "error", err)
		cancel()
		return watchCtx, cancel
	}
	if !enabled {
		cancel()
		return watchCtx, cancel
	}

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				enabled, err := s.folderEnabledState(watchCtx, folderID)
				if watchCtx.Err() != nil {
					// The scan finished while the check ran.
					return
				}
				if err != nil {
					slog.WarnContext(ctx, "scanner: failed to refresh folder state", "component", "scanner", "folder_id", folderID, "error", err)
					continue
				}
				if !enabled {
					cancel()
					return
				}
			}
		}
	}()

	return watchCtx, cancel
}

func (s *Scanner) ensureFolderEnabled(ctx context.Context, folderID int) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if s == nil || s.folderRepo == nil || folderID <= 0 {
		return nil
	}

	enabled, err := s.folderEnabledState(ctx, folderID)
	switch {
	case errors.Is(err, catalog.ErrFolderNotFound):
		return context.Canceled
	case err != nil:
		return fmt.Errorf("loading folder state: %w", err)
	case !enabled:
		return context.Canceled
	default:
		return nil
	}
}

func (s *Scanner) folderEnabledState(ctx context.Context, folderID int) (bool, error) {
	if s == nil || s.folderRepo == nil || folderID <= 0 {
		return true, nil
	}
	return s.folderRepo.IsEnabled(ctx, folderID)
}

// batchConfirmationKey defers subtree sightings on the first pass only.
type batchConfirmationKey struct{}

// fileAction represents what happened when processing a file.
type fileAction int

const (
	actionNew fileAction = iota
	actionUpdated
	actionUnchanged
	actionConfirm
	// actionNoVideo is a file in a video library that holds no video stream
	// and was left out of the catalog (see no_video.go).
	// actionNoVideoRetired is one whose present row was marked missing.
	actionNoVideo
	actionNoVideoRetired
)

// processFile handles a single file: checks if it changed, gathers hints,
// probes it, and upserts it.
func (s *Scanner) processFile(
	ctx context.Context,
	filePath string,
	folder *models.MediaFolder,
	existingByPath map[string]*scanStateFile,
	existingContentStatuses map[string]string,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	subtitleCache *externalSubtitleDirCache,
	scanID string,
) (resultAction fileAction, resultWarnings []string, resultErr error) {
	defer func() {
		if resultAction != actionConfirm {
			observeFile(resultAction, resultErr)
		}
	}()
	// A full scan can start after this stat but before confirmation. Bound
	// immediate sightings by database time before the stat, including retries
	// of a failed batch. Workers in a batch get their timestamp at recheck.
	batch, _ := ctx.Value(batchConfirmationKey{}).(bool)
	scoped, _ := ctx.Value(scopedScanKey{}).(bool)
	var observedAt time.Time
	if scoped && !batch && existingByPath[filePath] != nil {
		at, err := s.scanInventoryTime(ctx)
		if err != nil {
			return 0, nil, err
		}
		observedAt = at
	}
	info, err := fspath.Stat(filePath)
	if err != nil {
		return 0, nil, fmt.Errorf("stat %s: %w", filePath, err)
	}

	fileSize := info.Size()
	fileModifiedAt := normalizeFileModifiedAt(info.ModTime())
	var externalSubs []ExternalSubtitleInfo
	externalSubsLoaded := false
	externalSubsChecked := false
	loadExternalSubs := func() []ExternalSubtitleInfo {
		if externalSubsLoaded {
			return externalSubs
		}
		externalSubsLoaded = true
		var subErr error
		externalSubs, subErr = subtitleCache.Detect(filePath)
		if subErr != nil {
			// Keep what was found (sidecars beside the video when only a
			// Subs/ folder failed), but leave the set unchecked so the
			// failure never reads as a change to the stored sidecars.
			slog.WarnContext(ctx, "scanner: subtitle detection failed", "component", "scanner", "path", filePath, "error", subErr)
			externalSubsChecked = false
			return externalSubs
		}
		externalSubsChecked = true
		return externalSubs
	}
	// externalSubsToStore is the sidecar list a write to an existing row
	// stores. After a failed listing it keeps the stored sidecars the scan
	// could not see instead of storing only the ones it found.
	externalSubsToStore := func() ([]models.ExternalSubtitle, error) {
		found := externalSubtitleModels(loadExternalSubs())
		if externalSubsChecked {
			return found, nil
		}
		// Read by path, the key both writes use, not the snapshot's ID.
		stored, err := s.fileRepo.GetByPath(ctx, filePath)
		if errors.Is(err, ErrFileNotFound) {
			// Deleted since the snapshot: there is nothing stored to keep,
			// and the upsert re-ingests the file.
			return found, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading stored sidecars of file %s: %w", filePath, err)
		}
		return keepUnlistedSidecars(stored.ExternalSubtitles, found), nil
	}

	// A relink commits before a single-file scan can check the group's tags.
	// Carry the check through repeat attempts, even when the file needs a
	// fresh probe or an identity rewrite before the snapshot can be retried.
	previous := existingByPath[filePath]
	pending := providerCheckPending(previous)
	if pending {
		if err := retryDeparture(ctx, s.fileRepo.Pool(), folder, previous); err != nil {
			return 0, nil, fmt.Errorf("%w: %w", errScanRecoveryFailed, err)
		}
	}
	if pending && scanID == "" {
		repaired := *previous
		if err := recheckGroupSnapshot(ctx, s.fileRepo.Pool(), folder, previous, &repaired.IdentityJSON); err != nil {
			return 0, nil, fmt.Errorf("%w: %w", errScanRecoveryFailed, err)
		}
		previous = &repaired
		pending = providerCheckPending(previous)
	}
	departure := departedGroup(previous, groupAssignment, scanID != "")
	if pending || departure != nil {
		groupAssignment, err = withProviderCheck(groupAssignment, departure, scanID)
		if err != nil {
			return 0, nil, fmt.Errorf("recording pending provider check for %s: %w", filePath, err)
		}
	}

	// Check if unchanged (same size) only when playback-critical probe data
	// is already present or this scanner cannot repair it on this node. This
	// lets rescans repair legacy rows when local ffprobe metadata is available
	// without forcing endless rewrites on nodes that cannot probe.
	if existing, ok := existingByPath[filePath]; ok {
		// The directory retry can have cleared the repair flags. Use its
		// returned identity without changing the batch shared by workers.
		if previous != existing {
			existing = previous
		}
		// A missing row may be a retitle's stand-in, and the file the one that
		// left it; that row takes its path back before anything probes the
		// file onto the stand-in.
		if existing.MissingSince != nil {
			reclaimed, err := s.reclaimStandIn(ctx, folder, filePath, existing, fileSize, fileModifiedAt, assignment, groupAssignment, loadExternalSubs, scanID)
			if err != nil {
				// Left for a later scan; see reclaimStandIn.
				return 0, nil, err
			}
			if reclaimed {
				return actionUpdated, []string{"moved"}, nil
			}
		}
		identity := newScanFileIdentity(filePath, folder.Type, assignment, existing)
		currentExternalSubtitlePaths := externalSubtitleInfoPaths(loadExternalSubs())
		updateReasons := scanStateUpdateReasons(existing, fileSize, fileModifiedAt, currentExternalSubtitlePaths, externalSubsChecked, identity, groupAssignment, s.ffprobePath != "")
		if shouldSkipStableConfirmedScanState(existing, existingContentStatuses[existing.ContentID], fileSize, fileModifiedAt, updateReasons, s.ffprobePath != "") || len(updateReasons) == 0 {
			// A full scan may have missed this path before it was restored.
			// Record scoped observations even for unchanged bytes.
			if batch {
				return actionConfirm, nil, nil
			}
			if s.confirmUnchangedFilesAt(ctx, folder.ID, []string{filePath}, &observedAt) {
				return actionUnchanged, nil, nil
			}
			updateReasons = append(updateReasons, "was_missing")
		}

		// Metadata-only fast path: when the only thing that changed is the
		// derived identity/grouping (root or content-group-key reassignment),
		// the media bytes are untouched and existing probe data is still valid.
		// Rewrite just the identity columns in place — no ffprobe, no OSHash,
		// no probe-column churn. This decouples identity/grouping-scheme changes
		// from probing: a library-wide group-key scheme bump (see #319) converges
		// the stored keys on the next scan without a full-library ffprobe storm.
		if identityOnlyFastPathEligible(existing, updateReasons) {
			mf := models.MediaFile{
				MediaFolderID: folder.ID,
				FilePath:      filePath,
			}
			identity.populate(&mf, groupAssignment)
			applied, persistErr := persistIdentityUpdate(&mf,
				func(file models.MediaFile) (int, error) { return s.fileRepo.UpdateIdentity(ctx, existing, file) },
				func(file *models.MediaFile) error { return s.enqueueMetadataWork(ctx, folder, file) },
			)
			switch {
			case persistErr != nil:
				return 0, nil, fmt.Errorf("persisting identity update for file %s: %w", filePath, persistErr)
			case applied:
				return actionUpdated, updateReasons, nil
			default:
				// The row vanished between the scan-state snapshot and this
				// write (concurrent delete). Fall through to the full path,
				// whose upsert re-ingests the file in this scan — the old
				// behavior before the fast path existed.
			}
		}

		action := actionUpdated
		// Gather hints (OSHash only).
		hints := s.gatherHints(filePath)
		fileHash := hints.FileHash

		// Try to get probe data.
		rejectionStands := probeRejectionStands(existing, fileSize, fileModifiedAt)
		probe, probeSource, probeRejected := s.probeFile(ctx, filePath, rejectionStands)
		probe, noVideo := s.confirmNoVideo(ctx, folder, filePath, probe)
		if noVideo {
			return s.excludeNoVideoFile(ctx, folder, existing, noVideoFile{FilePath: filePath, FileSize: fileSize, FileModifiedAt: fileModifiedAt, FileHash: fileHash})
		}
		if shouldPreserveExistingProbeAfterProbeFailure(updateReasons, probe, rejectionStands) {
			if probeRejected {
				// Nothing else about the row changes here, so the rejection
				// is recorded on its own. The repository only marks rows with
				// no successful probe, so valid metadata stays authoritative.
				if err := s.fileRepo.MarkProbeFailed(ctx, existing.ID, fileSize, &fileModifiedAt); err != nil {
					return 0, nil, fmt.Errorf("recording probe failure for file %s: %w", filePath, err)
				}
			}
			// Leave the migrated row's probe_updated_at NULL so a later scan
			// retries without replacing valid metadata with zero values. A
			// standing rejection has no probe_repair reason, so every reason
			// it has is an identity or subtitle change to write.
			if rejectionStands || len(updateReasons) > 1 {
				mf := models.MediaFile{MediaFolderID: folder.ID, FilePath: filePath}
				identity.populate(&mf, groupAssignment)
				externalSubtitles, err := externalSubsToStore()
				if err != nil {
					return 0, nil, err
				}
				mf.ExternalSubtitles = externalSubtitles
				applied, persistErr := persistIdentityUpdate(&mf,
					func(file models.MediaFile) (int, error) {
						return s.fileRepo.UpdateIdentityAndExternalSubtitles(ctx, existing, file)
					},
					func(file *models.MediaFile) error { return s.enqueueMetadataWork(ctx, folder, file) },
				)
				switch {
				case persistErr != nil:
					return 0, nil, fmt.Errorf("persisting identity update for file %s: %w", filePath, persistErr)
				case applied:
					return actionUpdated, updateReasons, nil
				default:
					// The old row is gone, so there is no probe metadata left to
					// preserve. Continue through the normal upsert path.
				}
			} else {
				return actionUnchanged, updateReasons, nil
			}
		}

		externalSubtitles, err := externalSubsToStore()
		if err != nil {
			return 0, nil, err
		}

		// Check for intro/credits markers from S3.
		markerFetcher := s.markerFetcher
		if markerFetcher == nil {
			markerFetcher = s.fetchMarkers
		}
		markers := markerFetcher(ctx, fileHash)

		// Build the media file for upsert.
		mf := models.MediaFile{
			MediaFolderID:  folder.ID,
			FilePath:       filePath,
			FileSize:       fileSize,
			FileModifiedAt: &fileModifiedAt,
			FileHash:       fileHash,
		}
		identity.populate(&mf, groupAssignment)

		// Apply probe data if available.
		if probe != nil {
			applyProbeData(&mf, probe, probeSource)
			s.keepStoredHDR10PlusStatus(ctx, existing, &mf)
		} else if probeRejected {
			markProbeRejected(&mf)
		}

		if mf.SubtitleTracks == nil {
			mf.SubtitleTracks = []models.SubtitleTrack{}
		}

		mf.ExternalSubtitles = externalSubtitles

		upserted, upsertErr := s.upsertScannedFile(ctx, mf, previous)
		if upsertErr != nil {
			return 0, nil, fmt.Errorf("upserting file %s: %w", filePath, upsertErr)
		}
		if err := s.enqueueMetadataWork(ctx, folder, upserted); err != nil {
			return 0, nil, fmt.Errorf("enqueueing metadata work for file %s: %w", filePath, err)
		}
		if markers != nil {
			applied, markerErr := s.fileRepo.UpsertMarkers(ctx, upserted.ID, MarkerUpdate{
				IntroStart:    markers.IntroStart,
				IntroEnd:      markers.IntroEnd,
				CreditsStart:  markers.CreditsStart,
				CreditsEnd:    markers.CreditsEnd,
				MarkersSource: models.MarkerSourceS3,
			})
			if markerErr != nil {
				return 0, nil, fmt.Errorf("upserting markers for file %s: %w", filePath, markerErr)
			}
			if !applied {
				slog.DebugContext(ctx, "scanner: skipped lower-priority s3 markers", "component", "scanner", "path", filePath, "hash", fileHash)
			}
		}

		return action, updateReasons, nil
	}

	action := actionNew

	// Gather hints (OSHash only).
	hints := s.gatherHints(filePath)
	fileHash := hints.FileHash

	relinked, err := s.relinkMovedFile(ctx, folder, filePath, fileSize, fileModifiedAt, fileHash, assignment, groupAssignment, loadExternalSubs, scanID)
	if err != nil {
		return 0, nil, fmt.Errorf("relinking moved file %s: %w", filePath, err)
	}
	if relinked {
		return actionUpdated, []string{"moved"}, nil
	}

	// Try to get probe data.
	probe, probeSource, probeRejected := s.probeFile(ctx, filePath, false)
	probe, noVideo := s.confirmNoVideo(ctx, folder, filePath, probe)
	if noVideo {
		return s.excludeNoVideoFile(ctx, folder, nil, noVideoFile{FilePath: filePath, FileSize: fileSize, FileModifiedAt: fileModifiedAt, FileHash: fileHash})
	}
	if probe == nil && s.sameBytesHaveNoVideo(ctx, folder, fileHash, fileSize, fileModifiedAt) {
		slog.InfoContext(ctx, "scanner: file matches one left out for having no video and could not be probed; leaving it for a later scan", "component", "scanner",
			"folder_id", folder.ID,
			"path", filePath,
		)
		return actionNoVideo, nil, nil
	}

	// Detect external subtitles.
	externalSubs = loadExternalSubs()

	// Check for intro/credits markers from S3.
	markerFetcher := s.markerFetcher
	if markerFetcher == nil {
		markerFetcher = s.fetchMarkers
	}
	markers := markerFetcher(ctx, fileHash)

	// Build the media file for upsert.
	mf := models.MediaFile{
		MediaFolderID:  folder.ID,
		FilePath:       filePath,
		FileSize:       fileSize,
		FileModifiedAt: &fileModifiedAt,
		FileHash:       fileHash,
	}
	// This branch only runs when the path is absent from existingByPath, so
	// there is no prior row to preserve import editions from.
	identity := newScanFileIdentity(filePath, folder.Type, assignment, nil)
	identity.populate(&mf, groupAssignment)

	// Apply probe data if available.
	if probe != nil {
		applyProbeData(&mf, probe, probeSource)
	} else if probeRejected {
		markProbeRejected(&mf)
	}

	if mf.SubtitleTracks == nil {
		mf.SubtitleTracks = []models.SubtitleTrack{}
	}

	mf.ExternalSubtitles = externalSubtitleModels(externalSubs)

	// Upsert into DB.
	upserted, upsertErr := s.upsertScannedFile(ctx, mf, previous)
	if upsertErr != nil {
		return 0, nil, fmt.Errorf("upserting file %s: %w", filePath, upsertErr)
	}
	if err := s.enqueueMetadataWork(ctx, folder, upserted); err != nil {
		return 0, nil, fmt.Errorf("enqueueing metadata work for file %s: %w", filePath, err)
	}
	if markers != nil {
		applied, markerErr := s.fileRepo.UpsertMarkers(ctx, upserted.ID, MarkerUpdate{
			IntroStart:    markers.IntroStart,
			IntroEnd:      markers.IntroEnd,
			CreditsStart:  markers.CreditsStart,
			CreditsEnd:    markers.CreditsEnd,
			MarkersSource: models.MarkerSourceS3,
		})
		if markerErr != nil {
			return 0, nil, fmt.Errorf("upserting markers for file %s: %w", filePath, markerErr)
		}
		if !applied {
			slog.DebugContext(ctx, "scanner: skipped lower-priority s3 markers", "component", "scanner", "path", filePath, "hash", fileHash)
		}
	}

	return action, nil, nil
}

// populateScanIdentity fills mf's derived root/group/identity and
// edition/presentation columns from freshly inferred scan assignments. Every
// field it sets is derived from the file's path and sibling layout — never from
// ffprobe — so the full update path and the metadata-only update path share it.
func populateScanIdentity(
	mf *models.MediaFile,
	filePath string,
	folderType string,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	existing *scanStateFile,
) {
	identity := newScanFileIdentity(filePath, folderType, assignment, existing)
	identity.populate(mf, groupAssignment)
}

// scanFileIdentity holds the name-derived values shared by the scan-state
// comparison and any later write for this file.
type scanFileIdentity struct {
	filePath, folderType, libraryRootPath string
	rootPath                              string
	variant                               *naming.VariantHints
	filename                              *naming.FilenameHints
}

func newScanFileIdentity(filePath, folderType string, assignment fileRootAssignment, existing *scanStateFile) scanFileIdentity {
	identity := scanFileIdentity{
		filePath: filePath, folderType: folderType, libraryRootPath: assignment.LibraryRootPath,
		rootPath: assignment.RootPath,
	}
	if identity.rootPath == "" {
		if root, ok := naming.DetectCanonicalRoot(filePath, folderType, assignment.LibraryRootPath); ok {
			identity.rootPath = root.RootPath
		}
	}
	if existing != nil && existing.EditionSource == editionSourceImport && existing.EditionKey != "" {
		identity.variant = &naming.VariantHints{
			EditionRaw:            existing.EditionRaw,
			EditionKey:            existing.EditionKey,
			EditionSource:         existing.EditionSource,
			EditionConfidence:     existing.EditionConfidence,
			PresentationKind:      existing.PresentationKind,
			PresentationGroupKey:  existing.PresentationGroupKey,
			PresentationPartIndex: existing.PresentationPartIndex,
			MultiEpisodeStart:     existing.MultiEpisodeStart,
			MultiEpisodeEnd:       existing.MultiEpisodeEnd,
		}
	} else {
		identity.variant = naming.ParseVariantHints(filePath, folderType, assignment.LibraryRootPath)
	}
	return identity
}

func (identity *scanFileIdentity) populate(mf *models.MediaFile, groupAssignment fileGroupAssignment) {
	if identity.rootPath != "" {
		mf.CanonicalRootPath = filepath.Clean(identity.rootPath)
	}
	mf.ObservedRootPath = filepath.Clean(groupAssignment.ObservedRootPath)
	mf.ContentGroupKey = groupAssignment.ContentGroupKey
	mf.GroupKeyVersion = groupAssignment.GroupKeyVersion
	mf.BaseTitle = groupAssignment.BaseTitle
	mf.BaseYear = groupAssignment.BaseYear
	mf.BaseType = groupAssignment.BaseType
	mf.IdentityConfidence = groupAssignment.Confidence
	mf.IdentityJSON = append([]byte(nil), groupAssignment.EvidenceJSON...)
	if !librarykind.IsMovie(identity.folderType) {
		if identity.filename == nil {
			identity.filename = naming.ParseFilename(identity.filePath, identity.folderType, identity.libraryRootPath)
		}
		if filename := identity.filename; filename != nil && filename.Type == seriesBaseType && filename.EpisodeNum > 0 {
			mf.SeasonNumber = filename.SeasonNum
			mf.EpisodeNumber = filename.EpisodeNum
		}
	}
	variantHints := identity.variant
	if variantHints != nil {
		mf.EditionRaw = variantHints.EditionRaw
		mf.EditionKey = variantHints.EditionKey
		mf.EditionConfidence = variantHints.EditionConfidence
		mf.EditionSource = variantHints.EditionSource
		mf.PresentationKind = variantHints.PresentationKind
		mf.PresentationGroupKey = variantHints.PresentationGroupKey
		mf.PresentationPartIndex = variantHints.PresentationPartIndex
		mf.MultiEpisodeStart = variantHints.MultiEpisodeStart
		mf.MultiEpisodeEnd = variantHints.MultiEpisodeEnd
	}
}

// identityOnlyUpdateReasons reports whether every update reason is a pure
// identity/grouping reclassification (root or content-group-key reassignment)
// that can be persisted without re-probing the media bytes. Any other reason —
// size/mtime change, a reappeared file, missing-probe repair, or a subtitle
// sidecar change — needs the full update path that re-reads the file. Returns
// false for an empty slice (nothing to update).
func identityOnlyUpdateReasons(reasons []string) bool {
	if len(reasons) == 0 {
		return false
	}
	for _, reason := range reasons {
		switch reason {
		case "group_assignment_changed", "root_assignment_changed":
		default:
			return false
		}
	}
	return true
}

// identityOnlyFastPathEligible reports whether an existing row may take the
// metadata-only update path (UpdateIdentity, no probe) for the given reasons.
// Beyond the reasons being pure identity/grouping reassignments, the row
// itself must not need the full path's side effects:
//
//   - A row still linked as an extra is being reclassified as primary content
//     (extras never reach processFile); only the full upsert clears the extra
//     linkage so the file can re-enter matching.
//   - A row without an OSHash needs the full path once — it backfills the hash
//     and fetches the hash-keyed S3 intro/credits markers, which no later scan
//     reason would ever repair.
func identityOnlyFastPathEligible(existing *scanStateFile, reasons []string) bool {
	return identityOnlyUpdateReasons(reasons) &&
		existing.ExtraID == "" &&
		existing.FileHash != ""
}

// scanStateUpdateReasons lists why a scan must write an existing file's row.
// The file's content counts as changed only when its size or modification
// time differs from the row's. A replacement with the same size and mtime
// (a copy tool that preserves mtime, or a filesystem whose coarse timestamps
// hide the rewrite) keeps the old probe data, markers and trickplay until one
// of them changes; touching the file is the remedy. That limit is accepted:
// inode numbers are not stable on SMB, FUSE and mergerfs mounts, so comparing
// them would re-probe whole libraries after a remount; ctime also changes with
// permissions and ownership; and hashing even part of each file would read
// every unchanged file on every scan, which the stable-file skip exists to
// avoid.
func scanStateUpdateReasons(
	existing *scanStateFile,
	fileSize int64,
	fileModifiedAt time.Time,
	currentExternalSubtitlePaths []string,
	externalSubtitlesChecked bool,
	identity scanFileIdentity,
	groupAssignment fileGroupAssignment,
	canRepairProbe bool,
) []string {
	if existing == nil {
		return nil
	}

	reasons := make([]string, 0, 7)
	if existing.FileSize != fileSize {
		reasons = append(reasons, "size_changed")
	}
	if !sameFileModifiedAt(existing.FileModifiedAt, fileModifiedAt) {
		reasons = append(reasons, "mtime_changed")
	}
	if existing.MissingSince != nil {
		reasons = append(reasons, "was_missing")
	}
	if scanStateNeedsProbeRepair(existing, fileSize, fileModifiedAt, canRepairProbe) {
		reasons = append(reasons, "probe_repair")
	}
	if externalSubtitlesChecked {
		if !sameStringSet(existing.ExternalSubtitlePaths, currentExternalSubtitlePaths) {
			reasons = append(reasons, "external_subtitle_changed")
		}
	} else if hasMissingExternalSubtitlePath(existing.ExternalSubtitlePaths) {
		reasons = append(reasons, "external_subtitle_missing")
	}
	if existing.transferFrom != 0 || scanStateRootAssignmentChanged(existing, identity) {
		reasons = append(reasons, "root_assignment_changed")
	}
	if scanStateGroupAssignmentChanged(existing, groupAssignment) {
		reasons = append(reasons, "group_assignment_changed")
	}
	return reasons
}

func externalSubtitleInfoPaths(subtitles []ExternalSubtitleInfo) []string {
	paths := make([]string, 0, len(subtitles))
	for _, subtitle := range subtitles {
		path := strings.TrimSpace(subtitle.Path)
		if path == "" {
			continue
		}
		paths = append(paths, filepath.Clean(path))
	}
	return paths
}

func sameStringSet(left, right []string) bool {
	seen := make(map[string]int, len(left))
	for _, value := range left {
		value = filepath.Clean(strings.TrimSpace(value))
		if value == "." || value == "" {
			continue
		}
		seen[value]++
	}
	for _, value := range right {
		value = filepath.Clean(strings.TrimSpace(value))
		if value == "." || value == "" {
			continue
		}
		if seen[value] == 0 {
			return false
		}
		seen[value]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}

func hasMissingExternalSubtitlePath(paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if sidecarConfirmedGone(path) {
			return true
		}
	}
	return false
}

// sidecarConfirmedGone reports that a stored sidecar no longer exists. Any
// other stat failure leaves it unconfirmed.
func sidecarConfirmedGone(path string) bool {
	_, err := fspath.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func shouldSkipStableConfirmedScanState(
	existing *scanStateFile,
	itemStatus string,
	fileSize int64,
	fileModifiedAt time.Time,
	updateReasons []string,
	canRepairProbe bool,
) bool {
	if existing == nil || existing.ContentID == "" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(itemStatus), "matched") {
		return false
	}
	if existing.FileSize != fileSize {
		return false
	}
	if !sameFileModifiedAt(existing.FileModifiedAt, fileModifiedAt) {
		return false
	}
	if existing.MissingSince != nil {
		return false
	}
	if scanStateNeedsProbeRepair(existing, fileSize, fileModifiedAt, canRepairProbe) {
		return false
	}
	if len(updateReasons) > 0 {
		return false
	}
	return true
}

func scannerUpdateReasons(
	existing *models.MediaFile,
	fileSize int64,
	fileModifiedAt time.Time,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	libraryType string,
	canRepairProbe bool,
) []string {
	if existing == nil {
		return nil
	}

	reasons := make([]string, 0, 6)
	if existing.FileSize != fileSize {
		reasons = append(reasons, "size_changed")
	}
	if !sameFileModifiedAt(existing.FileModifiedAt, fileModifiedAt) {
		reasons = append(reasons, "mtime_changed")
	}
	if existing.MissingSince != nil {
		reasons = append(reasons, "was_missing")
	}
	if canRepairProbe && NeedsCriticalProbeRepair(existing) {
		reasons = append(reasons, "probe_repair")
	}
	if rootAssignmentChanged(existing, assignment, libraryType) {
		reasons = append(reasons, "root_assignment_changed")
	}
	if groupAssignmentChanged(existing, groupAssignment) {
		reasons = append(reasons, "group_assignment_changed")
	}
	return reasons
}

func shouldSkipStableConfirmedFile(
	existing *models.MediaFile,
	itemStatus string,
	fileSize int64,
	fileModifiedAt time.Time,
	updateReasons []string,
	canRepairProbe bool,
) bool {
	if existing == nil || existing.ContentID == "" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(itemStatus), "matched") {
		return false
	}
	if existing.FileSize != fileSize {
		return false
	}
	if !sameFileModifiedAt(existing.FileModifiedAt, fileModifiedAt) {
		return false
	}
	if existing.MissingSince != nil {
		return false
	}
	if canRepairProbe && NeedsCriticalProbeRepair(existing) {
		return false
	}
	if len(updateReasons) > 0 {
		return false
	}
	return true
}

func sameFileModifiedAt(existing *time.Time, current time.Time) bool {
	if existing == nil {
		return false
	}
	return normalizeFileModifiedAt(*existing).Equal(normalizeFileModifiedAt(current))
}

func normalizeFileModifiedAt(ts time.Time) time.Time {
	return models.NormalizeFileModifiedAt(ts)
}

// scanStateNeedsProbeRepair reports whether a scan should probe an unchanged
// file again to fill in playback-critical metadata. ffprobe has already
// rejected a file marked probe_failed_at that never probed successfully, and
// the mark only stands while its size and modification time are the ones that
// were probed, so probing the same bytes again would only fail again. Changed
// bytes drop the mark and are probed as usual. Playback still probes a marked
// file when it is played.
func scanStateNeedsProbeRepair(existing *scanStateFile, fileSize int64, fileModifiedAt time.Time, canRepairProbe bool) bool {
	if !canRepairProbe || probeRejectionStands(existing, fileSize, fileModifiedAt) {
		return false
	}
	return needsCriticalProbeRepairScanState(existing)
}

// probeRejectionStands reports that ffprobe rejected the bytes the row still
// describes: it is marked probe_failed_at, never probed successfully, and its
// size and modification time match the file on disk.
func probeRejectionStands(existing *scanStateFile, fileSize int64, fileModifiedAt time.Time) bool {
	return existing != nil && existing.ProbeFailedAt != nil && existing.ProbeUpdatedAt == nil &&
		existing.FileSize == fileSize && sameFileModifiedAt(existing.FileModifiedAt, fileModifiedAt)
}

func needsCriticalProbeRepairScanState(file *scanStateFile) bool {
	if file == nil {
		return true
	}
	if file.DVProvenanceCurrent != nil && !*file.DVProvenanceCurrent {
		return true
	}
	if strings.TrimSpace(file.ProbeSource) == "" || file.ProbeUpdatedAt == nil {
		return true
	}
	if file.Duration <= 0 {
		return true
	}
	if legacyDurationRepairNeeded(file.Duration, file.FileSize, file.HasVideoTracks, file.ProbeUpdatedAt) {
		return true
	}
	if strings.TrimSpace(file.Container) == "" {
		return true
	}
	probeFacts := models.AudioOnlyProbeFacts{
		BaseType:               file.BaseType,
		CodecVideo:             file.CodecVideo,
		CodecAudio:             file.CodecAudio,
		HasVideoTracks:         file.HasVideoTracks,
		HasAudioTracks:         file.HasAudioTracks,
		HasNonImageVideoTracks: file.HasNonImageVideoTracks,
	}
	if probeFacts.HasLegacyAttachedPictureVideo() {
		return true
	}
	hasVideo := strings.TrimSpace(file.CodecVideo) != "" || file.HasVideoTracks
	hasAudio := strings.TrimSpace(file.CodecAudio) != "" || file.HasAudioTracks
	if !hasVideo && !hasAudio {
		return true
	}
	if hasVideo && (strings.TrimSpace(file.CodecVideo) == "" || strings.TrimSpace(file.Resolution) == "" || !file.HasVideoTracks) {
		return true
	}
	if hasAudio && (strings.TrimSpace(file.CodecAudio) == "" || !file.HasAudioTracks) {
		return true
	}
	if !hasVideo && hasAudio && !probeFacts.IsAudioOnly() {
		return true
	}
	if !file.HasChapters {
		return true
	}
	return false
}

// shouldPreserveExistingProbeAfterProbeFailure reports whether a failed probe
// must leave the row's stored probe metadata alone: the scan was there to
// repair it, alongside at most identity and subtitle changes. A standing
// rejection skips the repair reason but is the same case.
func shouldPreserveExistingProbeAfterProbeFailure(updateReasons []string, probe *ProbeData, rejectionStands bool) bool {
	if probe != nil || len(updateReasons) == 0 {
		return false
	}
	foundRepair := rejectionStands
	for _, reason := range updateReasons {
		switch reason {
		case "probe_repair":
			foundRepair = true
		case "group_assignment_changed", "root_assignment_changed", "external_subtitle_changed", "external_subtitle_missing":
		default:
			return false
		}
	}
	return foundRepair
}

// keepUnlistedSidecars merges the sidecars a failed listing found into the
// stored ones. A stored sidecar the listing did not return is kept unless it
// is confirmed gone; one the listing found takes its freshly parsed form.
func keepUnlistedSidecars(stored, found []models.ExternalSubtitle) []models.ExternalSubtitle {
	foundByPath := make(map[string]models.ExternalSubtitle, len(found))
	for _, sub := range found {
		foundByPath[filepath.Clean(sub.Path)] = sub
	}
	result := make([]models.ExternalSubtitle, 0, len(stored)+len(found))
	for _, sub := range stored {
		path := filepath.Clean(sub.Path)
		if fresh, ok := foundByPath[path]; ok {
			result = append(result, fresh)
			delete(foundByPath, path)
			continue
		}
		if sidecarConfirmedGone(sub.Path) {
			continue
		}
		result = append(result, sub)
	}
	for _, sub := range found {
		if _, ok := foundByPath[filepath.Clean(sub.Path)]; ok {
			result = append(result, sub)
		}
	}
	return result
}

func externalSubtitleModels(externalSubs []ExternalSubtitleInfo) []models.ExternalSubtitle {
	result := make([]models.ExternalSubtitle, len(externalSubs))
	for i, es := range externalSubs {
		result[i] = models.ExternalSubtitle{
			Path: es.Path, Language: es.Language, Format: es.Format,
			Title: es.Title, Forced: es.Forced, HearingImpaired: es.HearingImpaired,
		}
	}
	return result
}

func persistIdentityUpdate(
	file *models.MediaFile,
	update func(models.MediaFile) (int, error),
	enqueue func(*models.MediaFile) error,
) (bool, error) {
	id, err := update(*file)
	if errors.Is(err, ErrFileNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	file.ID = id
	if err := enqueue(file); err != nil {
		return true, err
	}
	return true, nil
}

func (s *Scanner) enqueueMetadataWork(ctx context.Context, folder *models.MediaFolder, file *models.MediaFile) error {
	if s == nil || s.metadataQueue == nil || folder == nil || file == nil {
		return nil
	}

	switch strings.ToLower(strings.TrimSpace(folder.Type)) {
	case "movie", "movies":
		if err := s.metadataQueue.EnqueueMovieFile(ctx, file.ID); err != nil {
			return err
		}
		slog.DebugContext(ctx, "metadata queue: movie file enqueued", "component", "scanner",
			"folder_id", folder.ID,
			"file_id", file.ID,
			"path", file.FilePath,
		)
	case "series", "tv", "show", "tvshows":
		if strings.TrimSpace(file.ObservedRootPath) == "" {
			return nil
		}
		if dirty, ok := ctx.Value(seriesQueueBatchKey{}).(*atomic.Bool); ok {
			dirty.Store(true)
			return nil
		}
		if err := s.metadataQueue.EnqueueSeriesRoot(ctx, folder.ID, file.ObservedRootPath); err != nil {
			return err
		}
		slog.DebugContext(ctx, "metadata queue: series root touched", "component", "scanner",
			"folder_id", folder.ID,
			"observed_root_path", file.ObservedRootPath,
			"file_id", file.ID,
		)
	}

	return nil
}

// reconcileScannedGroups makes the stored group snapshots match what this scan
// inferred, one Reconcile per table. A non-empty writeScope limits the write to
// the rows at or under it; empty writes every row the scan inferred. A non-empty
// pruneScope also deletes the stored rows at or under it that the scan did not
// see. Callers pass an empty pruneScope when the walk could not read part of the
// tree: the observed set is then a lower bound, and pruning against it drops
// snapshots for media that is still there.
// A subtree scan passes its scope as writeScope, whether or not its walk was
// complete: it infers a group above the scope from the walked files only, and
// writing that row would replace its file count with a partial one. Full scans
// pass no scope. Single-file scans use seedFileSnapshots instead.
func (s *Scanner) reconcileScannedGroups(
	ctx context.Context,
	folderID int,
	writeScope string,
	pruneScope string,
	groups groupInferenceResult,
) error {
	if s == nil {
		return nil
	}
	scanned, locations, groupLocations := groups.ScannedGroups, groups.Locations, groups.GroupLocations
	if writeScope != "" {
		scanned = rowsWithinScope(scanned, writeScope, scannedGroupSnapshot.scopePath)
		locations = rowsWithinScope(locations, writeScope, observedLocationSnapshot.scopePath)
		groupLocations = rowsWithinScope(groupLocations, writeScope, groupLocationSnapshot.scopePath)
	}
	if s.groupSnapshotRepo != nil {
		if err := s.groupSnapshotRepo.Reconcile(ctx, folderID, scanned, pruneScope); err != nil {
			return err
		}
	}
	if s.locationRepo != nil {
		if err := s.locationRepo.Reconcile(ctx, folderID, locations, pruneScope); err != nil {
			return err
		}
	}
	if s.groupLocationRepo != nil {
		if err := s.groupLocationRepo.Reconcile(ctx, folderID, groupLocations, pruneScope); err != nil {
			return err
		}
	}
	return nil
}

// reconcileScannedRoots writes the root snapshots this scan observed that differ
// from the stored ones. It never deletes: the one root prune is the healthy
// full-scan DeleteMissingByFolder. A non-empty scope limits the write to the
// roots at or under it. Every subtree scan passes its scope, whether or not its
// walk was complete: it infers the root above the scope from the walked files
// only, and writing that row would replace its file count with a partial one.
// A full library scan walked every file of each root it infers, including one
// promoted above the configured library folder, so it passes no scope.
func (s *Scanner) reconcileScannedRoots(
	ctx context.Context,
	folderID int,
	scope string,
	roots []models.ScannedMediaRoot,
) error {
	if s == nil || s.rootSnapshotRepo == nil {
		return nil
	}
	if scope != "" {
		roots = rowsWithinScope(roots, scope, scannedRootSnapshot.scopePath)
	}
	return s.rootSnapshotRepo.Reconcile(ctx, folderID, roots)
}

func (s *Scanner) loadRootOverrides(
	ctx context.Context,
	folderID int,
	scopeRoots []string,
) (map[string]models.MediaRootOverride, error) {
	overridesByRoot := map[string]models.MediaRootOverride{}
	if s == nil || s.rootOverrideRepo == nil || folderID <= 0 {
		return overridesByRoot, nil
	}

	overrides, err := s.rootOverrideRepo.ListByFolder(ctx, folderID)
	if err != nil {
		return nil, err
	}

	for _, override := range overrides {
		if len(scopeRoots) > 0 && !pathWithinAnyRoot(override.RootPath, scopeRoots) {
			continue
		}
		overridesByRoot[filepath.Clean(override.RootPath)] = override
	}
	return overridesByRoot, nil
}

func (s *Scanner) loadIdentityOverrides(
	ctx context.Context,
	folderID int,
) (*identityOverrideSet, error) {
	if s == nil || s.identityOverrideRepo == nil || folderID <= 0 {
		return nil, nil
	}
	overrides, err := s.identityOverrideRepo.ListByFolder(ctx, folderID)
	if err != nil {
		return nil, err
	}
	return newIdentityOverrideSet(overrides), nil
}

func (s *Scanner) loadGroupOverrides(
	ctx context.Context,
	folderID int,
) (map[string]models.MediaGroupOverride, error) {
	overridesByKey := map[string]models.MediaGroupOverride{}
	if s == nil || s.groupOverrideRepo == nil || folderID <= 0 {
		return overridesByKey, nil
	}

	overrides, err := s.groupOverrideRepo.ListByFolder(ctx, folderID)
	if err != nil {
		return nil, err
	}
	for _, override := range overrides {
		overridesByKey[groupOverrideKey(override.GroupKeyVersion, override.ContentGroupKey)] = override
	}
	return overridesByKey, nil
}

func (s *Scanner) logRootInferenceDisagreements(assignments map[string]fileRootAssignment) {
	for _, assignment := range assignments {
		if assignment.LegacyRootPath == "" {
			continue
		}
		if assignment.LegacyRootPath == assignment.RootPath && assignment.LegacyType == assignment.InferredType {
			continue
		}
		slog.Info("scanner: root inference disagreement",
			"file_path", assignment.FilePath,
			"legacy_root_path", assignment.LegacyRootPath,
			"inferred_root_path", assignment.RootPath,
			"legacy_type", assignment.LegacyType,
			"inferred_type", assignment.InferredType,
			"wrapper_collapsed", assignment.WrapperCollapsed,
			"promoted_ancestor", assignment.PromotedAncestor,
		)
	}
}

func scanStateRootAssignmentChanged(existing *scanStateFile, identity scanFileIdentity) bool {
	if existing == nil || filepath.Clean(existing.CanonicalRootPath) != filepath.Clean(identity.rootPath) {
		return true
	}
	hints := identity.variant
	if hints == nil {
		hints = &naming.VariantHints{}
	}
	if existing.EditionRaw != hints.EditionRaw ||
		existing.EditionKey != hints.EditionKey ||
		existing.EditionSource != hints.EditionSource ||
		existing.PresentationKind != hints.PresentationKind ||
		existing.PresentationGroupKey != hints.PresentationGroupKey ||
		existing.PresentationPartIndex != hints.PresentationPartIndex ||
		existing.MultiEpisodeStart != hints.MultiEpisodeStart ||
		existing.MultiEpisodeEnd != hints.MultiEpisodeEnd {
		return true
	}
	switch {
	case existing.EditionConfidence == nil && hints.EditionConfidence == nil:
		return false
	case existing.EditionConfidence == nil || hints.EditionConfidence == nil:
		return true
	default:
		return *existing.EditionConfidence != *hints.EditionConfidence
	}
}

func scanStateGroupAssignmentChanged(existing *scanStateFile, assignment fileGroupAssignment) bool {
	if existing == nil {
		return true
	}
	if filepath.Clean(existing.ObservedRootPath) != filepath.Clean(assignment.ObservedRootPath) {
		return true
	}
	if existing.ContentGroupKey != assignment.ContentGroupKey ||
		existing.GroupKeyVersion != assignment.GroupKeyVersion ||
		existing.BaseTitle != assignment.BaseTitle ||
		existing.BaseYear != assignment.BaseYear ||
		existing.BaseType != assignment.BaseType ||
		existing.IdentityConfidence != assignment.Confidence {
		return true
	}
	return !identityEvidenceEqual(existing.IdentityJSON, assignment.EvidenceJSON)
}

func rootAssignmentChanged(existing *models.MediaFile, assignment fileRootAssignment, libraryType string) bool {
	if existing == nil {
		return true
	}
	expectedRoot := assignment.RootPath
	if expectedRoot == "" {
		if root, ok := naming.DetectCanonicalRoot(existing.FilePath, libraryType, assignment.LibraryRootPath); ok {
			expectedRoot = filepath.Clean(root.RootPath)
		}
	}
	if filepath.Clean(existing.CanonicalRootPath) != filepath.Clean(expectedRoot) {
		return true
	}

	hints := naming.ParseVariantHints(existing.FilePath, libraryType, assignment.LibraryRootPath)
	if existing.EditionSource == editionSourceImport && existing.EditionKey != "" {
		hints = &naming.VariantHints{
			EditionRaw:            existing.EditionRaw,
			EditionKey:            existing.EditionKey,
			EditionSource:         existing.EditionSource,
			EditionConfidence:     existing.EditionConfidence,
			PresentationKind:      existing.PresentationKind,
			PresentationGroupKey:  existing.PresentationGroupKey,
			PresentationPartIndex: existing.PresentationPartIndex,
			MultiEpisodeStart:     existing.MultiEpisodeStart,
			MultiEpisodeEnd:       existing.MultiEpisodeEnd,
		}
	}
	if hints == nil {
		hints = &naming.VariantHints{}
	}
	if existing.EditionRaw != hints.EditionRaw ||
		existing.EditionKey != hints.EditionKey ||
		existing.EditionSource != hints.EditionSource ||
		existing.PresentationKind != hints.PresentationKind ||
		existing.PresentationGroupKey != hints.PresentationGroupKey ||
		existing.PresentationPartIndex != hints.PresentationPartIndex ||
		existing.MultiEpisodeStart != hints.MultiEpisodeStart ||
		existing.MultiEpisodeEnd != hints.MultiEpisodeEnd {
		return true
	}
	switch {
	case existing.EditionConfidence == nil && hints.EditionConfidence == nil:
		return false
	case existing.EditionConfidence == nil || hints.EditionConfidence == nil:
		return true
	default:
		return *existing.EditionConfidence != *hints.EditionConfidence
	}
}

func groupAssignmentChanged(existing *models.MediaFile, assignment fileGroupAssignment) bool {
	if existing == nil {
		return true
	}
	if filepath.Clean(existing.ObservedRootPath) != filepath.Clean(assignment.ObservedRootPath) {
		return true
	}
	if existing.ContentGroupKey != assignment.ContentGroupKey ||
		existing.GroupKeyVersion != assignment.GroupKeyVersion ||
		existing.BaseTitle != assignment.BaseTitle ||
		existing.BaseYear != assignment.BaseYear ||
		existing.BaseType != assignment.BaseType ||
		existing.IdentityConfidence != assignment.Confidence {
		return true
	}
	return !identityEvidenceEqual(existing.IdentityJSON, assignment.EvidenceJSON)
}

func identityEvidenceEqual(existing, expected []byte) bool {
	if bytes.Equal(existing, expected) {
		return true
	}
	if len(bytes.TrimSpace(existing)) == 0 || len(bytes.TrimSpace(expected)) == 0 {
		return len(bytes.TrimSpace(existing)) == 0 && len(bytes.TrimSpace(expected)) == 0
	}

	var existingValue any
	if err := json.Unmarshal(existing, &existingValue); err != nil {
		return false
	}
	var expectedValue any
	if err := json.Unmarshal(expected, &expectedValue); err != nil {
		return false
	}

	return reflect.DeepEqual(existingValue, expectedValue)
}

// applyProbeData copies normalized probe facts onto a media file.
func applyProbeData(mf *models.MediaFile, probe *ProbeData, probeSource string) {
	mf.CodecVideo = probe.CodecVideo
	mf.CodecAudio = probe.CodecAudio
	mf.Resolution = probe.Resolution
	mf.AudioChannels = probe.AudioChannels
	mf.HDR = probe.HDR
	mf.Container = probe.Container
	mf.Duration = probe.Duration
	mf.PreciseDuration = probe.PreciseDuration
	mf.AudioDetails = probe.AudioDetails
	mf.Bitrate = probe.Bitrate
	mf.ProbeSource = probeSource

	now := time.Now().UTC()
	mf.ProbeUpdatedAt = &now
	mf.ProbeFailedAt = nil

	videoTracks := make([]models.VideoTrack, len(probe.VideoTracks))
	for i, vt := range probe.VideoTracks {
		videoTracks[i] = models.VideoTrack{
			Title:               vt.Title,
			Codec:               vt.Codec,
			DolbyVision:         vt.DolbyVision,
			DVProfile:           vt.DVProfile,
			DVLevel:             vt.DVLevel,
			DVBLCompatID:        vt.DVBLCompatID,
			DVConfigPresent:     vt.DVConfigPresent,
			DVBLCompatIDPresent: vt.DVBLCompatIDPresent,
			DVBLPresent:         vt.DVBLPresent,
			DVRPUPresent:        vt.DVRPUPresent,
			DVELPresent:         vt.DVELPresent,
			DVEnhancementLayer:  vt.DVEnhancementLayer,
			HDR10Plus:           vt.HDR10Plus,
			Profile:             vt.Profile,
			Level:               vt.Level,
			Width:               vt.Width,
			Height:              vt.Height,
			AspectRatio:         vt.AspectRatio,
			Interlaced:          vt.Interlaced,
			FrameRate:           vt.FrameRate,
			Bitrate:             vt.Bitrate,
			VideoRange:          vt.VideoRange,
			VideoRangeType:      vt.VideoRangeType,
			ColorRange:          vt.ColorRange,
			FrameColorRange:     vt.FrameColorRange,
			ColorPrimaries:      vt.ColorPrimaries,
			ColorSpace:          vt.ColorSpace,
			ColorTransfer:       vt.ColorTransfer,
			BitDepth:            vt.BitDepth,
			PixelFormat:         vt.PixelFormat,
			ReferenceFrames:     vt.ReferenceFrames,
			HDR10PlusUnchecked:  vt.HDR10PlusUnchecked,
		}
	}
	mf.VideoTracks = videoTracks

	audioTracks := make([]models.AudioTrack, len(probe.AudioTracks))
	for i, at := range probe.AudioTracks {
		audioTracks[i] = models.AudioTrack{
			Title:         at.Title,
			EmbeddedTitle: at.EmbeddedTitle,
			Language:      at.Language,
			Codec:         at.Codec,
			Profile:       at.Profile,
			Layout:        at.Layout,
			Channels:      at.Channels,
			Bitrate:       at.Bitrate,
			SampleRate:    at.SampleRate,
			BitDepth:      at.BitDepth,
			Default:       at.Default,
		}
	}
	mf.AudioTracks = audioTracks

	subtitleTracks := make([]models.SubtitleTrack, len(probe.SubtitleTracks))
	for i, st := range probe.SubtitleTracks {
		subtitleTracks[i] = models.SubtitleTrack{
			ContainerTrackID: st.ContainerTrackID,
			Index:            st.Index,
			Language:         st.Language,
			Codec:            st.Codec,
			Title:            st.Title,
			EmbeddedTitle:    st.EmbeddedTitle,
			Resolution:       st.Resolution,
			Forced:           st.Forced,
			Default:          st.Default,
			HearingImpaired:  st.HearingImpaired,
			IndexOnly:        st.IndexOnly,
		}
	}
	mf.SubtitleTracks = subtitleTracks

	chapters := make([]models.MediaChapter, len(probe.Chapters))
	for i, chapter := range probe.Chapters {
		chapters[i] = models.MediaChapter{
			Index:        chapter.Index,
			Title:        chapter.Title,
			StartSeconds: chapter.StartSeconds,
			EndSeconds:   chapter.EndSeconds,
			Source:       chapter.Source,
		}
	}
	mf.Chapters = chapters
}

// gatherHints computes the OSHash for a media file.
func (s *Scanner) gatherHints(filePath string) FileHints {
	hints := FileHints{}
	hash, err := ComputeOSHash(filePath)
	if err != nil {
		slog.Warn("scanner: OSHash computation failed", "path", filePath, "error", err)
	} else {
		hints.FileHash = hash
	}
	return hints
}

// probeSourceLocal is the media_files.probe_source of a probe this node ran.
const probeSourceLocal = "local"

// probeFile attempts to get probe data by running local ffprobe. rejected
// reports that ffprobe ran and refused the file (see IsProbeRejection), as
// opposed to no probe having run or one failing for reasons unrelated to the
// file. marked reports that the stored row's damaged mark still stands for
// these bytes (probeRejectionStands); see markedProbeLimits.
func (s *Scanner) probeFile(ctx context.Context, filePath string, marked bool) (probe *ProbeData, probeSource string, rejected bool) {
	probeSource = probeSourceLocal
	if s.ffprobePath == "" {
		return nil, probeSource, false
	}
	limits := defaultProbeLimits
	if marked {
		limits = markedProbeLimits(limits)
	}
	probe, err := probeFileWithin(ctx, s.ffprobePath, filePath, limits)
	if err != nil {
		slog.WarnContext(ctx, "scanner: ffprobe failed", "component", "scanner", "path", filePath, "error", err)
		return nil, probeSource, IsProbeRejection(ctx, filePath, err)
	}
	return probe, probeSource, false
}

// keepStoredHDR10PlusStatus keeps the HDR10+ status already recorded for an
// unchanged file whose first-frame read failed in this rescan, as playback's
// probe repair does, so a transient failure does not drop a status that was
// read. The stored row is read only on that failure path.
func (s *Scanner) keepStoredHDR10PlusStatus(ctx context.Context, existing *scanStateFile, mf *models.MediaFile) {
	if existing == nil || len(mf.VideoTracks) == 0 || !mf.VideoTracks[0].HDR10PlusUnchecked {
		return
	}
	// A changed file's old status no longer describes it.
	if existing.FileSize != mf.FileSize || mf.FileModifiedAt == nil || !sameFileModifiedAt(existing.FileModifiedAt, *mf.FileModifiedAt) {
		return
	}
	stored, err := s.fileRepo.GetByID(ctx, existing.ID)
	if err != nil {
		slog.DebugContext(ctx, "scanner: could not read the stored HDR10+ status",
			"component", "scanner", "file_id", existing.ID, "error", err)
		return
	}
	carryCheckedHDR10Plus(stored.VideoTracks, mf.VideoTracks)
}

// markProbeRejected records on a media file being written that ffprobe
// refused it. applyProbeData clears the mark when a later probe succeeds.
func markProbeRejected(mf *models.MediaFile) {
	now := time.Now().UTC()
	mf.ProbeFailedAt = &now
}

// fetchMarkers reads intro/credits markers for the given file hash from
// artwork storage, where an external process may have placed them under
// markers/{hash}.json.
func (s *Scanner) fetchMarkers(ctx context.Context, fileHash string) *IntroCreditsMarkers {
	if fileHash == "" || s.artworkStore == nil {
		return nil
	}
	if s.markerPrefixEmpty(ctx) {
		return nil
	}

	key := fmt.Sprintf("markers/%s.json", fileHash)
	reader, _, err := s.artworkStore.Get(ctx, key)
	if err != nil {
		// Not found is expected; don't log it.
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(reader, 1<<20))
	_ = reader.Close()
	if err != nil {
		return nil
	}

	var markers IntroCreditsMarkers
	if err := json.Unmarshal(data, &markers); err != nil {
		slog.WarnContext(ctx, "scanner: markers JSON parse failed", "component", "scanner",
			"hash", fileHash,
			"error", err,
		)
		return nil
	}

	return &markers
}

// markerPrefixCheckTTL is how long one LIST of markers/ answers for every
// file this scanner reads markers for.
const markerPrefixCheckTTL = time.Minute

// markerPrefixListTimeout bounds the LIST. A LIST that runs longer counts as
// failed, so a slow or unresponsive store costs each worker at most this long
// once per markerPrefixCheckTTL before reads fall back to the per-file GET.
const markerPrefixListTimeout = 5 * time.Second

// markerPrefixCache remembers whether markers/ held any object at the last
// check.
type markerPrefixCache struct {
	mu         sync.Mutex
	checkedAt  time.Time
	empty      bool
	listFailed bool
	// checking is closed when the LIST in flight finishes; nil when none runs.
	checking chan struct{}
	// listTimeout overrides markerPrefixListTimeout when set (tests).
	listTimeout time.Duration
}

func (c *markerPrefixCache) freshLocked(now time.Time) bool {
	return !c.checkedAt.IsZero() && now.Sub(c.checkedAt) < markerPrefixCheckTTL
}

// markerPrefixEmpty reports whether markers/ holds no objects, so the caller
// can skip a GET that would miss. Only an optional external process writes
// markers, so most deployments have none, and on S3 the skipped GET is a
// round trip per new or changed file.
//
// One LIST answers for markerPrefixCheckTTL across concurrent scans and
// single-file ingests, and every node checks on its own. A producer's first
// marker is therefore missed only by files scanned within that window after a
// check, the same outcome as a marker written just after its file was
// scanned. A failed or timed-out LIST counts as non-empty, so reads fall back
// to the per-file GET. The LIST runs outside the lock: callers that arrive
// while it runs wait for its answer, bounded by markerPrefixListTimeout and
// their own context.
func (s *Scanner) markerPrefixEmpty(ctx context.Context) bool {
	c := &s.markerPrefix
	c.mu.Lock()
	if c.freshLocked(time.Now()) {
		empty := c.empty
		c.mu.Unlock()
		return empty
	}
	if done := c.checking; done != nil {
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		// A check abandoned by its caller's cancellation records nothing, so
		// this caller reads the file directly.
		return c.freshLocked(time.Now()) && c.empty
	}
	done := make(chan struct{})
	c.checking = done
	timeout := c.listTimeout
	c.mu.Unlock()
	if timeout <= 0 {
		timeout = markerPrefixListTimeout
	}

	startedAt := time.Now()
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	objects, _, err := s.artworkStore.List(listCtx, "markers", "", 1)
	cancel()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.checking = nil
	close(done)
	if err != nil && ctx.Err() != nil {
		return false
	}
	if err != nil {
		if c.listFailed {
			slog.DebugContext(ctx, "scanner: markers prefix check failed", "component", "scanner", "error", err)
		} else {
			slog.WarnContext(ctx, "scanner: markers prefix check failed; reading markers for every new or changed file",
				"component", "scanner", "error", err)
		}
	}
	c.listFailed = err != nil
	c.checkedAt = startedAt
	c.empty = err == nil && len(objects) == 0
	return c.empty
}

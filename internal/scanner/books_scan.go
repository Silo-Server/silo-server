package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A books library holds audiobooks, ebooks or both, in the same folders. Each
// format has its own pipeline (audiobook_scan.go, ebook_scan.go), which walks,
// indexes and cleans up only its own files. This file picks the pipelines a
// scan runs and holds what they share when it runs both. See
// docs/architecture/books-library.md.

// bookListingsMaxEntries and bookListingsMaxBytes bound the directory listings
// the audiobook walk keeps for the ebook walk of the same scan. Past them the
// ebook walk reads the remaining directories from disk.
const (
	bookListingsMaxEntries = 1 << 20
	bookListingsMaxBytes   = 64 << 20
)

// scanBooks scans roots of a books library with the pipeline of every format
// the library holds and returns one result covering them all. audiobookRoots
// and ebookRoots are the same folders, except that an audiobook scope can be
// wider (see ScanSubtree).
func (s *Scanner) scanBooks(ctx context.Context, folder *models.MediaFolder, audiobookRoots, ebookRoots []string, fullScan bool) (*ScanResult, error) {
	switch {
	case !folder.HasAudiobooks() && !folder.HasEbooks():
		return nil, fmt.Errorf("library %d holds no book format", folder.ID)
	case !folder.HasEbooks():
		result, err := s.scanAudiobookPaths(ctx, folder, audiobookRoots, fullScan, true, "", "")
		if err != nil {
			return nil, err
		}
		return result, s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
	case !folder.HasAudiobooks():
		return s.scanEbookPaths(ctx, folder, ebookRoots, fullScan)
	}

	// Both walks finish before either pipeline cleans up, because whether a
	// root is empty depends on the files of both formats. The audiobook walk
	// goes first and keeps its directory listings for the ebook walk.
	ctx = context.WithValue(ctx, walkListingsKey{}, newBookWalkListings())
	audiobooks, err := s.walkAudiobooks(ctx, folder, audiobookRoots, fullScan, true, "")
	if err != nil {
		return nil, err
	}
	ebooks, err := s.walkEbooks(ctx, folder, ebookRoots, fullScan, audiobooks)
	if err != nil {
		return nil, err
	}
	return s.finishBooks(ctx, folder, audiobooks, ebooks, fullScan)
}

// finishBooks indexes and cleans up both formats of a library once both have
// been walked.
func (s *Scanner) finishBooks(ctx context.Context, folder *models.MediaFolder, audiobooks *audiobookWalk, ebooks *ebookWalk, fullScan bool) (*ScanResult, error) {
	// The listings are not needed past the walks.
	ctx = context.WithValue(ctx, walkListingsKey{}, (*walkListings)(nil))
	ctx = context.WithValue(ctx, sharedBookScanKey{}, newSharedBookScan(audiobooks, ebooks))
	progress := newBookProgress(ctx, len(audiobooks.candidates), len(ebooks.candidates()))

	result := &ScanResult{}
	audiobookErr := s.finishAudiobookScan(progress.part(ctx, 0), folder, audiobooks, fullScan, "", result)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if audiobookErr == nil {
		audiobookErr = s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
	}
	// A format whose every file fails, as with a broken ffprobe, does not stop
	// the other. The run still fails, and carries what it changed.
	ebookErr := s.finishEbookScan(progress.part(ctx, 1), folder, ebooks, fullScan, result)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := errors.Join(audiobookErr, ebookErr); err != nil {
		return nil, &PartialBookScanError{Err: err, Result: result}
	}
	return result, nil
}

// PartialBookScanError reports a scan of a library with both book formats in
// which one failed. Result is what the scan changed all the same.
type PartialBookScanError struct {
	Err    error
	Result *ScanResult
}

func (e *PartialBookScanError) Error() string { return e.Err.Error() }
func (e *PartialBookScanError) Unwrap() error { return e.Err }

// scanBookSubtree scans one folder of a books library. The audiobook walk
// widens the scope to the folder that holds the whole book
// (audiobookScopeRoot). A file is scanned by its own format alone, an
// audiobook file through its folder.
func (s *Scanner) scanBookSubtree(ctx context.Context, folder *models.MediaFolder, subtree string) (*ScanResult, error) {
	audiobookScope := subtree
	if info, err := fspath.Stat(subtree); err == nil && !info.IsDir() {
		if SupportsEbookFile(subtree) && folder.HasEbooks() {
			return s.scanEbookPaths(ctx, folder, []string{subtree}, false)
		}
		audiobookScope = filepath.Dir(subtree)
		only := *folder
		only.BookFormats = slices.DeleteFunc(slices.Clone(folder.BookFormats), func(format string) bool {
			return format == librarykind.FormatEbook
		})
		folder = &only
	}
	audiobookRoot, err := cleanScopedAudiobookScanRoot(audiobookScope)
	if err != nil {
		return nil, err
	}
	return s.scanBooks(ctx, folder, []string{audiobookRoot}, []string{subtree}, false)
}

// scanBookFile scans one changed file of a books library. Its extension picks
// the pipeline. A file of a format the library does not hold is refused, as
// any other unsupported file is.
func (s *Scanner) scanBookFile(ctx context.Context, folder *models.MediaFolder, file string) error {
	switch {
	case SupportsAudioFile(file) && folder.HasAudiobooks():
		return s.scanAudiobookFile(ctx, folder, file)
	case SupportsEbookFile(file) && folder.HasEbooks():
		if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, file); handled {
			return err
		}
		_, err := s.scanEbookPaths(ctx, folder, []string{file}, false)
		return err
	default:
		return fmt.Errorf("file type is not scanned in this books library: %s", strings.ToLower(filepath.Ext(file)))
	}
}

func (s *Scanner) scanAudiobookFile(ctx context.Context, folder *models.MediaFolder, file string) error {
	// Widen before checking the folder exists, so a file in a deleted
	// disc folder still rebuilds its book.
	widened, _ := audiobookScopeRoot(filepath.Dir(file), folder.Paths)
	scanRoot, err := cleanScopedAudiobookScanRoot(widened)
	if err != nil {
		return err
	}
	honorIgnores, admit := audiobookFileScanIgnores(ctx, file, folder.Paths)
	gone, err := mediaFileGone(file)
	if err != nil {
		return err
	}
	var vanishedPath string
	if gone {
		info, statErr := fspath.Stat(scanRoot)
		switch {
		case statErr == nil && info.IsDir():
			// Let the book walk protect any restored sibling part before
			// using the exact-path evidence from this file scan.
			vanishedPath = file
		case statErr != nil && !errors.Is(statErr, os.ErrNotExist):
			return fmt.Errorf("stat audiobook directory %s: %w", scanRoot, statErr)
		default:
			if handled, err := s.reconcileVanishedFileIfNeeded(ctx, folder, file); err != nil {
				return err
			} else if handled {
				return s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
			}
		}
	}
	if _, err := s.scanAudiobookPaths(ctx, folder, []string{scanRoot}, false, honorIgnores, admit, vanishedPath); err != nil {
		return err
	}
	return s.syncFolderScopedAudioLibraryState(ctx, folder.ID)
}

// bookFormatOf returns the format whose pipeline scans the file, or "".
func bookFormatOf(path string) string {
	switch {
	case SupportsAudioFile(path):
		return librarykind.FormatAudiobook
	case SupportsEbookFile(path):
		return librarykind.FormatEbook
	default:
		return ""
	}
}

// isOtherBookFormatFile reports whether path is a file the pipeline of the
// given format must leave alone in a books library: it belongs to the other
// pipeline, or to nobody while its format is switched off.
func isOtherBookFormatFile(folder *models.MediaFolder, format, path string) bool {
	other := bookFormatOf(path)
	return librarykind.IsBooks(folder.Type) && other != "" && other != format
}

type sharedBookScanKey struct{}

// sharedBookScan is what the two pipelines of one scan decide together. Alone,
// a pipeline that found none of its files would take the library for an
// emptied one, and the first to clean up would use up the administrator's
// one-time confirmation.
type sharedBookScan struct {
	// roots are the walked roots that take part in cleanup, and seen the book
	// files of either format found under them.
	roots []string
	seen  map[string]bool
	// failures counts the paths either walk could not read.
	failures int

	once               sync.Once
	confirmed, blocked bool
	err                error
}

func newSharedBookScan(audiobooks *audiobookWalk, ebooks *ebookWalk) *sharedBookScan {
	shared := &sharedBookScan{seen: make(map[string]bool)}
	failed := make(map[string]bool)
	reconciled, seen, _ := splitAudiobookReconcileRoots(audiobooks.scans)
	shared.roots = reconciled
	for path := range seen {
		// The audiobook walk also records the disc folders it read.
		if SupportsAudioFile(path) {
			shared.seen[path] = true
		}
	}
	for i := range audiobooks.scans {
		for _, path := range audiobooks.scans[i].walkFailures {
			failed[path] = true
		}
		if audiobooks.scans[i].rootErr != nil {
			failed[audiobooks.scans[i].root] = true
		}
	}
	for i := range ebooks.scans {
		scan := &ebooks.scans[i]
		for _, path := range scan.files {
			shared.seen[path] = true
		}
		for _, path := range scan.walkFailures {
			failed[path] = true
		}
		if scan.rootErr != nil {
			failed[scan.root] = true
		} else if !scan.failed() && !slices.Contains(shared.roots, scan.root) {
			shared.roots = append(shared.roots, scan.root)
		}
	}
	shared.failures = len(failed)
	return shared
}

func sharedBookScanFrom(ctx context.Context) *sharedBookScan {
	shared, _ := ctx.Value(sharedBookScanKey{}).(*sharedBookScan)
	return shared
}

// bookProgress reports the two pipelines of one scan as a single count, whose
// total is known from the start.
type bookProgress struct {
	report progressReporter
	mu     sync.Mutex
	parts  [2]ProgressUpdate
}

func newBookProgress(ctx context.Context, audiobooks, ebooks int) *bookProgress {
	p := &bookProgress{}
	p.report, _ = ctx.Value(progressReporterKey{}).(progressReporter)
	p.parts[0].TotalFiles, p.parts[0].FilesDiscovered = audiobooks, audiobooks
	p.parts[1].TotalFiles, p.parts[1].FilesDiscovered = ebooks, ebooks
	return p
}

func (p *bookProgress) part(ctx context.Context, i int) context.Context {
	if p.report == nil {
		return ctx
	}
	return WithProgressReporter(ctx, func(update ProgressUpdate) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.parts[i] = update
		other := p.parts[1-i]
		update.TotalFiles += other.TotalFiles
		update.FilesDiscovered += other.FilesDiscovered
		update.FilesProcessed += other.FilesProcessed
		update.New += other.New
		update.Updated += other.Updated
		update.Unchanged += other.Unchanged
		update.Errors += other.Errors
		p.report(update)
	})
}

// newBookWalkListings holds the listings the audiobook walk passes to the
// ebook walk. The second walk visits the folders in the same order as the
// first, so evicting the oldest listing would evict exactly the next one
// needed; a full cache keeps what it has instead.
func newBookWalkListings() *walkListings {
	listings := newBoundedWalkListings(bookListingsMaxEntries, bookListingsMaxBytes)
	listings.keepOldest = true
	return listings
}

// keepBookListing keeps one directory the audiobook walk read for the ebook
// walk, without the entries that walk does not look at.
func keepBookListing(ctx context.Context, path, canonical string, entries []os.DirEntry) {
	listings := scanWalkListings(ctx)
	if listings == nil {
		return
	}
	var kept []os.DirEntry
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case entry.IsDir(), entry.Type()&fs.ModeSymlink != 0, SupportsEbookFile(name), IsBookInfoFile(name),
			name == ignoreMarkerNoMedia, name == ignoreFileName, name == siloIgnoreFileName:
			kept = append(kept, entry)
		}
	}
	listings.setPhysical(path, canonical, slices.Clip(kept))
}

// companionPDFs decides which PDFs of a library with audiobooks came with an
// audiobook, as booklets and maps do, and are not ebooks. A PDF is a companion
// when its folder is an audiobook's folder: one that holds audio itself, or
// whose disc subfolders do. So is a PDF in a disc or extras folder (Bonus,
// Extras) of such a folder. One in a folder above, an author's say, is an
// ebook.
//
// A library root is never an audiobook's folder. Loose audio files there are a
// book each, so a loose PDF is a companion only when it is named like one.
//
// Only audio the scan accepts counts: audio the ignore files leave out makes no
// audiobook, so the PDF beside it is an ebook. Only PDFs are judged: an EPUB,
// MOBI, AZW, AZW3 or FB2 file beside an audiobook is an edition of the book.
//
// A PDF in a place whose audio could not be read counts as a companion until it can.
type companionPDFs struct {
	libraryRoots map[string]bool
	folders      map[string]bool // audiobooks' folders
	loose        map[string]bool // audio files loose in a library root, by looseBookKey
	unread       map[string]bool // paths that could not be read
}

func newCompanionPDFs(libraryRoots []string, audiobooks *audiobookWalk) *companionPDFs {
	c := &companionPDFs{libraryRoots: make(map[string]bool), folders: make(map[string]bool), loose: make(map[string]bool), unread: make(map[string]bool)}
	for _, root := range libraryRoots {
		c.libraryRoots[cleanAudiobookRoot(root)] = true
	}
	if audiobooks != nil {
		for i := range audiobooks.scans {
			scan := &audiobooks.scans[i]
			for path := range scan.seenPaths {
				c.addAudio(path)
			}
			for _, path := range scan.walkFailures {
				c.unread[path] = true
				c.addAudio(path) // a loose audio file holds back only the PDF named like it
			}
			if scan.rootErr != nil {
				c.unread[scan.root] = true
			}
		}
	}
	return c
}

func isPDF(path string) bool { return strings.EqualFold(filepath.Ext(path), ".pdf") }

// looseBookKey is the path of a loose file without its extension or case.
func looseBookKey(path string) string {
	return filepath.Join(filepath.Dir(path), strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))))
}

// addAudio records the folder an accepted audio file makes an audiobook's.
func (c *companionPDFs) addAudio(path string) {
	if !SupportsAudioFile(path) {
		return // a disc folder, which the walk records too
	}
	dir := filepath.Dir(path)
	if c.libraryRoots[dir] {
		c.loose[looseBookKey(path)] = true
		return
	}
	c.folders[dir] = true
	if parent := filepath.Dir(dir); isAudiobookDiscDirName(filepath.Base(dir)) && !c.libraryRoots[parent] {
		c.folders[parent] = true
	}
}

// bookFolders lists the folders that can make a PDF in dir a companion: dir,
// and its parent when dir is a disc or extras folder.
func (c *companionPDFs) bookFolders(dir string) []string {
	parent, name := filepath.Dir(dir), filepath.Base(dir)
	if c.libraryRoots[dir] || c.libraryRoots[parent] || !isAudiobookDiscDirName(name) && !isAudiobookExtrasDirName(name) {
		return []string{dir}
	}
	return []string{dir, parent}
}

func (c *companionPDFs) matches(path string) bool {
	dir := filepath.Dir(path)
	if c.isUnread(dir) {
		return true
	}
	if c.libraryRoots[dir] {
		return c.loose[looseBookKey(path)]
	}
	return slices.ContainsFunc(c.bookFolders(dir), func(folder string) bool { return c.folders[folder] })
}

// isUnread reports whether dir or a folder above it could not be read. A library
// root has a walk of its own.
func (c *companionPDFs) isUnread(dir string) bool {
	for {
		if c.unread[dir] {
			return true
		}
		parent := filepath.Dir(dir)
		if c.libraryRoots[dir] || parent == dir {
			return false
		}
		dir = parent
	}
}

// addAudioNear reads the audio that decides the PDFs in dir, for a scan of one file.
func (c *companionPDFs) addAudioNear(dir string, libraryRoots []string) error {
	for _, folder := range c.bookFolders(dir) {
		discs, err := c.addAudioIn(folder, libraryRoots)
		if err != nil {
			return err
		}
		for _, disc := range discs {
			if _, err := c.addAudioIn(disc, libraryRoots); err != nil {
				return err
			}
		}
	}
	return nil
}

// addAudioIn records the audio files in dir that the ignore files do not leave out,
// and returns its disc folders.
func (c *companionPDFs) addAudioIn(dir string, libraryRoots []string) (discs []string, err error) {
	files, dirs, err := listAudiobookDir(dir)
	if err != nil {
		return nil, err
	}
	rules, ignored, err := dirContentIgnoreRules(dir, libraryRoots)
	if err != nil || ignored {
		return nil, err
	}
	isDisc := func(path string) bool { return !c.libraryRoots[dir] && isAudiobookDiscDirName(filepath.Base(path)) }
	for _, file := range files {
		switch {
		case ignoreRulesMatch(rules, file, false):
		case SupportsAudioFile(file):
			c.addAudio(file)
		case isDisc(file):
			// A link to a folder that is gone is listed as a file.
			if _, err := fspath.Stat(file); err != nil {
				return nil, fmt.Errorf("inspect disc folder %s: %w", file, err)
			}
		}
	}
	return slices.DeleteFunc(dirs, func(sub string) bool { return !isDisc(sub) || ignoreRulesMatch(rules, sub, true) }), nil
}

// markCompanionPDFs returns the PDFs among files that came with an audiobook, as
// far as their place tells. One the library has at that path is an ebook and left
// out: audio added beside it later does not take away a book someone is reading.
// The value tells whether the library has the very same file at another path, so
// that the PDF may be that ebook, moved. The ebook scan settles that (settleEbook).
//
// audiobooks is nil when no audiobook walk ran, as when one file is scanned. The
// folders are read then.
func (s *Scanner) markCompanionPDFs(ctx context.Context, folder *models.MediaFolder, files []string, audiobooks *audiobookWalk) (map[string]bool, error) {
	if !folder.HasAudiobooks() || s.fileRepo == nil {
		return nil, nil
	}
	places := newCompanionPDFs(folder.Paths, audiobooks)
	companions := make(map[string]bool)
	read := make(map[string]bool)
	for _, path := range files {
		if !isPDF(path) {
			continue
		}
		if dir := filepath.Dir(path); audiobooks == nil && !read[dir] {
			read[dir] = true
			if err := places.addAudioNear(dir, folder.Paths); err != nil {
				places.unread[dir] = true
				slog.WarnContext(ctx, "ebook scan: could not tell whether a PDF belongs to an audiobook", "component", "scanner",
					"folder_id", folder.ID, "path", path, "error", err)
			}
		}
		if places.matches(path) {
			companions[path] = false
		}
	}
	if len(companions) == 0 {
		return nil, nil
	}
	paths := slices.Collect(maps.Keys(companions))
	stamps, err := statFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	sizes, times := make([]int64, len(paths)), make([]time.Time, len(paths))
	for i, path := range paths {
		stamp := stamps[path] // no row has the zero stamp of a file that cannot be read
		sizes[i], times[i] = stamp.size, stamp.modifiedAt
	}
	// Read by size like bookFilesOfSizeSQL, once for all of them: a library can
	// have thousands of companions.
	//nolint:rowserrcheck // pgx.ForEachRow checks Err
	rows, err := s.fileRepo.Pool().Query(ctx, `
		SELECT pdf.path,
			EXISTS (SELECT 1 FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE mf.file_path = pdf.path AND mf.media_folder_id = $1 AND mi.type = 'ebook'),
			EXISTS (
				WITH mf AS MATERIALIZED (
					SELECT media_folder_id, base_type, file_modified_at FROM media_files
					WHERE base_type IN ('audiobook', 'ebook') AND file_size = pdf.size
				)
				SELECT 1 FROM mf WHERE media_folder_id = $1 AND base_type = 'ebook' AND file_modified_at = pdf.modified_at)
		FROM unnest($2::text[], $3::bigint[], $4::timestamptz[]) AS pdf(path, size, modified_at)`, folder.ID, paths, sizes, times)
	if err != nil {
		return nil, fmt.Errorf("finding cataloged PDFs: %w", err)
	}
	var path string
	var here, elsewhere bool
	_, err = pgx.ForEachRow(rows, []any{&path, &here, &elsewhere}, func() error {
		if here {
			delete(companions, path)
		} else {
			companions[path] = elsewhere
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("finding cataloged PDFs: %w", err)
	}
	return companions, nil
}

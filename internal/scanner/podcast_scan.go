package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// ScanPodcastFolder walks a podcasts-typed media folder and writes one
// media_items row (type='podcast') per immediate subdirectory it can parse
// as a podcast show, plus one episodes row and one media_files row per
// audio file inside.
//
// RSS-subscribed feeds (podcast_feeds table) are handled by sub-plan 5;
// this method covers filesystem-only ingestion.
//
// The returned ScanResult counts episode files as a show folder scan does
// (scanPodcastSubtree): new, restored or retagged, unchanged and newly missing
// files, and the cleanup that followed. Library ingest reads it to decide
// whether the scan changed the catalog.
func (s *Scanner) ScanPodcastFolder(ctx context.Context, folder *models.MediaFolder) (*ScanResult, error) {
	if s == nil || folder == nil {
		return nil, errors.New("ScanPodcastFolder: nil scanner or folder")
	}
	result := &ScanResult{}
	if err := s.scanPodcastFolderInto(ctx, folder, result); err != nil {
		return nil, err
	}
	return result, nil
}

// scanPodcastFolderInto runs the scan for ScanPodcastFolder, adding its counts
// to result.
func (s *Scanner) scanPodcastFolderInto(ctx context.Context, folder *models.MediaFolder, result *ScanResult) error {

	// Read every root's cataloged files before listing any root.
	// Missing-file reconciliation marks only these rows, so an episode that
	// another scan catalogs while this one runs is never taken for a missing
	// file, as the generic scanner reads its rows before walking. Roots can
	// nest, so no root is listed before the last read.
	cataloged := make(map[string][]catalogedPodcastFile, len(folder.Paths))
	if s.fileRepo != nil {
		for _, root := range folder.Paths {
			rows, err := s.fileRepo.GetByFolderAndPathPrefix(ctx, folder.ID, root)
			if err != nil {
				return fmt.Errorf("podcast scan: listing cataloged files for %s: %w", root, err)
			}
			cataloged[root] = catalogedPodcastFiles(rows)
		}
	}

	var attempted int
	var succeeded int
	var failures scanFailures
	reconcileRoots := make([]string, 0, len(folder.Paths))
	seenPaths := make(map[string]bool)
	shows := podcastFilesByShow(cataloged)
	// failed holds the roots the scan could not read and the shows it could
	// not index: the episodes cataloged under them may still exist, and rows
	// an earlier scan marked missing must not be swept.
	var failed []string
	for _, root := range folder.Paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rootIgnoreRules []ignoreRules
		var skip bool
		// Read the root first, even when an outer root's rules exclude it, so
		// an unreadable root is still protected as a failed one.
		entries, err := fspath.ReadDir(root)
		if err == nil {
			// A root nested in another inherits the outer root's rules, as
			// the subtree scan of its shows does.
			var inherited []ignoreRules
			inherited, skip, err = scanRootIgnoreRules(root, folder.Paths)
			if err == nil && !skip {
				rootIgnoreRules, skip, err = dirIgnoreRules(inherited, root, root, entries)
			}
		}
		if err != nil {
			slog.WarnContext(ctx, "podcast scan: read root failed", "component", "scanner", "root", root, "error", err)
			failed = append(failed, root)
			attempted++
			failures.addf("read root %s: %w", root, err)
			continue
		}
		// An ignored root still takes part in missing-file reconciliation:
		// its files are not in seenPaths, so their catalog rows are marked
		// missing and retired instead of being protected forever.
		reconcileRoots = append(reconcileRoots, root)
		if skip {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || SkippedDirName(entry.Name()) {
				continue
			}
			subPath := filepath.Join(root, entry.Name())
			if err := ctx.Err(); err != nil {
				return err
			}
			if ignoreRulesMatch(rootIgnoreRules, subPath, true) {
				continue
			}
			attempted++
			if err := s.indexPodcastShow(ctx, folder, subPath, rootIgnoreRules, seenPaths, shows[subPath]); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				slog.WarnContext(ctx, "podcast scan: show failed", "component", "scanner",
					"folder_id", folder.ID,
					"path", subPath,
					"error", err,
				)
				failures.addf("%s: %w", subPath, err)
				failed = append(failed, subPath)
				// Continue with siblings — one bad show should not stop the scan.
				continue
			}
			succeeded++
		}
	}
	if attempted > 0 && succeeded == 0 && failures.len() > 0 {
		return fmt.Errorf("podcast scan failed for every attempted folder_id=%d: %w", folder.ID, failures.join())
	}
	if s.fileRepo != nil {
		before := make(map[string]catalogedPodcastFile)
		for _, files := range cataloged {
			for _, mf := range files {
				before[mf.path] = mf
			}
		}
		counted := make(map[string]bool, len(seenPaths))
		for _, root := range folder.Paths {
			after, err := s.fileRepo.GetByFolderAndPathPrefix(ctx, folder.ID, root)
			if err != nil {
				// Without the listing the result cannot show what indexing
				// changed, and ingest would not announce it; fail as the show
				// folder scan does.
				return fmt.Errorf("podcast scan: listing cataloged files for %s: %w", root, err)
			}
			countIndexedPodcastFiles(result, before, after, seenPaths, counted)
		}
	}
	if err := s.reconcilePodcastMissingFiles(ctx, folder, reconcileRoots, cataloged, seenPaths, true, result, failed); err != nil {
		slog.WarnContext(ctx, "podcast scan: missing-file reconcile failed", "component", "scanner", "folder_id", folder.ID, "error", err)
	}
	return nil
}

// scanPodcastSubtree scans the part of a podcast library under subtreePath
// with the podcast pipeline. A library root scans the whole library, as the
// scan resolver already does for a root path. Any other path stands for the
// show folder that holds it: that show is indexed the way a full scan indexes
// it, and missing-file reconciliation is limited to the show folder.
//
// For a show folder the result counts new, restored and newly missing episode
// files and the cleanup that followed; the ingest publishes its catalog event
// only when a scan reports a change. A scan that indexes nothing, because the
// show folder is unavailable or not a directory, also leaves the folder-wide
// membership state alone.
func (s *Scanner) scanPodcastSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*ScanResult, error) {
	if s == nil || folder == nil || s.fileRepo == nil {
		return nil, errors.New("scanPodcastSubtree: scanner, folder or file repository not configured")
	}
	result := &ScanResult{}
	showPath := podcastShowFolder(subtreePath, folder.Paths)
	if showPath == "" {
		if scopeLibraryRoot(subtreePath, folder.Paths) == "" {
			return nil, fmt.Errorf("podcast scan: %s is not inside a library root of folder_id=%d", subtreePath, folder.ID)
		}
		result, err := s.ScanPodcastFolder(ctx, folder)
		if err != nil {
			return nil, err
		}
		if err := s.syncFolderScopedAudioLibraryState(ctx, folder.ID); err != nil {
			return nil, err
		}
		return result, nil
	}
	// A narrower scope the walk skips, such as a hidden folder inside a show,
	// is not widened to the whole show.
	if filepath.Clean(subtreePath) != showPath {
		if _, ignored, err := scanRootIgnoreRules(subtreePath, folder.Paths); err == nil && ignored {
			return result, nil
		}
	}

	// Lstat, like the full scan's directory listing: a full scan only treats
	// real directories under the root as shows, so a subtree scan must not
	// index a symlink or a loose file that the next full scan would retire.
	info, err := fspath.Lstat(showPath)
	if err != nil {
		// Like the other subtree scans, a scope that cannot be inspected is
		// left alone rather than reconciled; a vanished show is retired by the
		// next full library scan.
		slog.WarnContext(ctx, "podcast scan: show folder unavailable; leaving it to a full library scan", "component", "scanner",
			"folder_id", folder.ID,
			"path", showPath,
			"error", err,
		)
		return result, nil
	}
	if !info.IsDir() {
		return result, nil
	}
	rootIgnoreRules, ignored, err := scanRootIgnoreRules(showPath, folder.Paths)
	if err != nil {
		return nil, fmt.Errorf("podcast scan: %w", err)
	}
	before, err := s.fileRepo.GetByFolderAndPathPrefix(ctx, folder.ID, showPath)
	if err != nil {
		return nil, fmt.Errorf("podcast scan: listing cataloged files for %s: %w", showPath, err)
	}
	cataloged := map[string][]catalogedPodcastFile{showPath: catalogedPodcastFiles(before)}
	beforeByPath := make(map[string]catalogedPodcastFile, len(before))
	for _, mf := range cataloged[showPath] {
		beforeByPath[mf.path] = mf
	}
	seenPaths := make(map[string]bool)
	if !ignored {
		if err := s.indexPodcastShow(ctx, folder, showPath, rootIgnoreRules, seenPaths, podcastFilesByShow(cataloged)[showPath]); err != nil {
			return nil, fmt.Errorf("podcast scan: show %s: %w", showPath, err)
		}
	}
	// A retagged or replaced episode keeps its path, so compare each row's
	// recorded file revision before and after indexing to count it as updated.
	after, err := s.fileRepo.GetByFolderAndPathPrefix(ctx, folder.ID, showPath)
	if err != nil {
		return nil, fmt.Errorf("podcast scan: listing cataloged files for %s: %w", showPath, err)
	}
	countIndexedPodcastFiles(result, beforeByPath, after, seenPaths, nil)
	if err := s.reconcilePodcastMissingFiles(ctx, folder, []string{showPath}, cataloged, seenPaths, false, result, nil); err != nil {
		slog.WarnContext(ctx, "podcast scan: missing-file reconcile failed", "component", "scanner", "folder_id", folder.ID, "error", err)
	}
	if err := s.syncFolderScopedAudioLibraryState(ctx, folder.ID); err != nil {
		return nil, err
	}
	return result, nil
}

// countIndexedPodcastFiles adds to result each episode file the scan listed
// (seenPaths) that has a row after indexing (after): New when it had no row
// before the scan, Updated when indexing restored it or recorded a new file
// revision, Unchanged otherwise. A file listed but not indexed, such as an
// episode still being written, is not counted. A non-nil counted records the
// files counted, so rows listed again under a nested root count once.
func countIndexedPodcastFiles(result *ScanResult, before map[string]catalogedPodcastFile, after []*models.MediaFile, seenPaths, counted map[string]bool) {
	for _, cur := range after {
		if cur == nil || !seenPaths[cur.FilePath] || counted[cur.FilePath] {
			continue
		}
		if counted != nil {
			counted[cur.FilePath] = true
		}
		prev, cataloged := before[cur.FilePath]
		switch {
		case !cataloged:
			result.New++
		case (prev.missing && cur.MissingSince == nil) || podcastFileRevisionChanged(prev, cur):
			result.Updated++
		default:
			result.Unchanged++
		}
	}
}

// podcastFileRevisionChanged reports whether indexing recorded a different
// file size or modification time for an episode row.
func podcastFileRevisionChanged(before catalogedPodcastFile, after *models.MediaFile) bool {
	if after == nil {
		return false
	}
	if before.size != after.FileSize {
		return true
	}
	if before.modifiedAt == nil || after.FileModifiedAt == nil {
		return before.modifiedAt != after.FileModifiedAt
	}
	return !before.modifiedAt.Equal(*after.FileModifiedAt)
}

// podcastShowFolder returns the show folder that holds path in a podcast
// library: the first directory below the most specific library root that
// contains path. It returns "" for a library root itself and for a path
// outside every root.
func podcastShowFolder(path string, libraryRoots []string) string {
	cleanPath := filepath.Clean(path)
	root := scopeLibraryRoot(cleanPath, libraryRoots)
	if root == "" || root == cleanPath {
		return ""
	}
	rel, err := filepath.Rel(root, cleanPath)
	if err != nil {
		return ""
	}
	show, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(root, show)
}

type podcastRereadKey struct{}

// WithPodcastReread marks a scan as an admin's or metadata curator's explicit
// refresh: the podcast shows it reaches are read from their tags again even
// when no file changed. Scheduled and library scans never set it.
func WithPodcastReread(ctx context.Context) context.Context {
	return context.WithValue(ctx, podcastRereadKey{}, true)
}

// indexPodcastShow reconciles one show folder and records its episode files
// in seenPaths. The files are recorded before the show is parsed, so a show
// that fails to parse keeps its catalog rows instead of having them marked
// missing. A show whose files all match cataloged, its rows, is left as it is
// unless the scan carries WithPodcastReread.
func (s *Scanner) indexPodcastShow(ctx context.Context, folder *models.MediaFolder, showPath string, rootIgnoreRules []ignoreRules, seenPaths map[string]bool, cataloged []catalogedPodcastFile) error {
	if paths, err := listPodcastShowAudioFiles(showPath, rootIgnoreRules); err == nil {
		for _, path := range paths {
			seenPaths[path] = true
		}
		reread, _ := ctx.Value(podcastRereadKey{}).(bool)
		if !reread && podcastShowUnchanged(cataloged, paths) && s.confirmPodcastFiles(ctx, folder.ID, cataloged) {
			return nil
		}
	}
	episodePaths, err := s.reconcilePodcastShow(ctx, folder, showPath, rootIgnoreRules)
	if err != nil {
		return err
	}
	for _, path := range episodePaths {
		seenPaths[path] = true
	}
	return nil
}

func (s *Scanner) reconcilePodcastShow(ctx context.Context, folder *models.MediaFolder, folderPath string, rootIgnoreRules []ignoreRules) ([]string, error) {
	parsed, err := parsePodcastShow(ctx, s.ffprobePath, folderPath, rootIgnoreRules)
	if err != nil {
		if errors.Is(err, errFolderHasNoMedia) {
			return nil, nil
		}
		return nil, fmt.Errorf("parse podcast show %s: %w", folderPath, err)
	}

	if s.fileRepo == nil {
		return nil, errors.New("fileRepo not configured on Scanner")
	}
	// Writers that share this show's rows lock them in different orders:
	// MarkMissing locks a file before its episode's catalog entry, and episode
	// membership cleanup the other way round. A deadlock fails only one of
	// them, so the show's transaction starts again, as the cleanup does.
	var showContentID string
	if err := catalog.RetryOnDeadlock(ctx, func() error {
		var err error
		showContentID, err = s.writePodcastShow(ctx, folder, folderPath, parsed)
		return err
	}); err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "podcast scan: indexed", "component", "scanner",
		"folder_id", folder.ID,
		"content_id", showContentID,
		"title", parsed.Title,
		"author", parsed.Author,
		"episodes", len(parsed.Episodes),
	)
	episodePaths := make([]string, 0, len(parsed.Episodes))
	for _, episode := range parsed.Episodes {
		episodePaths = append(episodePaths, episode.Path)
	}
	return episodePaths, nil
}

// writePodcastShow finds or creates a show and writes its episodes, files and
// membership in one transaction, and returns the show's content_id.
func (s *Scanner) writePodcastShow(ctx context.Context, folder *models.MediaFolder, folderPath string, parsed *parsedPodcastShow) (string, error) {
	// Scans of one library run side by side, on this node or another: a
	// show folder scan next to a full scan, or scans of two folders inside
	// one show. Each finds the show by its folder and creates it when none is
	// found, so a scan holds this show's lock from that lookup until its files
	// and membership commit. A second scan of the show waits, then finds the
	// show the first one wrote instead of creating another.
	//
	// The show, its episodes, files and membership are written in this one
	// transaction. A scan that stops before the commit leaves no show without
	// files behind for the next scan to miss and create again, and the scan
	// needs no second pool connection while it holds this one.
	tx, err := s.fileRepo.Pool().Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin podcast show transaction: %w", err)
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelCleanup()
	defer func() { _ = tx.Rollback(cleanupCtx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("podcast-show:%d:%s", folder.ID, folderPath),
	); err != nil {
		return "", fmt.Errorf("lock podcast show %s: %w", folderPath, err)
	}

	showContentID, created, err := s.findOrCreatePodcastShowTx(ctx, tx, folder.ID, folderPath, parsed)
	if err != nil {
		return "", fmt.Errorf("upsert podcast item: %w", err)
	}
	if err := s.upsertPodcastEpisodesAndFiles(ctx, tx, folder, showContentID, folderPath, parsed); err != nil {
		return "", fmt.Errorf("upsert podcast episodes+files: %w", err)
	}
	// Artwork publication locks an episode before its show, so an existing
	// show is updated after its episodes, never before.
	if !created {
		if err := s.updatePodcastShowTx(ctx, tx, showContentID, parsed); err != nil {
			return "", fmt.Errorf("upsert podcast item: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit podcast show transaction: %w", err)
	}
	return showContentID, nil
}

// findOrCreatePodcastShowTx returns the content_id of the item already linked
// to the same filesystem root, or creates a new row and reports that it did.
// It intentionally avoids title/year-only dedupe because filesystem podcasts
// can have duplicate titles and missing years.
func (s *Scanner) findOrCreatePodcastShowTx(ctx context.Context, tx pgx.Tx, folderID int, folderPath string, show *parsedPodcastShow) (string, bool, error) {
	if s.itemRepo == nil {
		return "", false, errors.New("itemRepo not configured on Scanner")
	}
	existingID, err := findContentIDByRootPath(ctx, tx, folderID, folderPath, "podcast")
	if err != nil {
		return "", false, fmt.Errorf("find podcast by root path: %w", err)
	}
	if existingID != "" {
		return existingID, false, nil
	}

	id, err := idgen.NextID()
	if err != nil {
		return "", false, fmt.Errorf("generate content_id: %w", err)
	}
	item := &models.MediaItem{
		ContentID: id,
		Type:      "podcast",
		Title:     show.Title,
		SortTitle: titleutil.DeriveDefaultSortTitle(show.Title),
		Year:      show.Year,
	}
	if err := s.itemRepo.UpsertTx(ctx, tx, item); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// updatePodcastShowTx applies the parsed show's metadata to an existing item.
func (s *Scanner) updatePodcastShowTx(ctx context.Context, tx pgx.Tx, contentID string, show *parsedPodcastShow) error {
	existing, err := s.itemRepo.GetByIDTx(ctx, tx, contentID)
	if err != nil {
		return fmt.Errorf("load existing podcast item %s: %w", contentID, err)
	}
	if !applyPodcastShowMetadata(existing, show) {
		return nil
	}
	if err := s.itemRepo.UpsertTx(ctx, tx, existing); err != nil {
		return fmt.Errorf("update podcast item %s: %w", contentID, err)
	}
	return nil
}

// applyPodcastShowMetadata copies the show's parsed metadata onto the item and
// reports whether that changed it. A field an admin locked stays: the item
// write keeps it, so counting it as changed would write the item every scan.
func applyPodcastShowMetadata(item *models.MediaItem, show *parsedPodcastShow) bool {
	if item == nil || show == nil {
		return false
	}
	changed := false
	if item.Type != "podcast" {
		item.Type = "podcast"
		changed = true
	}
	if !slices.Contains(item.LockedFields, lockedFieldName) {
		if item.Title != show.Title {
			item.Title = show.Title
			changed = true
		}
		sortTitle := titleutil.DeriveDefaultSortTitle(show.Title)
		if item.SortTitle != sortTitle {
			item.SortTitle = sortTitle
			changed = true
		}
	}
	if item.Year != show.Year && !slices.Contains(item.LockedFields, lockedFieldReleaseDates) {
		item.Year = show.Year
		changed = true
	}
	return changed
}

// reconcilePodcastMissingFiles marks the cataloged files under roots that the
// scan did not see as missing, then reconciles memberships. cataloged holds
// each root's rows as read before the scan listed it; a file that another scan
// cataloged since is left alone. fullScan is false for a show-folder scan,
// which never consumes the folder's empty-cleanup confirmation: a show folder
// that walked empty keeps its rows until a full library scan decides. A
// non-nil result receives the files newly marked missing and the cleanup
// counts. Files under a protected path are neither marked missing nor swept.
func (s *Scanner) reconcilePodcastMissingFiles(ctx context.Context, folder *models.MediaFolder, roots []string, cataloged map[string][]catalogedPodcastFile, seenPaths map[string]bool, fullScan bool, result *ScanResult, protected []string) error {
	if s.fileRepo == nil || s.libraryRepo == nil || len(roots) == 0 {
		return nil
	}

	confirmedCleanup, blockAll, err := s.emptyCleanupDecision(
		ctx, folder, roots, seenPaths, fullScan, "podcast",
	)
	if err != nil {
		return err
	}
	if blockAll {
		return nil
	}

	now := time.Now().UTC()
	missing := 0
	newlyMissing := 0
	// Nested library roots list a file once per root.
	handled := make(map[string]bool)
	for _, root := range roots {
		owner := scopeLibraryRoot(root, folder.Paths)
		for _, mf := range cataloged[root] {
			if seenPaths[mf.path] || pathWithinAnyRoot(mf.path, protected) || handled[mf.path] {
				continue
			}
			handled[mf.path] = true
			// A show scan sees only its own show. Files under a library root
			// nested inside the show belong to that root's shows.
			if !fullScan && scopeLibraryRoot(mf.path, folder.Paths) != owner {
				continue
			}
			if !mf.missing {
				if err := s.fileRepo.MarkMissing(ctx, folder.ID, mf.id, mf.path, now); err != nil {
					if errors.Is(err, ErrFileNotFound) {
						// Another scan relinked or deleted the row since
						// it was read.
						continue
					}
					slog.ErrorContext(ctx, "podcast scan: failed to mark file missing", "component", "scanner",
						"folder_id", folder.ID, "path", mf.path, "error", err)
					continue
				}
				newlyMissing++
			}
			missing++
		}
	}

	trashed, removedMemberships, deletedItems, err := s.sweepMissingAndReconcile(ctx, folder, confirmedCleanup, protected...)
	if result != nil {
		result.Missing += newlyMissing
		result.FilesDeleted += trashed
		result.MembershipsRemoved += removedMemberships
		result.ItemsDeleted += deletedItems
	}
	if trashed > 0 {
		slog.InfoContext(ctx, "podcast scan: emptied trash", "component", "scanner", "folder_id", folder.ID, "deleted", trashed)
	}
	if err != nil {
		return err
	}
	if missing > 0 || removedMemberships > 0 || deletedItems > 0 {
		slog.InfoContext(ctx, "podcast scan: reconciled missing files", "component", "scanner",
			"folder_id", folder.ID, "missing", missing,
			"memberships_removed", removedMemberships, "items_deleted", deletedItems)
	}
	return nil
}

// catalogedPodcastFile is the part of a media_files row that missing-file
// reconciliation and the scan's counts read; a full scan holds one per
// cataloged episode.
type catalogedPodcastFile struct {
	id         int
	path       string
	missing    bool
	size       int64
	modifiedAt *time.Time
	showID     string
	indexed    bool // linked to its episode, with a usable probe
}

func catalogedPodcastFiles(rows []*models.MediaFile) []catalogedPodcastFile {
	files := make([]catalogedPodcastFile, 0, len(rows))
	for _, mf := range rows {
		if mf != nil {
			files = append(files, catalogedPodcastFile{
				id: mf.ID, path: mf.FilePath, missing: mf.MissingSince != nil,
				size: mf.FileSize, modifiedAt: mf.FileModifiedAt,
				showID: mf.ContentID, indexed: mf.EpisodeID != "" && !NeedsCriticalProbeRepair(mf),
			})
		}
	}
	return files
}

// podcastFilesByShow groups the cataloged files by the folder that holds
// them. Nested library roots list a file more than once; it counts once.
func podcastFilesByShow(cataloged map[string][]catalogedPodcastFile) map[string][]catalogedPodcastFile {
	shows := make(map[string][]catalogedPodcastFile)
	seen := make(map[int]bool)
	for _, files := range cataloged {
		for _, mf := range files {
			if !seen[mf.id] {
				seen[mf.id] = true
				show := filepath.Dir(mf.path)
				shows[show] = append(shows[show], mf)
			}
		}
	}
	return shows
}

// confirmPodcastFiles reports whether an unchanged show's rows are still as
// this scan read them, each linked to an episode of its show. Another writer
// may have changed one since.
func (s *Scanner) confirmPodcastFiles(ctx context.Context, folderID int, cataloged []catalogedPodcastFile) bool {
	paths := make([]string, len(cataloged))
	sizes := make([]int64, len(cataloged))
	times := make([]*time.Time, len(cataloged))
	for i, mf := range cataloged {
		paths[i], sizes[i], times[i] = mf.path, mf.size, mf.modifiedAt
	}
	var confirmed int
	err := s.fileRepo.Pool().QueryRow(ctx, `SELECT count(*)
		FROM unnest($2::text[], $3::bigint[], $4::timestamptz[]) AS known(file_path, file_size, file_modified_at)
		JOIN media_files mf USING (file_path, file_size, file_modified_at)
		JOIN episodes e ON e.content_id = mf.episode_id AND e.series_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL`,
		folderID, paths, sizes, times).Scan(&confirmed)
	return err == nil && confirmed == len(cataloged)
}

// podcastShowUnchanged reports whether a show's files on disk are exactly its
// rows, none of them missing, at the size and time they were probed at, all of
// one item. The show takes its title from its first episode, so any
// difference reads the whole show again.
func podcastShowUnchanged(cataloged []catalogedPodcastFile, paths []string) bool {
	if len(paths) == 0 || len(cataloged) != len(paths) {
		return false
	}
	byPath := make(map[string]catalogedPodcastFile, len(cataloged))
	for _, mf := range cataloged {
		byPath[mf.path] = mf
	}
	showID := cataloged[0].showID
	for _, path := range paths {
		mf, ok := byPath[path]
		if !ok || mf.missing || !mf.indexed || mf.showID == "" || mf.showID != showID {
			return false
		}
		info, err := fspath.Stat(path)
		if err != nil || info.Size() != mf.size || !sameFileModifiedAt(mf.modifiedAt, info.ModTime()) {
			return false
		}
	}
	return true
}

// upsertPodcastEpisodesAndFiles writes one episodes row and one media_files
// row per episode in the parsed show, plus the show's library membership. The
// episode's content_id is linked back through media_files.episode_id so
// playback and library queries can resolve it.
//
// The episodes, files and membership go in the caller's transaction so they
// commit together. Every scan of a library ends with a membership sweep that
// deletes any item whose files have no membership, so a show committed file by
// file could be deleted by another scan's sweep mid-write.
//
// Podcast episodes use season_number=0 (no season concept) and
// episode_number=track.
func (s *Scanner) upsertPodcastEpisodesAndFiles(
	ctx context.Context,
	tx pgx.Tx,
	folder *models.MediaFolder,
	showContentID string,
	folderPath string,
	show *parsedPodcastShow,
) error {
	if s.episodeRepo == nil {
		return fmt.Errorf("episodeRepo not configured on Scanner")
	}

	// A file update locks its row before its trigger refreshes the episode's
	// catalog entry, which an episode update also refreshes. Lock the show's
	// files before writing its episodes, so this transaction takes them in the
	// same order as MarkMissing does.
	paths := make([]string, 0, len(show.Episodes))
	for _, ep := range show.Episodes {
		paths = append(paths, ep.Path)
	}
	if err := s.fileRepo.LockByPathsTx(ctx, tx, paths); err != nil {
		return err
	}

	files := make([]models.MediaFile, 0, len(show.Episodes))
	for _, ep := range show.Episodes {
		// An episode removed since the parse is left as the scan that saw it
		// gone leaves it. Its row is locked now, so that scan's missing mark
		// either committed before the lock, and the file is gone here too, or
		// waits for this commit and lands after it. Stat follows a link as
		// the parse did; a file that can't be read now waits for the next
		// scan, and this scan's listing keeps its row from being marked.
		if _, err := fspath.Stat(ep.Path); err != nil {
			continue
		}
		episodeID, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generate episode content_id: %w", err)
		}

		episode := &models.Episode{
			ContentID:     episodeID,
			SeriesID:      showContentID,
			SeasonNumber:  0,
			EpisodeNumber: ep.Track,
			Title:         ep.Title,
		}
		// Upsert writes back the stored content_id (preserving existing on conflict).
		if err := s.episodeRepo.UpsertTx(ctx, tx, episode); err != nil {
			return fmt.Errorf("upsert episode %q: %w", ep.Title, err)
		}

		mf := models.MediaFile{
			ContentID:          showContentID,
			EpisodeID:          episode.ContentID,
			SeasonNumber:       0,
			EpisodeNumber:      ep.Track,
			MediaFolderID:      folder.ID,
			CanonicalRootPath:  folderPath,
			ObservedRootPath:   folderPath,
			ContentGroupKey:    showContentID,
			GroupKeyVersion:    1,
			BaseTitle:          show.Title,
			BaseYear:           show.Year,
			BaseType:           "podcast",
			IdentityConfidence: podcastIdentityConfidence(show, ep),
			FilePath:           ep.Path,
			ProbeSource:        "local",
		}
		// The upsert replaces every technical column, so record what the
		// show parse probed rather than clearing duration and tracks.
		if ep.Probe != nil {
			applyProbeData(&mf, ep.Probe, "local")
			mf.FileSize = ep.Size
			modTime := ep.ModTime
			mf.FileModifiedAt = &modTime
		}
		files = append(files, mf)
	}

	if !show.complete(folderPath) {
		// Without its time a file never matches the disk, so the next scan
		// reads the show again.
		for i := range files {
			files[i].FileModifiedAt = nil
		}
	}
	if err := s.fileRepo.UpsertBatchTx(ctx, tx, files); err != nil {
		return fmt.Errorf("upsert media files for %s: %w", folderPath, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`, showContentID, folder.ID); err != nil {
		return fmt.Errorf("upsert podcast library membership: %w", err)
	}
	return nil
}

func podcastIdentityConfidence(show *parsedPodcastShow, episode parsedPodcastEpisode) string {
	if show == nil {
		return "low"
	}

	score := 0
	if show.Title != "" {
		score++
	}
	if show.Author != "" {
		score++
	}
	if show.Year > 0 {
		score++
	}
	if episode.Title != "" {
		score++
	}
	if episode.Track > 0 {
		score++
	}

	switch {
	case score >= 5:
		return "high"
	case score > 0:
		return "medium"
	default:
		return "low"
	}
}

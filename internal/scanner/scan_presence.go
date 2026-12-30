package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// A matcher can rebind a provisional item while presence repair is restoring
// its memberships. Start a fresh transaction so the repair reads the new
// file links after the winning transaction commits.
func retryPresentState(ctx context.Context, repair func() error) error {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		err := repair()
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pgErr.Code != "23503" || attempt >= attempts {
			return err
		}
		switch pgErr.ConstraintName {
		case "media_item_libraries_content_id_fkey", "episode_libraries_episode_id_fkey":
			if ctx.Err() != nil {
				return ctx.Err()
			}
		default:
			return err
		}
	}
}

// target_episode selects the episodes in scope; candidate then re-joins
// every active file of those episodes so first_seen_at and the scan-run
// provenance aggregate over the whole episode, not just the scanned path.
// It returns the parent series of the genuinely new links.
func restoreEpisodeMembershipsSQL(filePredicate string) string {
	return `
		WITH target_episode AS (
			SELECT DISTINCT mf.episode_id, mf.media_folder_id
			FROM media_files mf
			JOIN episodes e ON e.content_id = mf.episode_id
			WHERE mf.media_folder_id = $1` + filePredicate + `
			  AND mf.missing_since IS NULL
			  AND mf.episode_id IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM episode_libraries el
				WHERE el.episode_id = mf.episode_id
				  AND el.media_folder_id = mf.media_folder_id
			  )
		),
		candidate AS (
			SELECT target.episode_id,
			       target.media_folder_id,
			       MIN(mf.created_at) AS first_seen_at,
			       (array_agg(mf.first_seen_scan_run_id ORDER BY mf.created_at ASC, mf.id ASC))[1] AS first_seen_scan_run_id
			FROM target_episode target
			JOIN media_files mf
			  ON mf.episode_id = target.episode_id
			 AND mf.media_folder_id = target.media_folder_id
			 AND mf.missing_since IS NULL
			GROUP BY target.episode_id, target.media_folder_id
		),
		inserted AS (
			INSERT INTO episode_libraries (
				episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id
			)
			SELECT episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id
			FROM candidate
			ON CONFLICT (episode_id, media_folder_id) DO NOTHING
			RETURNING episode_id
		)
		SELECT COALESCE(array_agg(DISTINCT e.series_id), ARRAY[]::text[])
		FROM inserted i
		JOIN episodes e ON e.content_id = i.episode_id
	`
}

// scanPresence is the part of a cataloged file's row a scan needs to
// reconcile files that are gone from disk.
type scanPresence struct {
	ID           int
	FilePath     string
	MissingSince *time.Time
}

// scanPresenceColumns selects the path as the listings sort it, so a sort holds
// each path once instead of twice.
const scanPresenceColumns = `id, file_path COLLATE "C" AS file_path, missing_since`

// ListScanPresenceByFolderAndPathPrefix snapshots the same files as
// GetScanStateByFolderAndPathPrefix, in the same order.
func (r *FileRepository) ListScanPresenceByFolderAndPathPrefix(ctx context.Context, folderID int, pathPrefix string) (*scanInventory, error) {
	query, args := folderPathPrefixQuery(scanPresenceColumns, folderID, pathPrefix)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying scan presence by folder and path prefix: %w", err)
	}
	return scanPresenceRows(rows)
}

// scanInventoryTime returns the database time for a scan to take before it
// walks. Its missing-file pass lists only rows written before then
// (ListScanPresenceWrittenBefore): a row another scan wrote since is a file
// this walk may have missed, and stays that scan's to reconcile.
func (s *Scanner) scanInventoryTime(ctx context.Context) (time.Time, error) {
	var at time.Time
	if s.fileRepo == nil {
		return at, nil
	}
	if err := s.fileRepo.Pool().QueryRow(ctx, `SELECT now()`).Scan(&at); err != nil {
		return at, fmt.Errorf("reading database time: %w", err)
	}
	return at, nil
}

// ListScanPresenceWrittenBefore returns the presence rows of a folder subtree
// that no write has touched at or after before, in no particular order. A scan
// passes the database time it began walking, so rows another scan wrote since
// stay that scan's.
func (r *FileRepository) ListScanPresenceWrittenBefore(ctx context.Context, folderID int, pathPrefix string, before time.Time) ([]scanPresence, error) {
	clauses, args := pathscope.RangeCoverageClauses("file_path", []string{pathPrefix}, 3)
	query := `SELECT id, file_path, missing_since FROM media_files
		WHERE media_folder_id = $1 AND updated_at < $2 AND (` + strings.Join(clauses, " OR ") + `)`
	rows, err := r.pool.Query(ctx, query, append([]any{folderID, before}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("querying scan presence written before %s: %w", before, err)
	}

	defer rows.Close()
	files := make([]scanPresence, 0)
	for rows.Next() {
		var file scanPresence
		if err := rows.Scan(&file.ID, &file.FilePath, &file.MissingSince); err != nil {
			return nil, fmt.Errorf("scanning scan presence row: %w", err)
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating scan presence rows: %w", err)
	}
	return files, nil
}

// GetScanStateByFolderAndPaths returns the lightweight scan-state rows of the
// folder's files at exactly the given paths. Paths with no row are left out.
func (r *FileRepository) GetScanStateByFolderAndPaths(ctx context.Context, folderID int, paths []string) ([]*scanStateFile, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	query := `SELECT ` + scanStateColumns + ` FROM media_files
		WHERE media_folder_id = $1 AND file_path = ANY($2::text[])`
	rows, err := r.pool.Query(ctx, query, folderID, paths)
	if err != nil {
		return nil, fmt.Errorf("querying scan state by folder and paths: %w", err)
	}
	return scanScanStateRows(rows)
}

// scanPresenceOf returns the presence part of scan-state rows.
func scanPresenceOf(files []*scanStateFile) []scanPresence {
	presence := make([]scanPresence, 0, len(files))
	for _, file := range files {
		presence = append(presence, scanPresence{ID: file.ID, FilePath: file.FilePath, MissingSince: file.MissingSince})
	}
	return presence
}

// A full video scan needs a snapshot from before the walk, without tying up
// a database connection while it reads the filesystem. Adjacent catalog paths
// usually share a directory and title. Store only the bytes that changed, in
// blocks so growing the snapshot never copies the entire inventory.
type scanInventory struct {
	count  int
	blocks []presenceBlock
}

type presenceBlock struct {
	rows     []presenceRow
	suffixes []byte
}

type presenceRow struct {
	id           int
	shared       int // prefix bytes to keep from the preceding path
	end          int // end of this row's suffix in the block
	missingSince *time.Time
}

func scanPresenceRows(rows pgx.Rows) (*scanInventory, error) {
	defer rows.Close()
	var inventory scanInventory
	var id int
	var path pgtype.DriverBytes
	var since *time.Time
	dest := []any{&id, &path, &since}
	var previous, suffixes []byte
	var block *presenceBlock
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning scan presence row: %w", err)
		}
		if block == nil || len(block.rows) == cap(block.rows) {
			if block != nil {
				// Reuse one growing buffer. Each completed block keeps only
				// its own suffix bytes, even when path lengths change abruptly.
				block.suffixes = slices.Clone(suffixes)
				suffixes = suffixes[:0]
			}
			// Start small for short scopes, then double up to 1024 rows.
			size := min(max(inventory.count, 8), 1024)
			inventory.blocks = append(inventory.blocks, presenceBlock{rows: make([]presenceRow, 0, size)})
			block = &inventory.blocks[len(inventory.blocks)-1]
		}
		shared := 0
		for shared < len(previous) && shared < len(path) && previous[shared] == path[shared] {
			shared++
		}
		// Both copies must outlive the driver's buffer, reused by Next.
		suffixes = append(suffixes, path[shared:]...)
		block.rows = append(block.rows, presenceRow{id, shared, len(suffixes), since})
		previous = append(previous[:shared], path[shared:]...)
		inventory.count++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating scan presence rows: %w", err)
	}
	if block != nil {
		block.suffixes = slices.Clone(suffixes)
	}
	return &inventory, nil
}

// unseenScanPresence consumes the snapshot, preserving its count, and returns
// cataloged files the walk missed in query order.
// Both sides are sorted bytewise, so try the next entry first. Search the
// entire walk on a mismatch, which a missing or a new file causes.
func unseenScanPresence(existing *scanInventory, walkedPaths []string) []scanPresence {
	if !slices.IsSorted(walkedPaths) {
		// Multiple walk roots are sorted individually. Preserve their
		// original ordering for file processing.
		walkedPaths = slices.Clone(walkedPaths)
		slices.Sort(walkedPaths)
	}
	var path []byte
	unseen := make([]scanPresence, 0, max(0, existing.count-len(walkedPaths)))
	next := 0
	for i, block := range existing.blocks {
		start := 0
		for _, row := range block.rows {
			path = append(path[:row.shared], block.suffixes[start:row.end]...)
			start = row.end
			if next < len(walkedPaths) && walkedPaths[next] == string(path) {
				next++
				continue
			}
			if i, ok := slices.BinarySearchFunc(walkedPaths, path, compareWalkPath); ok {
				next = i + 1
				continue
			}
			unseen = append(unseen, scanPresence{ID: row.id, FilePath: string(path), MissingSince: row.missingSince})
		}
		// If the root was unreachable, every path is copied. Release each
		// block as we go. Only path carries the prefix into the next block.
		existing.blocks[i] = presenceBlock{}
	}
	existing.blocks = nil
	return unseen
}

// Compare directly so a mismatch doesn't allocate a string per row.
func compareWalkPath(name string, path []byte) int {
	if name < string(path) {
		return -1
	}
	if name > string(path) {
		return 1
	}
	return 0
}

// scopedScanKey marks a scan of part of a library: a subtree or one file.
type scopedScanKey struct{}

// withScopedScan marks ctx as a scoped scan unless fullScan is set.
func withScopedScan(ctx context.Context, fullScan bool) context.Context {
	if fullScan {
		return ctx
	}
	return context.WithValue(ctx, scopedScanKey{}, true)
}

// A scoped scan records unchanged files so a full scan that missed them
// before they were restored cannot mark them missing. Full scans skip this
// write. A row moved or marked missing since the scan read it needs reindexing.
func (s *Scanner) confirmUnchangedFiles(ctx context.Context, folderID int, paths []string) bool {
	return s.confirmUnchangedFilesAt(ctx, folderID, paths, nil)
}

// Video scans pass observedAt. They write a sighting only while a full video
// scan holds the folder's inventory lock (holdFullScanInventory); otherwise
// they only check the rows, since no walk in progress can miss the file.
// Book scans have no such lock and always write.
func (s *Scanner) confirmUnchangedFilesAt(ctx context.Context, folderID int, paths []string, observedAt *time.Time) bool {
	if scoped, _ := ctx.Value(scopedScanKey{}).(bool); !scoped || s.fileRepo == nil {
		return true
	}
	return s.confirmSightings(ctx, folderID, paths, observedAt, observedAt == nil || s.fullScanInProgress(ctx, folderID))
}

// confirmAfterFailedProbe records that a scoped scan saw a file whose row it
// left alone because the probe failed. A full scan that missed the file
// earlier would otherwise mark it missing. The probe can have run for a while,
// so look at the file again: an older sighting would hide a deletion.
func (s *Scanner) confirmAfterFailedProbe(ctx context.Context, folderID int, path string, size int64, modifiedAt time.Time) {
	if scoped, _ := ctx.Value(scopedScanKey{}).(bool); !scoped {
		return
	}
	// Take the time before checking for a full scan, so that one starting in
	// between, which walks the file itself, has a later inventory time.
	observedAt, err := s.scanInventoryTime(ctx)
	if err != nil {
		slog.WarnContext(ctx, "scanner: recording a file after a failed probe failed", "component", "scanner", "path", path, "error", err)
		return
	}
	if !s.fullScanInProgress(ctx, folderID) {
		return
	}
	// The storage may be why the probe failed, so a stat that hangs must not
	// hold up a canceled scan. StatContext could join a stat from before a
	// deletion.
	unchanged := make(chan bool, 1)
	go func() {
		info, err := fspath.Stat(path)
		unchanged <- err == nil && info.Size() == size && normalizeFileModifiedAt(info.ModTime()).Equal(modifiedAt)
	}()
	select {
	case <-ctx.Done():
	case ok := <-unchanged:
		if ok {
			s.confirmSightings(ctx, folderID, []string{path}, &observedAt, true)
		}
	}
}

// confirmSightings writes the scoped sighting when record is set and
// otherwise only checks that every path still has a present row.
func (s *Scanner) confirmSightings(ctx context.Context, folderID int, paths []string, observedAt *time.Time, record bool) bool {
	if scoped, _ := ctx.Value(scopedScanKey{}).(bool); !scoped || s.fileRepo == nil {
		return true
	}
	confirm := s.fileRepo.presentRows
	if record {
		confirm = s.fileRepo.ConfirmPresent
	}
	ok, err := confirm(ctx, folderID, paths, observedAt)
	if err != nil {
		slog.WarnContext(ctx, "scanner: confirming unchanged files failed, indexing them again", "component", "scanner",
			"folder_id", folderID, "files", len(paths), "error", err)
		return false
	}
	return ok
}

// fullScanInventoryKey names the advisory lock a full video scan holds in
// shared mode from before it reads its inventory time until its last cleanup.
func fullScanInventoryKey(folderID int) int64 {
	digest := sha256.Sum256([]byte("silo-scan-full-inventory:" + strconv.Itoa(folderID)))
	return int64(binary.BigEndian.Uint64(digest[:8])) //nolint:gosec // G115: the key keeps all 64 bits; wrapping is intended
}

// holdFullScanInventory takes the folder's inventory lock on a session of its
// own (pglock.AcquireSharedSession), so even a one-connection pool keeps its
// connection for the scan's queries. Each library runs one full scan at a
// time, which bounds these sessions. A nil repository holds nothing.
func (r *FileRepository) holdFullScanInventory(ctx context.Context, folderID int) (*pglock.SessionLock, error) {
	if r == nil {
		return nil, nil
	}
	lock, err := pglock.AcquireSharedSession(ctx, r.pool, fullScanInventoryKey(folderID))
	if err != nil {
		return nil, fmt.Errorf("taking full scan inventory lock: %w", err)
	}
	return lock, nil
}

// checkFullScanInventory reports a canceled scan as canceled, and a full
// scan whose inventory lock the database no longer holds as lost.
func (s *Scanner) checkFullScanInventory(ctx context.Context, inventory *pglock.SessionLock) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if inventory != nil && !inventory.Held(ctx) {
		return errFullScanInventoryLost
	}
	return nil
}

// fullScanInProgress reports whether a full video scan of the folder may be
// walking. It assumes one when the check fails, so sightings are kept.
func (s *Scanner) fullScanInProgress(ctx context.Context, folderID int) bool {
	if s.fileRepo == nil {
		return false
	}
	running, err := s.fileRepo.fullScanRunning(ctx, folderID)
	if err != nil {
		slog.WarnContext(ctx, "scanner: checking for a full scan failed, recording sightings", "component", "scanner",
			"folder_id", folderID, "error", err)
		return true
	}
	return running
}

// fullScanRunning reports whether any full video scan of the folder holds
// its inventory lock. The exclusive try lock ends with the statement.
func (r *FileRepository) fullScanRunning(ctx context.Context, folderID int) (bool, error) {
	var idle bool
	if err := r.pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, fullScanInventoryKey(folderID)).Scan(&idle); err != nil {
		return false, fmt.Errorf("checking for a full scan: %w", err)
	}
	return !idle, nil
}

// presentRows is ConfirmPresent without the write: it reports whether every
// path still has a present row in the folder.
func (r *FileRepository) presentRows(ctx context.Context, folderID int, paths []string, _ *time.Time) (bool, error) {
	if len(paths) == 0 {
		return true, nil
	}
	var present int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM media_files
		WHERE media_folder_id = $1 AND file_path = ANY($2) AND missing_since IS NULL`, folderID, paths).Scan(&present); err != nil {
		return false, fmt.Errorf("checking present files: %w", err)
	}
	return present == len(paths), nil
}

// ConfirmPresent records that a scan saw the files at paths on disk by
// updating their rows' updated_at, and reports whether every path still had
// a present row in the folder. A row marked missing is left as it is.
// Video scans supply a timestamp taken before checking the file. Book scans
// use database time at the write. Neither can roll back a newer write.
func (r *FileRepository) ConfirmPresent(ctx context.Context, folderID int, paths []string, observedAt *time.Time) (bool, error) {
	if len(paths) == 0 {
		return true, nil
	}
	tag, err := r.pool.Exec(ctx, `UPDATE media_files SET updated_at = GREATEST(updated_at, COALESCE($3, NOW()))
		WHERE media_folder_id = $1 AND file_path = ANY($2) AND missing_since IS NULL`, folderID, paths, observedAt)
	if err != nil {
		return false, fmt.Errorf("confirming present files: %w", err)
	}
	return tag.RowsAffected() == int64(len(paths)), nil
}

// seenFiles are files a scan found on disk, by index.
type seenFiles struct {
	paths    []string
	sizes    []int64
	modified []time.Time
}

// confirmSeen is ConfirmPresent for extras a scan saw after observedAt. It also
// restores a row marked missing before then, if it describes the file seen and
// still belongs to an extra: without that link it would pass for a movie or
// episode. It reports false when a row stays missing, is gone or left the
// folder.
func (r *FileRepository) confirmSeen(ctx context.Context, folderID int, seen seenFiles, observedAt time.Time) (bool, error) {
	if len(seen.paths) == 0 {
		return true, nil
	}
	tag, err := r.pool.Exec(ctx, `UPDATE media_files mf SET updated_at = GREATEST(mf.updated_at, $5), missing_since = NULL
		FROM unnest($2::text[], $3::bigint[], $4::timestamptz[]) AS seen(path, size, modified_at)
		WHERE mf.media_folder_id = $1 AND mf.file_path = seen.path AND (mf.missing_since IS NULL
			OR (mf.updated_at < $5 AND mf.extra_id IS NOT NULL AND mf.file_size = seen.size AND mf.file_modified_at = seen.modified_at))`,
		folderID, seen.paths, seen.sizes, seen.modified, observedAt)
	if err != nil {
		return false, fmt.Errorf("confirming seen files: %w", err)
	}
	return tag.RowsAffected() == int64(len(seen.paths)), nil
}

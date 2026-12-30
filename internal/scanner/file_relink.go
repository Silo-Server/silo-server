package scanner

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
)

// A partial scan of the old path cannot decide whether a failed move
// was abandoned. A successful relink replaces the evidence. A full walk
// can retire the source normally if the destination has disappeared.
func movePending(identity []byte) bool {
	return bytes.Contains(identity, []byte(`"pending_move":`))
}

// Renew even an existing hold before repair or relinking can fail. A full
// scan can sweep a missing source whose last write predates its inventory.
// A successful relink replaces identity_json along with the path.
func (r *FileRepository) holdMoveSource(ctx context.Context, folderID int, moved *scanStateFile) error {
	// UPDATE can evaluate SET before waiting for a row lock. Lock the
	// matching source first so the timestamp includes that wait. Keep the
	// resulting identity for the final write, including the hold itself.
	err := r.pool.QueryRow(ctx, `UPDATE media_files
		SET identity_json = identity_json || '{"pending_move":true}'::jsonb, updated_at = clock_timestamp()
		WHERE id = (
			SELECT id FROM media_files
			WHERE id = $1 AND file_path = $2 AND identity_json = $3::jsonb
			  AND group_key_version = $4 AND content_group_key = $5 AND media_folder_id = $6
			FOR UPDATE
		) RETURNING identity_json`,
		moved.ID, moved.FilePath, moved.IdentityJSON, moved.GroupKeyVersion, moved.ContentGroupKey, folderID).Scan(&moved.IdentityJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("move source changed before relinking")
	}
	if err != nil {
		return fmt.Errorf("holding move source: %w", err)
	}
	return nil
}

// heldMoveMatches reports whether a held move source of the folder recorded
// this size and modification time, so an unhashed file could resume it.
func (r *FileRepository) heldMoveMatches(ctx context.Context, folderID int, size int64, modifiedAt time.Time) (bool, error) {
	var held bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files
		WHERE media_folder_id = $1 AND file_size = $2 AND identity_json ? 'pending_move'
			AND file_modified_at IS NOT DISTINCT FROM $3)`, folderID, size, modifiedAt).Scan(&held)
	return held, err
}

// heldMoveSources lists the paths of the folder's rows that a move holds.
// It runs only after a walk lost track of a move, so it reads them directly.
func (r *FileRepository) heldMoveSources(ctx context.Context, folderID int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT file_path FROM media_files
		WHERE media_folder_id = $1 AND identity_json ? 'pending_move'`, folderID)
	if err != nil {
		return nil, fmt.Errorf("listing held move sources: %w", err)
	}
	paths, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing held move sources: %w", err)
	}
	return paths, nil
}

// A failed repair or relink leaves the selected row at its old path. The walk
// only saw the destination, so cleanup must spare the source for retry.
type moveRecoveryError struct {
	source string
	err    error
}

func (e *moveRecoveryError) Error() string {
	return "recovering move from " + e.source + ": " + e.err.Error()
}
func (e *moveRecoveryError) Unwrap() error { return e.err }

var errScanRecoveryFailed = errors.New("pending file repair failed")

// errFullScanInventoryLost stops a full scan before cleanup when its
// inventory lock session dropped during the walk.
var errFullScanInventoryLost = errors.New("full scan lost its inventory lock; cleanup left for the next scan")

// errMoveDiscoveryFailed reports a relink that failed before it knew its
// source. The walk cannot tell which held move the file would have resumed.
var errMoveDiscoveryFailed = errors.New("looking up the moved file's source failed")

// A failed repair, rejected identity write or failed move invalidates the
// tallies that counted that file. Keep unrelated roots and groups eligible.
type scanWriteConflicts struct {
	mu                sync.Mutex
	moveSources       []string
	rejectedPaths     []string
	locations, groups map[string]bool
	// movesUnsettled reports a relink that failed before it found its
	// source, so this walk cannot show that any held move was abandoned.
	movesUnsettled bool
}

func (c *scanWriteConflicts) record(err error, group fileGroupAssignment) {
	unsettled := errors.Is(err, errMoveDiscoveryFailed)
	move, failedMove := errors.AsType[*moveRecoveryError](err)
	if !unsettled && !failedMove && !errors.Is(err, errScanIdentityChanged) && !errors.Is(err, errScanRecoveryFailed) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The file has no row yet, so its tallies must not reach the snapshots.
	c.movesUnsettled = c.movesUnsettled || unsettled
	if failedMove {
		c.moveSources = append(c.moveSources, move.source)
	}
	if c.locations == nil {
		c.locations = make(map[string]bool)
		c.groups = make(map[string]bool)
	}
	c.rejectedPaths = append(c.rejectedPaths, group.RepresentativePath)
	c.locations[group.ObservedRootPath] = true
	c.groups[group.ContentGroupKey] = true
}

// A rejected file may have joined another group in this walk. Its new
// group also has a stale tally, but other corrections at the same location
// must still be published. Check only rejected paths after the workers finish.
func (c *scanWriteConflicts) exclude(ctx context.Context, repo *FileRepository, folderID int, groups *groupInferenceResult) error {
	if len(c.rejectedPaths) == 0 {
		return nil
	}
	current, err := repo.GetScanStateByFolderAndPaths(ctx, folderID, c.rejectedPaths)
	if err != nil {
		return fmt.Errorf("checking membership after scan conflicts: %w", err)
	}
	for _, file := range current {
		if file.ObservedRootPath != "" {
			c.locations[file.ObservedRootPath] = true
		}
		c.groups[file.ContentGroupKey] = true
	}
	groups.Locations = slices.DeleteFunc(groups.Locations, func(l models.ObservedMediaLocation) bool {
		return c.locations[l.ObservedRootPath]
	})
	groups.ScannedGroups = slices.DeleteFunc(groups.ScannedGroups, func(g models.ScannedMediaGroup) bool {
		return c.groups[g.ContentGroupKey]
	})
	groups.GroupLocations = slices.DeleteFunc(groups.GroupLocations, func(l models.MediaGroupLocation) bool {
		return c.groups[l.ContentGroupKey]
	})
	return nil
}

type leftLocationsKey struct{}

// leftLocations collects the locations a directory scan's relinks left within
// their group, so a bulk move out of a large folder repairs it once.
type leftLocations struct {
	mu    sync.Mutex
	roots map[string]bool
}

func withLeftLocations(ctx context.Context) (context.Context, *leftLocations) {
	left := &leftLocations{roots: make(map[string]bool)}
	return context.WithValue(ctx, leftLocationsKey{}, left), left
}

// noteLeftLocation repairs the location a same-group relink left. A
// directory scan collects it instead and repairs each location once.
func (s *Scanner) noteLeftLocation(ctx context.Context, folderID int, moved *scanStateFile) {
	if left, ok := ctx.Value(leftLocationsKey{}).(*leftLocations); ok {
		left.add(moved.ObservedRootPath)
		return
	}
	if err := repairLeftLocation(ctx, s.fileRepo.Pool(), folderID, moved.ObservedRootPath); err != nil {
		slog.WarnContext(ctx, "scanner: repairing the location a moved file left failed", "component", "scanner",
			"folder_id", folderID, "file_id", moved.ID, "error", err)
	}
}

func (l *leftLocations) add(root string) {
	l.mu.Lock()
	l.roots[root] = true
	l.mu.Unlock()
}

func (s *Scanner) repairLeftLocations(ctx context.Context, left *leftLocations, folderID int) {
	if s.fileRepo != nil {
		left.repair(ctx, s.fileRepo.Pool(), folderID)
	}
}

// repair runs after the scan's missing pass, when the files on record show
// what each location still holds.
func (l *leftLocations) repair(ctx context.Context, pool *pgxpool.Pool, folderID int) {
	// A canceled scan still committed its relinks.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	l.mu.Lock()
	defer l.mu.Unlock()
	for root := range l.roots {
		if err := repairLeftLocation(ctx, pool, folderID, root); err != nil {
			slog.WarnContext(ctx, "scanner: repairing a location moved files left failed", "component", "scanner",
				"folder_id", folderID, "error", err)
		}
	}
}

// relinkMovedFile gives a file that appeared at filePath the row of the file it
// was before a rename or move, so the state keyed to the row's id (markers,
// subtitles and their timing, trickplay, chapter images, downloads) follows the
// file instead of staying on a missing row until the trash sweep deletes it.
//
// A row qualifies when it is in the same library, recorded the same size,
// OSHash and modification time, and its old path is gone from a root that is
// reachable and not empty. When several rows qualify, the one whose old path
// parses to the same title as the new path wins; if that does not single one
// out, nothing is relinked. A copy whose original is still in place or behind
// a dangling symlink and a file under an offline root are new files. The bytes
// are compared by OSHash, which samples the head and tail only, so this is a
// strong heuristic rather than proof.
//
// What the new path says about the title decides the row's links. They stay
// when it parses to the same title, or when its provider ID tags agree with
// the IDs of the title the row is linked to and the episode it names is
// unchanged. Otherwise the row is retitled: it drops its links and goes back
// through matching like a new file, and a missing stand-in row left at the old
// path keeps the old title's links, so that title is held and cleaned up
// exactly as when its file goes missing (see FileRepository.RetitleMovedFile).
//
// Only (false, nil) permits a new insert. A failed relink check must leave
// the destination free so a retry can still preserve the source row.
func (s *Scanner) relinkMovedFile(
	ctx context.Context,
	folder *models.MediaFolder,
	filePath string,
	fileSize int64,
	fileModifiedAt time.Time,
	fileHash string,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	loadExternalSubs func() []ExternalSubtitleInfo,
	scanID string,
) (bool, error) {
	if fileHash == "" {
		// A file too small to hash cannot match a moved row. A larger one
		// whose hash could not be read waits for a later scan only when a
		// held move of the same size and time could be its source; any other
		// unreadable file is indexed as new, as before.
		if fileSize < oshashMinFileSize {
			return false, nil
		}
		held, err := s.fileRepo.heldMoveMatches(ctx, folder.ID, fileSize, normalizeFileModifiedAt(fileModifiedAt))
		if err != nil {
			return false, fmt.Errorf("%w: no hash for %s: checking held moves: %w", errMoveDiscoveryFailed, filePath, err)
		}
		if held {
			return false, fmt.Errorf("%w: no hash for %s", errMoveDiscoveryFailed, filePath)
		}
		return false, nil
	}
	return s.tryRelinkMovedFile(ctx, folder, filePath, fileSize, fileModifiedAt, fileHash, assignment, groupAssignment, loadExternalSubs, nil, scanID)
}

// reclaimStandIn handles a file that appeared at a path held by a retitle's
// stand-in row. When the file is the one the stand-in stands for, back from a
// rename that is now undone, that row takes the path again with the stand-in's
// links (FileRepository.ReclaimStandIn), so nothing derived from its bytes is
// lost. If the missing row the scan read at the path is gone by then, the row
// takes the path the ordinary way.
//
// It reports false only for a file that is certainly not the stand-in's row:
// other bytes, another modification time, or a copy whose original is still in
// place. The caller writes such a file onto the stand-in like any file
// appearing at a missing row's path. When it cannot tell (a database error,
// an old path it cannot probe, or a row that keeps changing under the fence)
// it returns an error, and the caller leaves the file for a later scan:
// writing it onto the stand-in would clear the stand-in and leave the row
// missing for good.
func (s *Scanner) reclaimStandIn(
	ctx context.Context,
	folder *models.MediaFolder,
	filePath string,
	standIn *scanStateFile,
	fileSize int64,
	fileModifiedAt time.Time,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	loadExternalSubs func() []ExternalSubtitleInfo,
	scanID string,
) (bool, error) {
	standInFor, exists, err := s.fileRepo.StandInFor(ctx, standIn.ID)
	switch {
	case err != nil:
		return false, fmt.Errorf("checking stand-in at %s: %w", filePath, err)
	case !exists:
		// The missing row this scan read is gone, perhaps a stand-in the
		// trash sweep took as its file came back; the path is free, so the
		// file looks for its row as any new file does.
		return s.relinkMovedFile(ctx, folder, filePath, fileSize, fileModifiedAt, s.gatherHints(filePath).FileHash, assignment, groupAssignment, loadExternalSubs, scanID)
	case standInFor <= 0 || fileSize != standIn.FileSize:
		// No stand-in, or not the bytes the stand-in's row recorded.
		return false, nil
	}
	fileHash := s.gatherHints(filePath).FileHash
	if fileHash == "" {
		// Only the row the stand-in stands for could take this path. Keep it
		// for the retry; if it cannot be read, keep every held source.
		undecided := fmt.Errorf("hashing %s for its stand-in: %w", filePath, errStandInUndecided)
		row, err := s.fileRepo.GetByID(ctx, standInFor)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errMoveDiscoveryFailed, undecided)
		}
		return false, &moveRecoveryError{source: row.FilePath, err: undecided}
	}
	claim := &standInClaim{row: standIn, forFileID: standInFor}
	// A match can link the row between the candidate read and the reclaim's
	// fence; the second attempt reads the row as it is now.
	for range 2 {
		var reclaimed bool
		reclaimed, err = s.tryRelinkMovedFile(ctx, folder, filePath, fileSize, fileModifiedAt, fileHash, assignment, groupAssignment, loadExternalSubs, claim, scanID)
		if err == nil {
			return reclaimed, nil
		}
		if !errors.Is(err, errStandInFenceLost) {
			break
		}
	}
	return false, fmt.Errorf("reclaiming stand-in at %s: %w", filePath, err)
}

// seriesBaseType is the base type of a series file.
const seriesBaseType = "series"

// errStandInFenceLost reports a reclaim whose row changed after it was read
// while the stand-in still holds the path.
var errStandInFenceLost = errors.New("moved row changed before it could take its stand-in's path")

// errStandInUndecided reports that a scan could not tell whether a file at a
// stand-in's path is the row the stand-in stands for.
var errStandInUndecided = errors.New("cannot tell whether the file is the one its stand-in stands for")

// standInClaim is the stand-in row at the path a file appeared at, and the row
// it stands in for.
type standInClaim struct {
	row       *scanStateFile
	forFileID int
}

// movedFileCandidate is a row whose file left its path with the same bytes as
// the new file. sameTitle reports whether its old path parses to the title the
// new path does.
type movedFileCandidate struct {
	file        *scanStateFile
	identity    pathMatchIdentity
	libraryRoot string
	sameTitle   bool
}

func (s *Scanner) tryRelinkMovedFile(
	ctx context.Context,
	folder *models.MediaFolder,
	filePath string,
	fileSize int64,
	fileModifiedAt time.Time,
	fileHash string,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
	loadExternalSubs func() []ExternalSubtitleInfo,
	standIn *standInClaim,
	scanID string,
) (bool, error) {
	candidates, err := s.fileRepo.MovedFileCandidates(ctx, folder.ID, filePath, fileSize, fileHash)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errMoveDiscoveryFailed, err)
	}
	isStandIn := func(candidate *scanStateFile) bool { return standIn != nil && candidate.ID == standIn.row.ID }
	if slices.ContainsFunc(candidates, func(candidate *scanStateFile) bool {
		return candidate.FilePath == filePath && !isStandIn(candidate)
	}) {
		// The winning scan may have split the folder. Preserve both its
		// file row and its snapshots, just as for a rejected upsert.
		return false, errScanIdentityChanged
	}
	candidates = slices.DeleteFunc(candidates, func(candidate *scanStateFile) bool {
		return isStandIn(candidate) || !sameFileModifiedAt(candidate.FileModifiedAt, fileModifiedAt)
	})
	// A row whose file has no video is never relinked; the file is probed at
	// its new path like a new one.
	if candidates, err = s.dropNoVideoCandidates(ctx, folder, candidates); err != nil {
		return false, fmt.Errorf("%w: %w", errMoveDiscoveryFailed, err)
	}
	if len(candidates) == 0 {
		return false, nil
	}
	configuredPaths, err := s.configuredFolderPaths(ctx, folder)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errMoveDiscoveryFailed, err)
	}
	newIdentity := pathMatchIdentityOf(filePath, folder.Type, assignment.LibraryRootPath)
	same := make([]movedFileCandidate, 0, len(candidates))
	other := make([]movedFileCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		libraryRoot := scopeLibraryRoot(candidate.FilePath, configuredPaths)
		if libraryRoot == "" {
			continue
		}
		identity := pathMatchIdentityOf(candidate.FilePath, folder.Type, libraryRoot)
		c := movedFileCandidate{
			file:        candidate,
			identity:    identity,
			libraryRoot: libraryRoot,
			sameTitle:   sameTitle(candidate, identity, groupAssignment, newIdentity),
		}
		if c.sameTitle {
			same = append(same, c)
		} else {
			other = append(other, c)
		}
	}
	probe := newMovedFileProbe()
	var picked movedFileCandidate
	if standIn != nil {
		// Only the row the stand-in stands for may take its path back. A
		// row whose old path still holds the file makes this one a copy, new
		// to the stand-in's title; a path whose state cannot be read decides
		// nothing.
		i := slices.IndexFunc(append(same, other...), func(c movedFileCandidate) bool { return c.file.ID == standIn.forFileID })
		if i < 0 {
			return false, nil
		}
		picked = append(same, other...)[i]
		switch probe.state(ctx, picked) {
		case fileStillThere:
			return false, nil
		case fileStateUnknown:
			// Keep the row the stand-in stands for until a scan can decide.
			return false, &moveRecoveryError{source: picked.file.FilePath, err: errStandInUndecided}
		}
	} else {
		var ok bool
		if picked, ok = pickMovedFile(ctx, same, other, probe); !ok {
			return false, nil
		}
	}
	moved := picked.file
	// Another library may have indexed the destination first. The ordinary
	// upsert can transfer that row without claiming the old path for a move
	// that would fail the unique file_path constraint.
	occupied, err := s.fileRepo.destinationInOtherLibrary(ctx, folder.ID, filePath)
	if err != nil {
		return false, &moveRecoveryError{source: moved.FilePath, err: err}
	}
	if occupied {
		return false, nil
	}
	if err := s.fileRepo.holdMoveSource(ctx, folder.ID, moved); err != nil {
		return false, &moveRecoveryError{source: moved.FilePath, err: err}
	}
	// A folder scan may move the row again before an earlier rename's
	// provider check commits. The destination has no record of that check.
	pending := providerCheckPending(moved)
	if pending {
		if err := retryDeparture(ctx, s.fileRepo.Pool(), folder, moved); err != nil {
			return false, &moveRecoveryError{source: moved.FilePath, err: err}
		}
	}
	// A subtree retry may not cover the source group. Keep its departure
	// on the destination until both checks have succeeded.
	directoryRetry := pending && scanID == ""
	if directoryRetry {
		scanID = rand.Text()
	}
	departure := departedGroup(moved, groupAssignment, scanID != "")
	if scanID != "" {
		groupAssignment, err = withProviderCheck(groupAssignment, departure, scanID)
		if err != nil {
			return false, &moveRecoveryError{source: moved.FilePath, err: err}
		}
	}

	mf := models.MediaFile{MediaFolderID: folder.ID, FilePath: filePath}
	mf.ExternalSubtitles = externalSubtitleModels(loadExternalSubs())
	var relinked, keepLinks, reclaimed bool
	if standIn != nil {
		populateScanIdentity(&mf, filePath, folder.Type, assignment, groupAssignment, nil)
		var standInGone bool
		reclaimed, standInGone, err = s.fileRepo.ReclaimStandIn(ctx, standIn.row.ID, moved, mf)
		switch {
		case err != nil:
			return false, &moveRecoveryError{source: moved.FilePath, err: err}
		case reclaimed:
			relinked = true
		case standInGone:
			// The trash sweep took the stand-in as its file came back, so
			// the row takes the free path the ordinary way.
			standIn = nil
			mf = models.MediaFile{MediaFolderID: folder.ID, FilePath: filePath, ExternalSubtitles: mf.ExternalSubtitles}
		default:
			return false, &moveRecoveryError{source: moved.FilePath, err: errStandInFenceLost}
		}
	}
	if !reclaimed {
		relinked, keepLinks, err = s.relinkOrRetitle(ctx, folder, &mf, picked, newIdentity, assignment, groupAssignment)
		if err != nil {
			return false, &moveRecoveryError{source: moved.FilePath, err: err}
		}
	}
	if !relinked {
		// The source changed or another scan took the destination.
		// Neither importing a new row nor publishing our old inference
		// is safe. Leave the source for a retry if it is still there.
		return false, &moveRecoveryError{source: moved.FilePath, err: errScanIdentityChanged}
	}
	mf.ID = moved.ID
	slog.InfoContext(ctx, "scanner: moved file kept its row", "component", "scanner",
		"folder_id", folder.ID,
		"file_id", moved.ID,
		"from", moved.FilePath,
		"to", filePath,
		"rematch", !reclaimed && !keepLinks,
		"reclaimed", reclaimed,
	)
	if err := s.enqueueMetadataWork(ctx, folder, &mf); err != nil {
		// The row has moved; a failed enqueue must not make the caller
		// insert the file a second time. The scan's queue sync covers it.
		slog.WarnContext(ctx, "scanner: enqueueing metadata work for moved file failed", "component", "scanner",
			"folder_id", folder.ID,
			"path", filePath,
			"error", err,
		)
	}
	if departure != nil {
		// The destination may be the only event. Repair the old group
		// now, with the old key still on the moved row if this fails.
		if err := reconcileDepartedSnapshot(ctx, s.fileRepo.Pool(), folder, departure); err != nil {
			return false, fmt.Errorf("%w: %w", errScanRecoveryFailed, err)
		}
	} else if moved.ObservedRootPath != "" && moved.ObservedRootPath != groupAssignment.ObservedRootPath {
		// The row left its location within its group, so no departure
		// repairs that location.
		s.noteLeftLocation(ctx, folder.ID, moved)
	}
	if directoryRetry {
		current := scanStateFromMediaFile(&mf)
		if err := recheckGroupSnapshot(ctx, s.fileRepo.Pool(), folder, current, &current.IdentityJSON); err != nil {
			return false, fmt.Errorf("%w: %w", errScanRecoveryFailed, err)
		}
	}
	return true, nil
}

// A directory scan reconciles all its groups together. A single-file
// change needs to remember the group it left when it writes the new key.
func departedGroup(previous *scanStateFile, next fileGroupAssignment, singleFile bool) *scanStateFile {
	if singleFile && previous != nil && previous.transferFrom == 0 && previous.ContentGroupKey != "" &&
		(previous.ContentGroupKey != next.ContentGroupKey || previous.GroupKeyVersion != next.GroupKeyVersion) {
		return previous
	}
	return nil
}

// relinkOrRetitle moves picked's row to mf.FilePath, keeping its links when
// the new path names its title and retitling it otherwise.
func (s *Scanner) relinkOrRetitle(
	ctx context.Context,
	folder *models.MediaFolder,
	mf *models.MediaFile,
	picked movedFileCandidate,
	newIdentity pathMatchIdentity,
	assignment fileRootAssignment,
	groupAssignment fileGroupAssignment,
) (relinked, keepLinks bool, err error) {
	moved := picked.file
	keepLinks = picked.sameTitle
	if !keepLinks {
		next := *mf
		populateScanIdentity(&next, mf.FilePath, folder.Type, assignment, groupAssignment, nil)
		keepLinks, err = s.matchKeepsLinkedTitle(ctx, moved, picked.identity, newIdentity, groupAssignment, &next)
		if err != nil {
			return false, false, err
		}
	}
	if keepLinks {
		populateScanIdentity(mf, mf.FilePath, folder.Type, assignment, groupAssignment, moved)
		relinked, err = s.fileRepo.RelinkMovedFile(ctx, moved, *mf)
		return relinked, true, err
	}
	// The variant hints describe the new title, so none come from the old
	// row's import.
	populateScanIdentity(mf, mf.FilePath, folder.Type, assignment, groupAssignment, nil)
	relinked, err = s.fileRepo.RetitleMovedFile(ctx, moved, *mf)
	return relinked, false, err
}

// sameTitle reports whether a vanished row's old path names the title the new
// path does. Rows stored under an older group key scheme cannot be compared by
// key with the current scan's, which would read every rename in the first scan
// after a scheme change as a title change, so for them the path identity
// decides alone.
func sameTitle(candidate *scanStateFile, identity pathMatchIdentity, assignment fileGroupAssignment, newIdentity pathMatchIdentity) bool {
	if candidate.BaseType != assignment.BaseType || identity != newIdentity {
		return false
	}
	return candidate.GroupKeyVersion != assignment.GroupKeyVersion || candidate.ContentGroupKey == assignment.ContentGroupKey
}

// pickMovedFile chooses the row a new file takes over among the rows with its
// bytes whose old paths are gone (see movedFileProbe). One such row is the
// file. Among several, a row whose old path names the same title is the
// better claim, but only when exactly one does: picking between equal claims
// could hand one file's state to the other. Same-title rows are probed first
// and probing stops once the pick is settled, so rows that cannot change it
// cost no file system probe.
func pickMovedFile(ctx context.Context, same, other []movedFileCandidate, probe *movedFileProbe) (movedFileCandidate, bool) {
	picked, found := movedFileCandidate{}, false
	for _, c := range same {
		if probe.state(ctx, c) != fileGone {
			continue
		}
		if found {
			return movedFileCandidate{}, false
		}
		picked, found = c, true
	}
	if found {
		return picked, true
	}
	for _, c := range other {
		if probe.state(ctx, c) != fileGone {
			continue
		}
		if found {
			return movedFileCandidate{}, false
		}
		picked, found = c, true
	}
	return picked, found
}

// movedFileState is what a probe learned about a candidate's old path.
type movedFileState int

const (
	fileStateUnknown movedFileState = iota
	fileGone
	fileStillThere
)

// movedFileProbe probes candidates' old paths for one moved-file lookup,
// probing each library root once.
type movedFileProbe struct {
	roots       map[string]bool
	directories rootcheck.DirectoryProbeCache
}

func newMovedFileProbe() *movedFileProbe {
	return &movedFileProbe{roots: make(map[string]bool)}
}

// state reports whether a candidate's old path is gone from a library root
// that answers and still holds entries. An unreachable root, or an empty one
// (the signature of a lost mount), says nothing about whether the file is
// still there, and neither does a dangling symlink on the path or a probe that
// fails or times out. All checks go through rootcheck's bounded, per-path
// coalesced probe, so a dead mount anywhere on the path cannot hang a scan
// worker. The root gets the scan's library-root bounds: a share that lists its
// root slowly is reachable to the scan, so it must be here too, or the move is
// lost to a new row.
func (p *movedFileProbe) state(ctx context.Context, c movedFileCandidate) movedFileState {
	healthy, probed := p.roots[c.libraryRoot]
	if !probed {
		root := p.directories.Probe(ctx, c.libraryRoot)
		healthy = root.Reachable && !root.Empty
		p.roots[c.libraryRoot] = healthy
	}
	if !healthy {
		return fileStateUnknown
	}
	switch rootcheck.ProbeWithTimeout(ctx, c.file.FilePath, rootcheck.DefaultProbeTimeout).ErrorCode {
	case rootcheck.ErrCodeNotFound:
		// Stat follows symlinks. A dangling file or directory link can
		// look like a move and give a backup the original's manual edits.
		// Moving the last file out of a folder empties it, linked or not.
		missing, emptied := p.directories.FileAbsence(ctx, c.file.FilePath, c.libraryRoot)
		if missing || emptied != nil {
			return fileGone
		}
		return fileStateUnknown
	case rootcheck.ErrCodeNotDirectory:
		// The probe expects a directory, so a file that is still there
		// reports as one that is not.
		return fileStillThere
	default:
		return fileStateUnknown
	}
}

// matchKeepsLinkedTitle reports whether a rename that changed the parsed
// title still leaves the row's links right: matching the new path would link
// it to the title it is linked to now, as far as the catalog can tell without
// asking a provider. It follows createOrFindSkeleton in internal/metadata,
// step for step, with the provider IDs the scan stores on the file's group
// (naming.GroupIdentity, the same evidence matching reads):
//
//  1. a confirmed claim on the new content group, then on the new content
//     root, names the title;
//  2. for a series, a title already linked to another file under the new
//     observed root;
//  3. otherwise the tagged IDs: the first catalog item they name
//     (ItemRepository.GetByExternalID), if matched and not contradicted on
//     the first ID both carry in the type's anchor precedence
//     (catalog.IdentityProviderIDsContradict), else a matched item at the
//     tags' anchored content ID.
//
// Whatever cannot be known locally means a rematch: an operator override on
// the new path or group, a series file directly in the library root, a path
// without tags and claims, or a different season, episode, air date, or
// episode range. Adding {tmdb-…}, {imdb-…}, or {tvdb-…} tags to a correctly
// matched library is the common case, and keeping its links spares a rematch
// that would only find the same title and, on the way, clear the file's
// detected markers.
func (s *Scanner) matchKeepsLinkedTitle(ctx context.Context, moved *scanStateFile, oldIdentity, newIdentity pathMatchIdentity, group fileGroupAssignment, next *models.MediaFile) (bool, error) {
	if moved.ContentID == "" || moved.BaseType != group.BaseType || group.Overridden || !sameEpisodeIdentity(oldIdentity, newIdentity) {
		return false, nil
	}
	if override, err := s.groupOverrideRepo.Get(ctx, next.MediaFolderID, next.GroupKeyVersion, next.ContentGroupKey); err != nil || override != nil {
		return false, err
	}
	rootPath := next.CanonicalRootPath
	if naming.TaggedAsAnotherMovie(next.FilePath, group.EvidenceJSON) {
		rootPath = "" // The folder's claim is another movie's.
	}
	resolved, err := s.fileRepo.ClaimedContentID(ctx, next.MediaFolderID, next.GroupKeyVersion, next.ContentGroupKey, rootPath)
	if err != nil || resolved != "" {
		return resolved == moved.ContentID, err
	}
	itemType := strings.ToLower(strings.TrimSpace(group.BaseType))
	if itemType == seriesBaseType {
		if filepath.Clean(next.ObservedRootPath) == filepath.Clean(next.FilePath) {
			return false, nil
		}
		// Matching runs for the row once it is unlinked, so the row itself
		// is never its own sibling.
		resolved, err = s.fileRepo.FindOtherContentIDByObservedRootPath(ctx, next.MediaFolderID, next.ObservedRootPath, itemType, moved.ID)
		if err != nil || resolved != "" {
			return resolved == moved.ContentID, err
		}
	}
	tagged := map[string]string{contentid.ProviderTMDB: group.TmdbID, contentid.ProviderIMDB: group.ImdbID, contentid.ProviderTVDB: group.TvdbID}
	if group.TmdbID == "" && group.ImdbID == "" && group.TvdbID == "" {
		return false, nil
	}
	existing, err := s.itemRepo.GetByExternalID(ctx, group.TmdbID, group.ImdbID, group.TvdbID, itemType)
	switch {
	case errors.Is(err, catalog.ErrItemNotFound):
	case err != nil:
		return false, err
	default:
		identity, matched, found, err := s.fileRepo.ItemIdentity(ctx, existing.ContentID)
		if err != nil {
			return false, err
		}
		if found && matched && !catalog.IdentityProviderIDsContradict(itemType, tagged, identity) {
			return existing.ContentID == moved.ContentID, nil
		}
	}
	ids := contentid.ProviderIDs{Tmdb: group.TmdbID, Imdb: group.ImdbID, Tvdb: group.TvdbID}
	anchored, ok := contentid.ForMovie(ids)
	if itemType == seriesBaseType {
		anchored, ok = contentid.ForSeries(ids)
	}
	if !ok || anchored != moved.ContentID {
		return false, nil
	}
	_, matched, found, err := s.fileRepo.ItemIdentity(ctx, anchored)
	return found && matched, err
}

// sameEpisodeIdentity compares the parts of two path identities that pick an
// episode within a title.
func sameEpisodeIdentity(a, b pathMatchIdentity) bool {
	return a.hints.SeasonNum == b.hints.SeasonNum &&
		a.hints.SeasonKnown == b.hints.SeasonKnown &&
		a.hints.EpisodeNum == b.hints.EpisodeNum &&
		a.hints.AirDate == b.hints.AirDate &&
		a.episodeStart == b.episodeStart &&
		a.episodeEnd == b.episodeEnd
}

// pathFolderIDs returns the provider ID tags parsed from each component of the
// path below the library root, the file name without its extension included.
func pathFolderIDs(filePath, libraryRoot string) []*naming.FolderIDHints {
	rel, err := filepath.Rel(libraryRoot, filePath)
	if err != nil {
		rel = filePath
	}
	rel = strings.TrimSuffix(rel, filepath.Ext(rel))
	var out []*naming.FolderIDHints
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if hints := naming.ParseFolderIDs(part); hints != nil {
			out = append(out, hints)
		}
	}
	return out
}

// pathMatchIdentity is what the metadata matchers read from a file's path
// besides its content group: the parsed filename hints, the episode range, and
// the provider ID tags on the path below the library root. Two paths with the
// same value match to the same title, so a file moving between them can keep
// its links. The range is parsed from the path alone: a range an import
// recorded on the old row says nothing about what the new name declares.
type pathMatchIdentity struct {
	hints                    naming.FilenameHints
	episodeStart, episodeEnd int
	ids                      string
}

func pathMatchIdentityOf(filePath, folderType, libraryRoot string) pathMatchIdentity {
	var identity pathMatchIdentity
	if hints := naming.ParseFilename(filePath, folderType, libraryRoot); hints != nil {
		identity.hints = *hints
	}
	if variant := naming.ParseVariantHints(filePath, folderType, libraryRoot); variant != nil {
		identity.episodeStart, identity.episodeEnd = variant.MultiEpisodeStart, variant.MultiEpisodeEnd
	}
	var ids []string
	for _, hints := range pathFolderIDs(filePath, libraryRoot) {
		ids = append(ids, "tmdb:"+hints.TmdbID, "imdb:"+hints.ImdbID, "tvdb:"+hints.TvdbID)
	}
	slices.Sort(ids)
	identity.ids = strings.Join(slices.Compact(ids), ",")
	return identity
}

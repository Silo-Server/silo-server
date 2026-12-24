package scanner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
)

// This file settles which item a book on disk is, before anything in the book is
// read: what its info files last said decides how they are read. The transaction
// that publishes the book settles it again under its locks, and the book starts
// over when the answer changed. See docs/architecture/audiobook-metadata.md.

// bookHome is the item a book belongs to.
type bookHome struct {
	contentID string          // "" for a book of its own
	here      bool            // an ebook's row is present at its path
	joined    bool            // an ebook is a new format of the item
	last      *storedBookInfo // the last read of the book applied to the item, nil for none
	// left are the item's rows at the place the book was moved from. Their files
	// are gone from there.
	left []*models.MediaFile
}

func (h bookHome) same(other bookHome) bool {
	if h.last != nil && other.last != nil {
		return h.contentID == other.contentID && h.last.root == other.last.root && h.last.updatedAt.Equal(other.last.updatedAt)
	}
	return h.contentID == other.contentID && h.last == other.last
}

// errBookMoved reports that a book's home is not the one it was read for.
var errBookMoved = errors.New("book changed during scan")

// maxBookSettleTries bounds how often a book starts over in one scan.
const maxBookSettleTries = 5

type bookQueryer interface {
	fileQueryer
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// bookProbes tells for one scan whether indexed files are gone, and which of the
// files its walk found was moved. It shares what it learned about folders and
// files. The zero value is ready to use. Load it before a transaction asks: a scan
// that waits for a second connection while it holds one can wait forever.
type bookProbes struct {
	directories rootcheck.DirectoryProbeCache
	loadRoots   sync.Once
	roots       []string
	rootsErr    error

	// Of an ebook scan: the files its walk found, and by path the companions
	// among them. A companion is a PDF that came with an audiobook, unless it is
	// a book that was moved there.
	walked     []string
	companions map[string]bool

	mu       sync.Mutex
	newFiles map[fileStamp][]string // walked files the library does not have at their path
}

// fileStamp is what tells that a file is the one that was indexed elsewhere.
type fileStamp struct {
	size       int64
	modifiedAt time.Time
}

func stampOf(size int64, modifiedAt time.Time) fileStamp {
	return fileStamp{size, normalizeFileModifiedAt(modifiedAt).UTC()}
}

// statFiles returns the stamps of the files at paths. One that cannot be read is
// left out.
func statFiles(ctx context.Context, paths []string) (map[string]fileStamp, error) {
	stamps := make(map[string]fileStamp, len(paths))
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(ebookScanWorkers())
	for _, path := range paths {
		group.Go(func() error {
			if info, err := fspath.Stat(path); err == nil {
				mu.Lock()
				defer mu.Unlock()
				stamps[path] = stampOf(info.Size(), info.ModTime())
			}
			return ctx.Err()
		})
	}
	return stamps, group.Wait()
}

func (p *bookProbes) isCompanion(path string) bool {
	_, companion := p.companions[path]
	return companion
}

// takes reports whether file is the one that the vanished row's file became. The
// walk can have found exact copies of it. One that is no companion goes first, then
// the only one with the row's file name. Otherwise none of them takes the row. A
// scan of one file does not look for copies.
func (p *bookProbes) takes(ctx context.Context, q bookQueryer, file, row *models.MediaFile) (bool, error) {
	copies, err := p.copiesOf(ctx, q, file)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(copies, func(path string) bool { return !p.isCompanion(path) }) {
		copies = slices.DeleteFunc(copies, p.isCompanion)
	}
	if len(copies) > 1 {
		copies = slices.DeleteFunc(copies, func(path string) bool { return filepath.Base(path) != filepath.Base(row.FilePath) })
	}
	return len(copies) == 1 && copies[0] == file.FilePath, nil
}

// copiesOf returns file and the exact copies of it that the walk found and the
// library does not have at their path. A copy that is back where it went missing
// from has a row to return to, unless the row has no claim on its item any more.
// Every worker that asks before the first has the answer reads the walked files too.
func (p *bookProbes) copiesOf(ctx context.Context, q bookQueryer, file *models.MediaFile) ([]string, error) {
	p.mu.Lock()
	known := p.newFiles != nil
	p.mu.Unlock()
	left := make(map[string]fileStamp) // by path without a present row, what went missing there
	if !known {
		// Not under the lock: who waits for it can hold the connection this needs.
		//nolint:rowserrcheck // pgx.ForEachRow checks Err
		rows, err := q.Query(ctx, `
			SELECT path, COALESCE(mf.file_size, 0), COALESCE(mf.file_modified_at, 'epoch')
			FROM unnest($2::text[]) AS path LEFT JOIN media_files mf ON mf.media_folder_id = $1 AND mf.file_path = path
				AND (mf.missing_since IS NULL OR NOT `+heldElsewhereSQL+`)
			WHERE mf.id IS NULL OR mf.missing_since IS NOT NULL`,
			file.MediaFolderID, p.walked)
		if err != nil {
			return nil, fmt.Errorf("find new ebooks: %w", err)
		}
		var path string
		var size int64
		var modifiedAt time.Time
		if _, err := pgx.ForEachRow(rows, []any{&path, &size, &modifiedAt}, func() error {
			left[path] = stampOf(size, modifiedAt)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("find new ebooks: %w", err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.newFiles == nil {
		stamps, err := statFiles(ctx, slices.Collect(maps.Keys(left)))
		if err != nil {
			return nil, err
		}
		p.newFiles = make(map[fileStamp][]string)
		for path, stamp := range stamps {
			if stamp != left[path] {
				p.newFiles[stamp] = append(p.newFiles[stamp], path)
			}
		}
	}
	copies := slices.Clone(p.newFiles[stampOf(file.FileSize, *file.FileModifiedAt)])
	if !slices.Contains(copies, file.FilePath) {
		copies = append(copies, file.FilePath)
	}
	return copies, nil
}

// load reads the library's roots, once.
func (p *bookProbes) load(ctx context.Context, s *Scanner, folder *models.MediaFolder) error {
	p.loadRoots.Do(func() {
		p.roots, p.rootsErr = s.configuredFolderPaths(ctx, folder)
	})
	return p.rootsErr
}

// gone reports whether a file indexed at path since indexedAt is gone from there,
// which tells a move from a second copy. It is not when its library root is
// unreachable or empty, or a folder above it may be a mount that dropped.
func (p *bookProbes) gone(ctx context.Context, s *Scanner, folder *models.MediaFolder, path string, indexedAt time.Time) (bool, error) {
	if err := p.load(ctx, s, folder); err != nil {
		return false, err
	}
	libraryRoot := scopeLibraryRoot(path, p.roots)
	if libraryRoot == "" {
		libraryRoot = string(filepath.Separator) // the library no longer has the root the file was in
	} else if root := p.directories.Probe(ctx, libraryRoot); !root.Reachable || root.Empty {
		return false, ctx.Err()
	}
	missing, emptyAncestor := p.directories.FileAbsence(ctx, path, libraryRoot)
	// Emptying a directory after the file was first cataloged advances its mtime.
	// A dropped mount exposes the underlying directory, which predates the files
	// cataloged on the mount.
	return missing && (emptyAncestor == nil || emptyAncestor.ModTime().After(indexedAt)), ctx.Err()
}

// allGone reports whether the files of all rows are gone.
func (p *bookProbes) allGone(ctx context.Context, s *Scanner, folder *models.MediaFolder, rows []*models.MediaFile) (bool, error) {
	for _, row := range rows {
		if gone, err := p.gone(ctx, s, folder, row.FilePath, row.CreatedAt); err != nil || !gone {
			return false, err
		}
	}
	return true, nil
}

// bookRows loads the items' rows in this library in one query, for each the
// latest first.
func bookRows(ctx context.Context, q bookQueryer, folderID int, contentIDs ...string) (map[string][]*models.MediaFile, error) {
	out := make(map[string][]*models.MediaFile, len(contentIDs))
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `
		SELECT id, content_id, file_path, file_size, file_modified_at, missing_since, created_at,
			canonical_root_path, observed_root_path, COALESCE(presentation_part_total, 0)
		FROM media_files WHERE content_id = ANY($1) AND media_folder_id = $2
		ORDER BY missing_since DESC NULLS FIRST, updated_at DESC, id DESC
	`, contentIDs, folderID)
	if err != nil {
		return nil, fmt.Errorf("read files of books: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var file models.MediaFile
		if err := rows.Scan(&file.ID, &file.ContentID, &file.FilePath, &file.FileSize, &file.FileModifiedAt, &file.MissingSince, &file.CreatedAt,
			&file.CanonicalRootPath, &file.ObservedRootPath, &file.PresentationPartTotal); err != nil {
			return nil, fmt.Errorf("read files of books: %w", err)
		}
		out[file.ContentID] = append(out[file.ContentID], &file)
	}
	return out, rows.Err()
}

// audiobookFolders returns for each item the folders it is at or went missing from,
// the latest first, each as the rows its last read wrote, the latest first. An item
// has several when an admin merged books. A folder its book was moved from has lost
// its claim, and an item without any claim has only its latest one. The rows of parts
// removed before the last read of a folder stay for a while and are left out.
func audiobookFolders(ctx context.Context, q bookQueryer, folderID int, contentIDs ...string) (map[string][][]*models.MediaFile, error) {
	rows, err := bookRows(ctx, q, folderID, contentIDs...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	type claim struct{ ContentID, Root string }
	claimed, err := q.Query(ctx, `SELECT content_id, canonical_root_path FROM media_item_roots WHERE media_folder_id = $1 AND content_id = ANY($2)`,
		folderID, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("read roots of books: %w", err)
	}
	claims, err := pgx.CollectRows(claimed, pgx.RowToStructByPos[claim])
	if err != nil {
		return nil, fmt.Errorf("read roots of books: %w", err)
	}
	folders := make(map[string][][]*models.MediaFile, len(rows))
	for id, left := range rows {
		for len(left) > 0 {
			inFolder := func(row *models.MediaFile) bool { return row.ObservedRootPath == left[0].ObservedRootPath }
			folder := slices.DeleteFunc(slices.Clone(left), func(row *models.MediaFile) bool { return !inFolder(row) })
			left = slices.DeleteFunc(slices.Clone(left), inFolder)
			if len(folders[id]) == 0 || folder[0].MissingSince == nil || slices.Contains(claims, claim{id, folder[0].CanonicalRootPath}) {
				folders[id] = append(folders[id], folder[:min(len(folder), max(folder[0].PresentationPartTotal, 1))])
			}
		}
	}
	return folders, nil
}

// settleAudiobook returns the home of the audiobook at folderPath, whose canonical
// path is physical, with the audio files files:
//
//  1. the item whose rows are at this place, or went missing from it and are of
//     these very files;
//  2. the item whose files are these files, moved here (findMovedAudiobook);
//  3. an item that went missing from this place with other files. A place the item
//     left before is no claim: what is here now is another book;
//  4. the item of the same recording, once book was read (findAudiobookDuplicate).
//
// The last read is that of this folder, or of the one the book was moved from. The
// other folders of a merged item have reads of their own.
func (s *Scanner) settleAudiobook(ctx context.Context, q bookQueryer, folder *models.MediaFolder, probes *bookProbes, folderPath, physical string, files []audiobookDiskFile, book *parsedAudiobook) (home bookHome, err error) {
	here, former, err := s.audiobooksAtPlace(ctx, q, folder.ID, folderPath, physical, files)
	if err != nil {
		return home, fmt.Errorf("find audiobook by its place: %w", err)
	}
	home.contentID = here.contentID
	readAt := cmp.Or(here.root, folderPath)
	folders, err := audiobookFolders(ctx, q, folder.ID, former...)
	if err != nil {
		return home, err
	}
	back := func(sameFiles bool) {
		for _, id := range former {
			at := slices.IndexFunc(folders[id], func(rows []*models.MediaFile) bool { return rows[0].CanonicalRootPath == physical })
			// Any folder of a merged item is back when it holds the files it had. A
			// folder the book was moved from is not among them.
			if at >= 0 && sameAudiobookFiles(folders[id][at], files) || !sameFiles && (len(folders[id]) == 0 || at == 0) {
				home.contentID = id
				if at >= 0 {
					readAt = folders[id][at][0].ObservedRootPath
				}
				return
			}
		}
	}
	back(true)
	if home.contentID == "" {
		if home.contentID, home.left, err = s.findMovedAudiobook(ctx, q, folder, probes, files); err != nil {
			return home, fmt.Errorf("find moved audiobook: %w", err)
		}
	}
	if home.contentID == "" {
		back(false)
	}
	if home.contentID == "" && book != nil {
		if home.contentID, home.left, err = s.findAudiobookDuplicate(ctx, q, folder, probes, book); err != nil {
			return home, fmt.Errorf("find audiobook by its credits: %w", err)
		}
	}
	if len(home.left) > 0 {
		readAt = home.left[0].ObservedRootPath
	}
	if home.contentID != "" {
		home.last, err = loadBookInfo(ctx, q, folder.ID, home.contentID, readAt)
	}
	return home, err
}

// audiobookPlace is an item with a place it is at, by its rows' observed root.
type audiobookPlace struct{ contentID, root string }

// audiobooksAtPlace returns the item whose present rows are at the place of a
// book, and those that were there before: by missing rows or the root's claim.
func (s *Scanner) audiobooksAtPlace(ctx context.Context, q bookQueryer, folderID int, folderPath, physical string, files []audiobookDiskFile) (here audiobookPlace, former []string, err error) {
	rows, err := q.Query(ctx, `
		SELECT known.content_id, known.present, known.root FROM (
			SELECT content_id, missing_since IS NULL AS present, observed_root_path AS root, id FROM media_files
			WHERE media_folder_id = $1 AND canonical_root_path = $2
			UNION ALL
			SELECT content_id, false, '', 0 FROM media_item_roots
			WHERE media_folder_id = $1 AND canonical_root_path = $2
		) known JOIN media_items mi ON mi.content_id = known.content_id
		WHERE mi.type = 'audiobook'
		ORDER BY known.present DESC, known.root = $3 DESC, known.id
	`, folderID, physical, folderPath)
	if err != nil {
		return here, nil, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID      string
		Present bool
		Root    string
	}])
	if err != nil {
		return here, nil, err
	}
	for _, item := range known {
		if item.Present {
			return audiobookPlace{item.ID, item.Root}, nil, nil
		}
		if !slices.Contains(former, item.ID) {
			former = append(former, item.ID)
		}
	}
	// Upgrade books indexed before canonical roots followed symlinks.
	if here.contentID, err = findContentIDByRootPath(ctx, q, folderID, folderPath, "audiobook"); err != nil || here.contentID != "" {
		return here, nil, err
	}
	byFile, present, err := findAudiobookByFilePath(ctx, q, folderID, files)
	if err != nil || present {
		return byFile, nil, err
	}
	if byFile.contentID != "" {
		former = append(former, byFile.contentID)
	}
	return here, former, nil
}

// findMovedAudiobook returns the item of the library whose files are the very
// files given, moved here, with its rows: as many, with the same sizes and
// modification times, and none of them still at its old path. What the files or
// their path say does not matter, since people rename a folder to correct that. It
// returns "" when several items qualify, or none. A copy of a merged item's folder is
// no move while another folder of the item holds the same files.
func (s *Scanner) findMovedAudiobook(ctx context.Context, q bookQueryer, folder *models.MediaFolder, probes *bookProbes, files []audiobookDiskFile) (contentID string, left []*models.MediaFile, err error) {
	if len(files) == 0 {
		return "", nil, nil
	}
	rows, err := q.Query(ctx, bookFilesOfSizeSQL+`
		SELECT DISTINCT content_id FROM mf
		WHERE media_folder_id = $2 AND base_type = 'audiobook' AND file_modified_at = $3 AND content_id <> ''
	`, files[0].Size, folder.ID, normalizeFileModifiedAt(files[0].ModTime))
	if err != nil {
		return "", nil, err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", nil, err
	}
	folders, err := audiobookFolders(ctx, q, folder.ID, candidates...)
	if err != nil {
		return "", nil, err
	}
	for _, id := range candidates {
		held := foldersHolding(folders[id], files)
		if len(held) == 0 {
			continue
		}
		if gone, err := probes.allGone(ctx, s, folder, slices.Concat(held...)); err != nil {
			return "", nil, err
		} else if !gone {
			continue
		}
		if contentID != "" {
			return "", nil, nil
		}
		contentID, left = id, held[0]
	}
	return contentID, left, nil
}

// foldersHolding returns the folders whose rows are those of the very files on disk.
func foldersHolding(folders [][]*models.MediaFile, files []audiobookDiskFile) [][]*models.MediaFile {
	return slices.DeleteFunc(slices.Clone(folders), func(rows []*models.MediaFile) bool { return !sameAudiobookFiles(rows, files) })
}

// sameAudiobookFiles reports whether rows are those of the very files on disk: as
// many, with the same sizes and modification times.
func sameAudiobookFiles(rows []*models.MediaFile, files []audiobookDiskFile) bool {
	if len(rows) != len(files) {
		return false
	}
	left := slices.Clone(files)
	for _, row := range rows {
		i := slices.IndexFunc(left, func(file audiobookDiskFile) bool {
			return file.Size == row.FileSize && sameFileModifiedAt(row.FileModifiedAt, file.ModTime)
		})
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return true
}

// heldElsewhereSQL says that the item of the row mf has the very same file present
// at another path, so the row has no claim on it.
const heldElsewhereSQL = `EXISTS (SELECT 1 FROM media_files other WHERE other.content_id = mf.content_id AND other.id <> mf.id
	AND other.missing_since IS NULL AND other.file_size = mf.file_size
	AND other.file_modified_at IS NOT DISTINCT FROM mf.file_modified_at AND lower(other.container) = lower(mf.container))`

// maxEbookMoveCandidates bounds the rows one ebook file is compared with.
const maxEbookMoveCandidates = 8

// settleEbook returns the home of the ebook file, which book says is read already:
//
//  1. the item whose row is at this path, or went missing from it and is of this
//     very file;
//  2. the item of the one file that was moved here: the same size and
//     modification time, whatever its path or its files say about the book,
//     since people rename a file to correct that. Of several vanished files it is
//     the one of the same name, and of several new ones bookProbes.takes decides;
//  3. the item whose other file went missing from this path, when all of it did;
//  4. once the book was read, the item of a file moved here that was written
//     again: the same size and group key, and no other work named;
//  5. the item another format of the book has.
//
// file carries the group key, "" for a book that no other joins. A sibling format
// must not pick one of several items either, so when several files qualify in 2 or
// 4 the ebook is a book of its own. So is a copy of a file the item still has. A
// companion (bookProbes) is a book only by 1 to 3: what it says about itself is no
// reason to join one.
func (s *Scanner) settleEbook(ctx context.Context, q bookQueryer, folder *models.MediaFolder, probes *bookProbes, file *models.MediaFile, book *parsedEbook) (home bookHome, err error) {
	var former string
	var present, sameFile bool
	err = q.QueryRow(ctx, `
		SELECT mf.content_id, mf.missing_since IS NULL, mf.file_size = $2 AND mf.file_modified_at IS NOT DISTINCT FROM $3
			AND NOT `+heldElsewhereSQL+`
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.file_path = $1 AND mi.type = 'ebook'
	`, file.FilePath, file.FileSize, file.FileModifiedAt).Scan(&former, &present, &sameFile)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return home, fmt.Errorf("find ebook by its path: %w", err)
	}
	atPath := func() (bookHome, error) {
		home.contentID, home.here = former, present
		home.last, err = loadBookInfo(ctx, q, folder.ID, former, file.FilePath)
		return home, err
	}
	if present || sameFile {
		return atPath()
	}
	if probes.isCompanion(file.FilePath) {
		book = nil
	}

	candidates, err := ebookMoveCandidates(ctx, q, file, book)
	if err != nil {
		return home, err
	}
	joins := file.ContentGroupKey != "" && len(candidates) <= maxEbookMoveCandidates
	move := func(sameFile bool) error {
		var moved []*models.MediaFile
		var held []string // items that still have such a file
		for _, candidate := range candidates {
			if candidate.sameFile != sameFile {
				continue
			}
			if gone, err := probes.gone(ctx, s, folder, candidate.row.FilePath, candidate.row.CreatedAt); err != nil {
				return err
			} else if gone {
				moved = append(moved, &candidate.row)
			} else if candidate.row.MissingSince == nil {
				held = append(held, candidate.row.ContentID)
			}
		}
		moved = slices.DeleteFunc(moved, func(row *models.MediaFile) bool { return slices.Contains(held, row.ContentID) })
		if len(moved) == 0 {
			return nil
		}
		if len(moved) > 1 {
			moved = slices.DeleteFunc(moved, func(row *models.MediaFile) bool { return filepath.Base(row.FilePath) != filepath.Base(file.FilePath) })
		}
		takes := len(moved) == 1 && len(candidates) <= maxEbookMoveCandidates
		if takes && sameFile {
			if takes, err = probes.takes(ctx, q, file, moved[0]); err != nil {
				return err
			}
		}
		if !takes {
			joins = false
			return nil
		}
		home.contentID, home.left = moved[0].ContentID, moved
		home.last, err = loadBookInfo(ctx, q, folder.ID, home.contentID, moved[0].FilePath)
		return err
	}
	if err := move(true); err != nil || home.contentID != "" {
		return home, err
	}
	if former != "" {
		rows, err := bookRows(ctx, q, folder.ID, former)
		if err != nil {
			return home, err
		}
		others := slices.DeleteFunc(rows[former], func(row *models.MediaFile) bool { return row.FilePath == file.FilePath })
		if gone, err := probes.allGone(ctx, s, folder, others); err != nil {
			return home, err
		} else if gone {
			return atPath()
		}
	}
	if err := move(false); err != nil || home.contentID != "" || book == nil || !joins {
		return home, err
	}
	home.contentID, err = findEbookByContentGroupKey(ctx, q, file, book)
	home.joined = home.contentID != ""
	return home, err
}

type ebookMoveCandidate struct {
	row      models.MediaFile
	sameFile bool
}

// ebookMoveCandidates returns the rows the file may have been indexed as. Without
// book, or a group key made from an ISBN or a title and an author, only the very
// same file counts.
func ebookMoveCandidates(ctx context.Context, q bookQueryer, file *models.MediaFile, book *parsedEbook) ([]ebookMoveCandidate, error) {
	key, workIDs := "", map[string]string(nil)
	if book != nil {
		workIDs = book.WorkIDs
		if strings.HasPrefix(file.ContentGroupKey, ebookISBNKeyPrefix) || strings.HasPrefix(file.ContentGroupKey, "ebook:title_author:") {
			key = file.ContentGroupKey
		}
	}
	rows, err := q.Query(ctx, bookFilesOfSizeSQL+`
		SELECT mf.id, mf.content_id, mf.file_path, mf.created_at, mf.missing_since, mf.file_modified_at IS NOT DISTINCT FROM $4
		FROM mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $2
		  AND mf.base_type = 'ebook'
		  AND lower(mf.container) = lower($3)
		  AND mf.file_path <> $8
		  AND mi.type = 'ebook'
		  AND `+catalog.MangaChapterExclusionWhere("mi")+`
		  AND (mf.file_modified_at = $4 OR $5 <> '' AND mf.content_group_key = $5 AND mf.group_key_version = $6
			AND NOT `+otherWorkWhere("mf.content_id", "$7")+`)
		ORDER BY 6 DESC, mf.id
		LIMIT $9`, file.FileSize, file.MediaFolderID, file.Container, file.FileModifiedAt, key, file.GroupKeyVersion, workIDs,
		file.FilePath, maxEbookMoveCandidates+1)
	if err != nil {
		return nil, fmt.Errorf("querying ebook move candidates: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c ebookMoveCandidate, err error) {
		err = row.Scan(&c.row.ID, &c.row.ContentID, &c.row.FilePath, &c.row.CreatedAt, &c.row.MissingSince, &c.sameFile)
		return c, err
	})
}

// keepEbookTx puts the row of an ebook that was moved here, or is back, at its path
// and leaves the row and the item otherwise as they are, for a book nobody can read
// yet (bookInfoUnread).
func keepEbookTx(ctx context.Context, tx pgx.Tx, file *models.MediaFile) error {
	if _, err := tx.Exec(ctx, `
		UPDATE media_files SET canonical_root_path = file_path, observed_root_path = file_path, missing_since = NULL, updated_at = NOW()
		WHERE file_path = $1
	`, file.FilePath); err != nil {
		return fmt.Errorf("keep ebook row: %w", err)
	}
	return insertEbookLibraryMembership(ctx, tx, file.ContentID, file.MediaFolderID)
}

// moveEbookRowTx gives the row of a moved file its new path. The row's ID anchors
// reader progress. The row of a missing file at that path makes way: another book is
// there now.
func moveEbookRowTx(ctx context.Context, tx pgx.Tx, id int, path string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_files WHERE file_path = $1 AND id <> $2 AND missing_since IS NOT NULL`, path, id); err != nil {
		return fmt.Errorf("clear path of moved ebook: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_files SET file_path = $2 WHERE id = $1`, id, path); err != nil {
		return fmt.Errorf("move ebook row: %w", err)
	}
	return nil
}

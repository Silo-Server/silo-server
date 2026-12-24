package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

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

// bookProbes tells for one scan whether indexed files are gone. It shares what it
// learned about folders. The zero value is ready to use.
type bookProbes struct {
	directories rootcheck.DirectoryProbeCache
	loadRoots   sync.Once
	roots       []string
	rootsErr    error
}

// gone reports whether a file indexed at path since indexedAt is gone from there,
// which tells a move from a second copy. It is not when its library root is
// unreachable or empty, or a folder above it may be a mount that dropped.
func (p *bookProbes) gone(ctx context.Context, s *Scanner, folder *models.MediaFolder, path string, indexedAt time.Time) (bool, error) {
	p.loadRoots.Do(func() {
		p.roots, p.rootsErr = s.configuredFolderPaths(ctx, folder)
	})
	if p.rootsErr != nil {
		return false, p.rootsErr
	}
	libraryRoot := scopeLibraryRoot(path, p.roots)
	if libraryRoot == "" {
		// The library no longer has the root the file was in.
		_, err := fspath.Lstat(path)
		return errors.Is(err, os.ErrNotExist), nil
	}
	if root := p.directories.Probe(ctx, libraryRoot); !root.Reachable || root.Empty {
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

// presentRows is the present rows outside the place root.
func presentRows(rows []*models.MediaFile, root string) []*models.MediaFile {
	return slices.DeleteFunc(slices.Clone(rows), func(row *models.MediaFile) bool {
		return row.MissingSince != nil || row.CanonicalRootPath == root
	})
}

// settleAudiobook returns the home of the audiobook at folderPath, whose canonical
// path is physical, with the audio files files:
//
//  1. the item whose rows are at this place;
//  2. the item whose files are these files, moved here (findMovedAudiobook);
//  3. an item that went missing from this place. A place the item left before is no
//     claim: what is here now is another book;
//  4. the item of the same recording, once book was read (findAudiobookDuplicate).
func (s *Scanner) settleAudiobook(ctx context.Context, q bookQueryer, folder *models.MediaFolder, probes *bookProbes, folderPath, physical string, files []audiobookDiskFile, book *parsedAudiobook) (home bookHome, err error) {
	here, former, err := s.audiobooksAtPlace(ctx, q, folder.ID, folderPath, physical, files)
	if err != nil {
		return home, fmt.Errorf("find audiobook by its place: %w", err)
	}
	home.contentID = here
	if home.contentID == "" {
		if home.contentID, home.left, err = s.findMovedAudiobook(ctx, q, folder, probes, files); err != nil {
			return home, fmt.Errorf("find moved audiobook: %w", err)
		}
	}
	if home.contentID == "" {
		rows, err := bookRows(ctx, q, folder.ID, former...)
		if err != nil {
			return home, err
		}
		if i := slices.IndexFunc(former, func(id string) bool { return len(rows[id]) == 0 || rows[id][0].CanonicalRootPath == physical }); i >= 0 {
			home.contentID = former[i]
		}
	}
	if home.contentID == "" && book != nil {
		if home.contentID, home.left, err = s.findAudiobookDuplicate(ctx, q, folder, probes, book); err != nil {
			return home, fmt.Errorf("find audiobook by its credits: %w", err)
		}
	}
	if home.contentID != "" {
		home.last, err = loadBookInfo(ctx, q, folder.ID, home.contentID, folderPath, true)
	}
	return home, err
}

// audiobooksAtPlace returns the item whose present rows are at the place of a
// book, and those that were there before: by missing rows or the root's claim.
func (s *Scanner) audiobooksAtPlace(ctx context.Context, q bookQueryer, folderID int, folderPath, physical string, files []audiobookDiskFile) (here string, former []string, err error) {
	rows, err := q.Query(ctx, `
		SELECT known.content_id, known.present FROM (
			SELECT content_id, missing_since IS NULL AS present, id FROM media_files
			WHERE media_folder_id = $1 AND canonical_root_path = $2
			UNION ALL
			SELECT content_id, false, 0 FROM media_item_roots
			WHERE media_folder_id = $1 AND canonical_root_path = $2
		) known JOIN media_items mi ON mi.content_id = known.content_id
		WHERE mi.type = 'audiobook'
		ORDER BY known.present DESC, known.id
	`, folderID, physical)
	if err != nil {
		return "", nil, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID      string
		Present bool
	}])
	if err != nil {
		return "", nil, err
	}
	for _, item := range known {
		if item.Present {
			return item.ID, nil, nil
		}
		if !slices.Contains(former, item.ID) {
			former = append(former, item.ID)
		}
	}
	// Upgrade books indexed before canonical roots followed symlinks.
	if here, err = findContentIDByRootPath(ctx, q, folderID, folderPath, "audiobook"); err != nil || here != "" {
		return here, nil, err
	}
	byFile, present, err := findAudiobookByFilePath(ctx, q, folderID, files)
	if err != nil || present {
		return byFile, nil, err
	}
	if byFile != "" {
		former = append(former, byFile)
	}
	return "", former, nil
}

// findMovedAudiobook returns the item of the library whose files are the very
// files given, moved here, with its rows: as many, with the same sizes and
// modification times, and none of them still at its old path. What the files or
// their path say does not matter, since people rename a folder to correct that. It
// returns "" when several items qualify, or none.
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
	indexed, err := bookRows(ctx, q, folder.ID, candidates...)
	if err != nil {
		return "", nil, err
	}
	for _, id := range candidates {
		last := lastAudiobookFiles(indexed[id])
		if !sameAudiobookFiles(last, files) {
			continue
		}
		if gone, err := probes.allGone(ctx, s, folder, last); err != nil {
			return "", nil, err
		} else if !gone {
			continue
		}
		if contentID != "" {
			return "", nil, nil
		}
		contentID, left = id, last
	}
	return contentID, left, nil
}

// lastAudiobookFiles returns the rows an item's last read wrote, out of files, the
// latest first. The rows of earlier folders, and of parts removed before that read,
// stay for a while. files is empty when a merge took them since the item was found.
func lastAudiobookFiles(files []*models.MediaFile) []*models.MediaFile {
	if len(files) == 0 {
		return nil
	}
	last := slices.DeleteFunc(slices.Clone(files), func(file *models.MediaFile) bool { return file.ObservedRootPath != files[0].ObservedRootPath })
	return last[:min(len(last), max(last[0].PresentationPartTotal, 1))]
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

// maxEbookMoveCandidates bounds the rows one ebook file is compared with.
const maxEbookMoveCandidates = 8

// settleEbook returns the home of the ebook file, which book says is read already:
//
//  1. the item whose row is at this path, or went missing from it and is of this
//     very file;
//  2. the item of the one file that was moved here: the same size and
//     modification time, whatever its path or its files say about the book,
//     since people rename a file to correct that;
//  3. the item whose other file went missing from this path, when all of it did;
//  4. once the book was read, the item of a file moved here that was written
//     again: the same size and group key, and no other work named;
//  5. the item another format of the book has.
//
// file carries the group key, "" for a book that no other joins. A sibling format
// must not pick one of several items either, so when several files qualify in 2 or
// 4 the ebook is a book of its own.
func (s *Scanner) settleEbook(ctx context.Context, q bookQueryer, folder *models.MediaFolder, probes *bookProbes, file *models.MediaFile, book *parsedEbook) (home bookHome, err error) {
	var former string
	var present, sameFile bool
	err = q.QueryRow(ctx, `
		SELECT mf.content_id, mf.missing_since IS NULL, mf.file_size = $2 AND mf.file_modified_at IS NOT DISTINCT FROM $3
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.file_path = $1 AND mi.type = 'ebook'
	`, file.FilePath, file.FileSize, file.FileModifiedAt).Scan(&former, &present, &sameFile)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return home, fmt.Errorf("find ebook by its path: %w", err)
	}
	atPath := func() (bookHome, error) {
		home.contentID, home.here = former, present
		home.last, err = loadBookInfo(ctx, q, folder.ID, former, file.FilePath, false)
		return home, err
	}
	if present || sameFile {
		return atPath()
	}

	candidates, err := ebookMoveCandidates(ctx, q, file, book)
	if err != nil {
		return home, err
	}
	joins := file.ContentGroupKey != "" && len(candidates) <= maxEbookMoveCandidates
	move := func(sameFile bool) error {
		var moved []*models.MediaFile
		for _, candidate := range candidates {
			if candidate.sameFile != sameFile {
				continue
			}
			if gone, err := probes.gone(ctx, s, folder, candidate.row.FilePath, candidate.row.CreatedAt); err != nil {
				return err
			} else if gone {
				moved = append(moved, &candidate.row)
			}
		}
		if len(moved) != 1 || len(candidates) > maxEbookMoveCandidates {
			joins = joins && len(moved) == 0
			return nil
		}
		home.contentID, home.left = moved[0].ContentID, moved
		home.last, err = loadBookInfo(ctx, q, folder.ID, home.contentID, moved[0].FilePath, false)
		return err
	}
	if err := move(true); err != nil || home.contentID != "" {
		return home, err
	}
	if former != "" {
		if rows, err := bookRows(ctx, q, folder.ID, former); err != nil {
			return home, err
		} else if len(presentRows(rows[former], file.FilePath)) == 0 {
			return atPath()
		}
	}
	if err := move(false); err != nil || home.contentID != "" || book == nil || !joins {
		return home, err
	}
	home.contentID, err = findEbookByContentGroupKey(ctx, q, file, book)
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
		SELECT mf.id, mf.content_id, mf.file_path, mf.created_at, mf.file_modified_at IS NOT DISTINCT FROM $4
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
		ORDER BY 5 DESC, mf.id
		LIMIT $9`, file.FileSize, file.MediaFolderID, file.Container, file.FileModifiedAt, key, file.GroupKeyVersion, workIDs,
		file.FilePath, maxEbookMoveCandidates+1)
	if err != nil {
		return nil, fmt.Errorf("querying ebook move candidates: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c ebookMoveCandidate, err error) {
		err = row.Scan(&c.row.ID, &c.row.ContentID, &c.row.FilePath, &c.row.CreatedAt, &c.sameFile)
		return c, err
	})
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

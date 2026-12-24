package scanner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
)

const maxEbookMoveCandidates = 8

// publishEbook writes an ebook read in tx. movedFrom is the path file was
// indexed under before, "" when it did not move.
type publishEbook func(tx pgx.Tx, file *models.MediaFile, movedFrom string) error

type ebookMoveCandidate struct {
	id        int
	contentID string
	path      string
	sameFile  bool // the same size and modification time
	createdAt time.Time
	updatedAt time.Time
}

type ebookMoveProbes struct {
	directories rootcheck.DirectoryProbeCache
	loadRoots   sync.Once
	roots       []string
	rootsErr    error
}

var errEbookMoveChanged = errors.New("ebook move candidate changed during scan")

// relinkMovedEbook runs for a file with fresh metadata before ordinary ebook
// grouping. The old row may still be present in the catalog or held as missing.
// It drops the caller's group lock for filesystem probes and retakes it before
// rechecking the candidate rows and choosing an item. workIDs are the file's.
// publish writes the rest of the read in the transaction that moves the file row;
// it gets the old path.
func (s *Scanner) relinkMovedEbook(ctx context.Context, folder *models.MediaFolder, file models.MediaFile, workIDs map[string]string, group *sync.Mutex, probes *ebookMoveProbes, publish publishEbook) (contentID string, ambiguous bool, err error) {
	if s.fileRepo == nil || s.itemRepo == nil {
		return "", false, nil
	}
	for range 2 {
		candidates, err := s.fileRepo.ebookMoveCandidates(ctx, file, workIDs)
		if err != nil {
			return "", false, err
		}
		if len(candidates) == 0 || len(candidates) > maxEbookMoveCandidates {
			return "", len(candidates) > maxEbookMoveCandidates, nil
		}

		candidate, ambiguous, err := probes.findSource(ctx, s, folder, group, candidates)
		if err != nil {
			return "", false, err
		}
		current, err := s.fileRepo.ebookMoveCandidates(ctx, file, workIDs)
		if err != nil {
			return "", false, err
		}
		// Re-probe if a possible source appeared, disappeared, or changed
		// paths. Version bumps on copies still on disk do not matter.
		if !slices.EqualFunc(candidates, current, func(before, after ebookMoveCandidate) bool {
			return before.id == after.id && before.path == after.path &&
				(before.id != candidate.id || before.updatedAt.Equal(after.updatedAt))
		}) {
			continue
		}
		if candidate.id == 0 {
			return "", ambiguous, nil
		}
		if err := s.fileRepo.moveEbookFile(ctx, candidate, file, publish); err == nil {
			return candidate.contentID, false, nil
		} else if !errors.Is(err, errEbookMoveChanged) {
			return "", false, err
		}
		// A watcher may have marked the old path missing, or another scan
		// may have indexed the new path. Recheck before choosing an item.
	}
	return "", false, errEbookMoveChanged
}

func (p *ebookMoveProbes) findSource(ctx context.Context, s *Scanner, folder *models.MediaFolder, group *sync.Mutex, candidates []ebookMoveCandidate) (ebookMoveCandidate, bool, error) {
	group.Unlock()
	defer group.Lock()

	p.loadRoots.Do(func() {
		p.roots, p.rootsErr = s.configuredFolderPaths(ctx, folder)
	})
	if p.rootsErr != nil {
		return ebookMoveCandidate{}, false, p.rootsErr
	}
	var selected ebookMoveCandidate
	for _, candidate := range candidates {
		libraryRoot := scopeLibraryRoot(candidate.path, p.roots)
		if libraryRoot == "" {
			continue
		}
		root := p.directories.Probe(ctx, libraryRoot)
		if !root.Reachable || root.Empty {
			continue
		}
		missing, emptyAncestor := p.directories.FileAbsence(ctx, candidate.path, libraryRoot)
		if !missing {
			continue
		}
		if emptyAncestor != nil {
			// Emptying the directory after the file was first cataloged
			// advances its mtime. A dropped mount exposes the underlying
			// directory, which predates the files cataloged on the mount.
			mtime := emptyAncestor.ModTime()
			if mtime.IsZero() || !mtime.After(candidate.createdAt) {
				continue
			}
		}
		if selected.sameFile && !candidate.sameFile {
			break
		}
		if selected.id != 0 {
			return ebookMoveCandidate{}, true, ctx.Err()
		}
		selected = candidate
	}
	return selected, false, ctx.Err()
}

// ebookMoveCandidates returns the rows the file at a new path may have been
// indexed as. A row with the file's size and modification time is the same file,
// whatever its path or its files say about the book: people rename a file to correct
// that. Those rows come first. Another row needs the same size and a group key made
// from an ISBN or a title and an author, and an item whose files name no other work.
func (r *FileRepository) ebookMoveCandidates(ctx context.Context, file models.MediaFile, workIDs map[string]string) ([]ebookMoveCandidate, error) {
	key := file.ContentGroupKey
	if !strings.HasPrefix(key, ebookISBNKeyPrefix) && !strings.HasPrefix(key, "ebook:title_author:") {
		key = ""
	}
	rows, err := r.pool.Query(ctx, bookFilesOfSizeSQL+`
		SELECT mf.id, mf.content_id, mf.file_path, mf.file_modified_at IS NOT DISTINCT FROM $8, mf.created_at, mf.updated_at
		FROM mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $2
		  AND mf.base_type = 'ebook'
		  AND lower(mf.container) = lower($3)
		  AND mi.type = 'ebook'
		  AND `+catalog.MangaChapterExclusionWhere("mi")+`
		  AND NOT EXISTS (SELECT 1 FROM media_files dst WHERE dst.file_path = $4)
		  AND (mf.file_modified_at = $8 OR $5 <> '' AND mf.content_group_key = $5 AND mf.group_key_version = $6
			AND NOT `+otherWorkWhere("mf.content_id", "$9")+`)
		ORDER BY 4 DESC, mf.id
		LIMIT $7`, file.FileSize, file.MediaFolderID, file.Container, file.FilePath, key, file.GroupKeyVersion,
		maxEbookMoveCandidates+1, file.FileModifiedAt, workIDs)
	if err != nil {
		return nil, fmt.Errorf("querying ebook move candidates: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c ebookMoveCandidate, err error) {
		err = row.Scan(&c.id, &c.contentID, &c.path, &c.sameFile, &c.createdAt, &c.updatedAt)
		return c, err
	})
}

func (r *FileRepository) moveEbookFile(ctx context.Context, old ebookMoveCandidate, file models.MediaFile, publish publishEbook) error {
	file.ContentID = old.contentID
	return catalog.RetryOnDeadlock(ctx, func() error {
		return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			if err := lockBookInfoTx(ctx, tx, file.MediaFolderID, file.FilePath); err != nil {
				return err
			}
			if err := lockBookFilesTx(ctx, tx, file.ContentID, file.FilePath); err != nil {
				return err
			}
			// Take the path on the original row before upserting. The file
			// ID anchors reader progress, and keeping the content and library
			// links lets the membership insert restore a held added date.
			tag, err := tx.Exec(ctx, `
				UPDATE media_files SET file_path = $2
				WHERE id = $1 AND file_path = $3 AND updated_at = $4`,
				old.id, file.FilePath, old.path, old.updatedAt)
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
				return errEbookMoveChanged
			}
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errEbookMoveChanged
			}
			if _, err := r.UpsertTx(ctx, tx, file); err != nil {
				return err
			}
			if err := insertEbookLibraryMembership(ctx, tx, old.contentID, file.MediaFolderID); err != nil {
				return err
			}
			return publish(tx, &file, old.path)
		})
	})
}

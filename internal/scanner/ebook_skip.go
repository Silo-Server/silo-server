package scanner

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Bound the preload to keep memory and the age of the snapshot independent of
// library size. Each worker still stats its file (and info files) before skipping.
const ebookSkipBatchSize = 500

type ebookSkipFile struct {
	contentID       string
	path            string
	size            int64
	modifiedAt      *time.Time
	groupKeyVersion int
	status          string
	// linked reports whether the item has a membership in the file's library.
	// A scan that stopped between writing the file row and the membership, or
	// lost the item to a concurrent sweep, leaves an unchanged file without
	// one; skipping it would leave the book out of the library for good.
	linked bool
	// mangaSeriesLinked: the item is a manga chapter linked to a series that
	// has a library membership. Only the manga scan reads it.
	mangaSeriesLinked bool
	// infoFingerprint is the info files' and name tags' (bookInfoSource) at
	// the last read, "" for none.
	infoFingerprint string
}

type ebookSkipState map[string][]ebookSkipFile

type ebookScanCandidate struct {
	path      string
	info      bookInfoSource
	skipState ebookSkipState // nil falls back to the per-file check after a preload failure
}

func (r *FileRepository) loadEbookSkipState(ctx context.Context, folderID int, paths []string) (ebookSkipState, error) {
	rows, err := r.pool.Query(ctx, `
  SELECT mf.observed_root_path, COALESCE(mf.content_id, ''), mf.file_path, mf.file_size,
         mf.file_modified_at, mf.group_key_version, COALESCE(mi.status, ''),
         EXISTS (SELECT 1 FROM media_item_libraries mil
                 WHERE mil.content_id = mf.content_id AND mil.media_folder_id = mf.media_folder_id),
         EXISTS (
           SELECT 1 FROM manga_chapters mc
           JOIN media_item_libraries mil ON mil.content_id = mc.series_content_id
           WHERE mc.chapter_content_id = mf.content_id
         ),
         COALESCE(b.fingerprint, '')
  FROM media_files mf
  LEFT JOIN media_items mi ON mi.content_id = mf.content_id
  LEFT JOIN book_info_files b ON b.media_folder_id = mf.media_folder_id AND b.root_path = mf.observed_root_path
  WHERE mf.media_folder_id = $1 AND mf.observed_root_path = ANY($2)
    AND mf.missing_since IS NULL
 `, folderID, paths)
	if err != nil {
		return nil, fmt.Errorf("preload ebook skip state: %w", err)
	}
	defer rows.Close()
	state := make(ebookSkipState, len(paths))
	for rows.Next() {
		var root string
		var file ebookSkipFile
		if err := rows.Scan(&root, &file.contentID, &file.path, &file.size, &file.modifiedAt, &file.groupKeyVersion, &file.status, &file.linked, &file.mangaSeriesLinked, &file.infoFingerprint); err != nil {
			return nil, fmt.Errorf("read ebook skip state: %w", err)
		}
		state[root] = append(state[root], file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read ebook skip state: %w", err)
	}
	return state, nil
}

func unchangedEbookFile(files []ebookSkipFile, path string, size int64, modifiedAt time.Time) (string, bool) {
	if len(files) != 1 {
		return "", false
	}
	file := files[0]
	if file.path != path || file.size != size || file.modifiedAt == nil || !sameFileModifiedAt(file.modifiedAt, modifiedAt) {
		return "", false
	}
	if file.contentID == "" || !file.linked || file.groupKeyVersion != ebookGroupKeyVersion {
		return "", false
	}
	if strings.EqualFold(strings.TrimSpace(file.status), "unmatched") {
		return "", false
	}
	return file.contentID, true
}

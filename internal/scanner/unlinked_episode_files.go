package scanner

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// UnlinkedEpisodeFile is a file that belongs to a series but to no episode, so
// no season lists it.
type UnlinkedEpisodeFile struct {
	FileID      int
	ContentID   string
	Title       string
	Year        int
	LibraryID   int
	LibraryName string
	FilePath    string
}

// unlinkedEpisodeFilesFrom is the row set ListUnlinkedEpisodeFiles and
// CountUnlinkedEpisodeFiles share, so a page and its total apply the same
// filters. $1 is the search.
//
// A pending series has not finished matching, so its files may not be linked
// yet; the unmatched items list names it. One an admin ignored can stay
// pending for good, so its unlinked files count.
// idx_media_files_unlinked serves the probe for each series.
var unlinkedEpisodeFilesFrom = ` FROM media_items mi
	JOIN media_files mf ON mf.content_id = mi.content_id
	JOIN media_folders folders ON folders.id = mf.media_folder_id
	WHERE mi.type = 'series'
	  AND (mi.status <> 'pending' OR mi.match_ignored_at IS NOT NULL)
	  AND mf.content_id IS NOT NULL AND mf.episode_id IS NULL
	  AND mf.extra_id IS NULL
	  AND mf.missing_since IS NULL
	  AND folders.enabled
	  AND ` + catalog.InSomeLibraryWhere("mi.content_id") + `
	  AND ($1 = '' OR strpos(lower(mi.title), lower($1)) > 0
	    OR strpos(lower(mf.file_path), lower($1)) > 0
	    OR strpos(lower(folders.name), lower($1)) > 0)`

// ListUnlinkedEpisodeFiles pages the files that belong to a series but to no
// episode, by series title and then path.
func (r *FileRepository) ListUnlinkedEpisodeFiles(ctx context.Context, search string, limit, offset int) ([]UnlinkedEpisodeFile, error) {
	rows, err := r.pool.Query(ctx, `SELECT mf.id, mi.content_id, mi.title, COALESCE(mi.year, 0), folders.id, folders.name, mf.file_path`+
		unlinkedEpisodeFilesFrom+`
		ORDER BY COALESCE(NULLIF(mi.sort_title, ''), mi.title), mi.content_id, mf.file_path, mf.id
		LIMIT $2 OFFSET $3`, search, limit, max(offset, 0))
	if err != nil {
		return nil, fmt.Errorf("listing unlinked episode files: %w", err)
	}
	defer rows.Close()

	var files []UnlinkedEpisodeFile
	for rows.Next() {
		var f UnlinkedEpisodeFile
		if err := rows.Scan(&f.FileID, &f.ContentID, &f.Title, &f.Year, &f.LibraryID, &f.LibraryName, &f.FilePath); err != nil {
			return nil, fmt.Errorf("scanning unlinked episode file: %w", err)
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unlinked episode files: %w", err)
	}
	return files, nil
}

// CountUnlinkedEpisodeFiles answers how many files ListUnlinkedEpisodeFiles
// lists for search across every page.
func (r *FileRepository) CountUnlinkedEpisodeFiles(ctx context.Context, search string) (int, error) {
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*)`+unlinkedEpisodeFilesFrom, search).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting unlinked episode files: %w", err)
	}
	return total, nil
}

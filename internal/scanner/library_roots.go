package scanner

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// LibraryRoots returns the configured root paths of a library, none for a
// library that does not exist.
func (r *FileRepository) LibraryRoots(ctx context.Context, folderID int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT path FROM media_folder_paths WHERE media_folder_id = $1 ORDER BY id`, folderID)
	if err != nil {
		return nil, fmt.Errorf("querying library roots: %w", err)
	}
	roots, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading library roots: %w", err)
	}
	return roots, nil
}

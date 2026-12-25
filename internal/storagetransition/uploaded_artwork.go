package storagetransition

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// uploadedArtworkScope holds the receipts of artwork uploaded for titles and
// people.
const uploadedArtworkScope = "public:uploaded-artwork"

// uploadedArtworkPage is how many upload directories make one page. Each holds
// one image in a handful of sizes, so a page is about as many objects as a
// prefix listing's.
const uploadedArtworkPage = 50

// unsavedArtworkSQL selects the local artwork recorded for storing in the last
// 15 minutes. The image cache records an image before it writes the first file,
// and an upload saves its row after the last, so the fenced pass finds here an
// upload whose files are in the source and whose row is not saved yet. Sidecar
// copies made in that time are copied too; one no row names is collected later.
const unsavedArtworkSQL = `SELECT original_path FROM public.artwork_revision_gc_candidates
	WHERE original_path LIKE 'local/%' AND updated_at > now() - interval '15 minutes'`

// objectLister returns the page of source objects after cursor and the cursor
// of the next page, which is empty after the last one.
type objectLister func(ctx context.Context, cursor string) ([]blobstore.ObjectInfo, string, error)

// uploadedArtworkDirectories returns the sorted directories of the artwork
// uploaded for items, seasons, episodes and people, including uploads whose row
// is still being saved. One statement reads every table, so a poster whose row
// moves between two of them is not missed.
func (s *Service) uploadedArtworkDirectories(ctx context.Context) ([]string, error) {
	if s.pool == nil {
		return nil, nil
	}
	selects := []string{unsavedArtworkSQL}
	for _, query := range metadata.UploadedArtworkKeyQueries() {
		selects = append(selects, query.SQL)
	}
	rows, err := s.pool.Query(ctx, strings.Join(selects, " UNION ALL "))
	if err != nil {
		return nil, fmt.Errorf("list uploaded artwork: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list uploaded artwork: %w", err)
	}
	directories := make([]string, 0, len(keys))
	for _, key := range keys {
		directory := strings.TrimSuffix(artworkkey.Directory(key), "/")
		if err := blobstore.ValidateKey(directory); err != nil {
			slog.WarnContext(ctx, "storage transition: uploaded artwork has no usable storage key; not copied", "key", key)
			continue
		}
		directories = append(directories, directory)
	}
	slices.Sort(directories)
	return slices.Compact(directories), nil
}

// directoryLister lists every object in the given sorted directories, a page
// of directories at a time. The cursor is the last directory of a page.
func directoryLister(source blobstore.Store, directories []string, workers int) objectLister {
	return func(ctx context.Context, cursor string) ([]blobstore.ObjectInfo, string, error) {
		start, found := slices.BinarySearch(directories, cursor)
		if found {
			start++
		}
		page := directories[start:min(start+uploadedArtworkPage, len(directories))]
		listed := make([][]blobstore.ObjectInfo, len(page))
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(max(workers, 1))
		for i, directory := range page {
			group.Go(func() error {
				objects, _, err := source.List(groupCtx, directory, "", 0)
				listed[i] = objects
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return nil, "", err
		}
		next := ""
		if start+len(page) < len(directories) {
			next = page[len(page)-1]
		}
		return slices.Concat(listed...), next, nil
	}
}

package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// unstoredItem is a movie that is being matched and has no row yet.
//
// A movie without a provider tag takes its content ID from its match. Stored
// before the match, it needs a local ID, and the match then has to rename that
// ID in every table that can hold one. So in a movie library the queue matches
// it first. The match stores the item, the link of its file and its library
// membership in one transaction (persistItemAndProviderIDsOnceTx), so a crash
// leaves either a matched movie or a file that is still queued. A movie that
// finds no match is stored under its local ID like any other skeleton
// (storeUnmatched), and a later match renames it.
type unstoredItem struct {
	file *models.MediaFile
	// skeleton is the row createOrFindSkeleton would have stored. The match
	// merges into it exactly as it merges into a stored one.
	skeleton models.MediaItem
	// contentID is the item the file was linked to, "" until it is.
	contentID string
}

var (
	errUnstoredFileLinked  = errors.New("media file was linked to another item while it was matched")
	errUnstoredFileMissing = errors.New("media file went missing while it was matched")
	errUnstoredIDTaken     = errors.New("another match stored the item first")
)

// pending reports whether the movie still has no row.
func (u *unstoredItem) pending() bool { return u != nil && u.contentID == "" }

// as returns the skeleton under contentID.
func (u *unstoredItem) as(contentID string) *models.MediaItem {
	item := u.skeleton
	item.ContentID = contentID
	return &item
}

type newMovieIDsKey struct{}

// withNewMovieIDs marks ctx with the local IDs of the batch's movies that can be
// matched before they are stored: nothing refers to the ID yet. Favorites and
// history name an ID without a foreign key, so an earlier copy of the movie can
// have left some, and only the rename carries those to the ID of the match.
//
// The file has no item until its match ends, so no other job may take files
// without one. That leaves out a mixed library, whose series job relinks every
// file of a folder, and a server with the TV queue turned off, whose fallback
// claims any unlinked file.
func (w *MatchWorker) withNewMovieIDs(ctx context.Context, jobs []models.MovieMatchJob, folders *sync.Map) context.Context {
	if !w.enableTVSeriesRootQueue || w.service == nil || w.service.dbPool == nil {
		return ctx
	}
	items, ok := w.service.itemRepo.(*catalog.ItemRepository)
	if _, providerIDs := w.service.providerIDRepo.(*catalog.ProviderIDRepository); !ok || !providerIDs {
		return ctx
	}
	var localIDs []string
	for _, job := range jobs {
		if job.File == nil || job.File.ContentID != "" || !w.matchFolderConfig(ctx, job.File.MediaFolderID, folders).movies {
			continue
		}
		localIDs = append(localIDs, contentid.ForLocal(job.File.FilePath))
	}
	if len(localIDs) == 0 {
		return ctx
	}
	unused, err := items.UnusedContentIDs(ctx, localIDs)
	if err != nil {
		slog.WarnContext(ctx, "metadata: storing the batch's new movies before matching them", "component", "metadata", "error", err)
		return ctx
	}
	return context.WithValue(ctx, newMovieIDsKey{}, unused)
}

// unstoredMovie returns skeleton as an unstored item when the queue can match
// it first, or nil when it has to be stored now.
func (s *MetadataService) unstoredMovie(ctx context.Context, skeleton *models.MediaItem, file *models.MediaFile) *unstoredItem {
	newIDs, _ := ctx.Value(newMovieIDsKey{}).([]string)
	if skeleton.Type != matchContentTypeMovie || skeleton.Status != "pending" || !slices.Contains(newIDs, skeleton.ContentID) {
		return nil
	}
	return &unstoredItem{file: file, skeleton: *skeleton}
}

// storeUnmatched stores the request's movie when its match did not, as the
// skeleton createOrFindSkeleton decided on, so it can be seen and identified,
// and points the request at it. Its status stays pending until the caller
// records the outcome. It leaves a file alone that changed while the providers
// answered (lockUnstoredFile).
func (s *MetadataService) storeUnmatched(ctx context.Context, req *ProcessRequest) error {
	u := req.unstored
	if !u.pending() {
		return nil
	}
	items, ok := s.itemRepo.(*catalog.ItemRepository)
	if !ok {
		return errors.New("storing an unmatched movie requires the item repository")
	}
	contentID := u.skeleton.ContentID
	err := pgx.BeginFunc(ctx, s.dbPool, func(tx pgx.Tx) error {
		if err := lockUnstoredFile(ctx, tx, u); err != nil {
			return err
		}
		// The local ID is the file's own, so a row already there is its item.
		if _, err := items.InsertIfAbsentTx(ctx, tx, &u.skeleton); err != nil {
			return err
		}
		return linkUnstoredFile(ctx, tx, u, contentID)
	})
	if err != nil {
		return fmt.Errorf("storing an unmatched movie: %w", err)
	}
	u.contentID, req.ContentID = contentID, contentID
	return nil
}

// placeUnstored finds where a matched movie belongs. When an item is already
// the same title, it links the file to that item and reports merged, as
// rebinding or canonicalizing a stored skeleton would. Otherwise it returns
// the free ID to store the movie under. The caller holds the provider dedup
// lock.
func (s *MetadataService) placeUnstored(ctx context.Context, u *unstoredItem, providerIDs map[string]string, itemType string) (contentID string, merged bool, err error) {
	owner, err := s.findExistingByProviderIDs(ctx, providerIDs, itemType, "")
	if err != nil {
		return "", false, fmt.Errorf("finding existing item for a new movie: %w", err)
	}
	if owner == nil || !isConfirmedOwnershipStatus(owner.Status) {
		target, err := deriveLogicalContentID(itemType, providerIDsStruct(providerIDs), "")
		if err != nil {
			return "", false, err
		}
		if !contentid.IsProviderAnchored(target) {
			return u.skeleton.ContentID, false, nil
		}
		owner, err = s.itemRepo.GetByID(ctx, target)
		if errors.Is(err, catalog.ErrItemNotFound) {
			return target, false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("looking up canonical target %s: %w", target, err)
		}
	}
	if err := s.attachUnstored(ctx, u, owner.ContentID); err != nil {
		return "", false, err
	}
	return owner.ContentID, true, nil
}

// attachUnstored links the file of a movie that has no row to an existing
// item and adds the item to the file's library.
func (s *MetadataService) attachUnstored(ctx context.Context, u *unstoredItem, contentID string) error {
	err := retryOnDeadlock(ctx, func() error {
		return pgx.BeginFunc(ctx, s.dbPool, func(tx pgx.Tx) error {
			if err := lockUnstoredFile(ctx, tx, u); err != nil {
				return err
			}
			if err := linkUnstoredFile(ctx, tx, u, contentID); err != nil {
				return err
			}
			return catalog.EnqueueSearchIndexUpserts(ctx, tx, []string{contentID})
		})
	})
	if err != nil {
		return fmt.Errorf("linking a new movie file to %s: %w", contentID, err)
	}
	u.contentID = contentID
	return nil
}

// lockUnstoredFile holds the movie's library and file through commit and
// refuses what changed since the match read them. A disabled library is being
// deleted or left alone, and its deletion looks for items to delete right after
// it disabled the library, so it must see this one or stop it. The file's new
// path can name another title, another library matches it by its own rules, a
// link another writer made is theirs, and a movie without a present file belongs
// in no library. The item comes last, as in the scanner's writers.
func lockUnstoredFile(ctx context.Context, tx pgx.Tx, u *unstoredItem) error {
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT enabled FROM media_folders WHERE id = $1 FOR SHARE`, u.file.MediaFolderID).Scan(&enabled); err != nil {
		return fmt.Errorf("locking library %d for a new movie: %w", u.file.MediaFolderID, err)
	}
	if !enabled {
		return fmt.Errorf("library %d is disabled for new items", u.file.MediaFolderID)
	}
	var linked, moved, extra, missing bool
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(content_id, '') <> '', file_path <> $2 OR media_folder_id <> $3, extra_id IS NOT NULL, missing_since IS NOT NULL
		FROM media_files
		WHERE id = $1
		FOR NO KEY UPDATE`, u.file.ID, u.file.FilePath, u.file.MediaFolderID).Scan(&linked, &moved, &extra, &missing)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return scanner.ErrFileNotFound
	case err != nil:
		return fmt.Errorf("locking a new movie's file: %w", err)
	case extra:
		return errMovieConverted
	case moved:
		return scanner.ErrFileMoved
	case linked:
		return errUnstoredFileLinked
	case missing:
		return errUnstoredFileMissing
	}
	return nil
}

// linkUnstoredFile links the locked file to contentID and adds the item to
// the file's library. It leaves updated_at alone: a scan reads it as the last
// time the file was seen on disk, and would keep a file deleted during the
// match.
func linkUnstoredFile(ctx context.Context, tx pgx.Tx, u *unstoredItem, contentID string) error {
	if _, err := tx.Exec(ctx, `UPDATE media_files SET content_id = $2 WHERE id = $1`, u.file.ID, contentID); err != nil {
		return fmt.Errorf("linking file %d: %w", u.file.ID, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		SELECT content_id, media_folder_id, NOW() FROM media_files WHERE id = $1
		ON CONFLICT (content_id, media_folder_id) DO NOTHING`, u.file.ID); err != nil {
		return fmt.Errorf("adding %s to its library: %w", contentID, err)
	}
	return nil
}

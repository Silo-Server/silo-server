package metadata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
	// joined reports that this item was there before.
	joined bool
}

var (
	errUnstoredFileLinked  = errors.New("media file was linked to another item while it was matched")
	errUnstoredFileMissing = errors.New("media file went missing while it was matched")
	errUnstoredIDChanged   = errors.New("the item at the movie's ID was stored, moved or deleted while it was matched")
	errUnstoredIDUsed      = errors.New("something came to refer to the movie's local ID while it was matched")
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

// withNewMovieIDs marks ctx with the local IDs of the jobs' movies that can be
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
	_, ok := w.service.itemRepo.(*catalog.ItemRepository)
	if _, providerIDs := w.service.providerIDRepo.(*catalog.ProviderIDRepository); !ok || !providerIDs {
		return ctx
	}
	var files []*models.MediaFile
	for _, job := range jobs {
		if job.File == nil || job.File.ContentID != "" {
			continue
		}
		folder := w.matchFolderConfig(ctx, job.File.MediaFolderID, folders)
		if folder.movies && !taggedMovieFile(job.File, folder.paths) {
			files = append(files, job.File)
		}
	}
	if len(files) == 0 {
		return ctx
	}
	queue := w.movieClaimer
	checks, ok := ctx.Value(newMovieChecksKey{}).(*newMovieChecks)
	if !ok {
		// No later job would use answers about the movies due next.
		checks, queue = &newMovieChecks{}, nil
	}
	unused, err := checks.unused(ctx, w.service.dbPool, queue, files)
	if err != nil {
		slog.WarnContext(ctx, "metadata: storing new movies before matching them", "component", "metadata", "error", err)
		return ctx
	}
	return context.WithValue(ctx, newMovieIDsKey{}, unused)
}

// taggedMovieFile reports whether the file or its folder names a provider ID.
// Its movie is stored under that ID, so there is nothing to check.
func taggedMovieFile(file *models.MediaFile, libraryRoots []string) bool {
	folder := cmp.Or(file.ObservedRootPath, filepath.Dir(file.FilePath))
	return trustedStructuredIDsForSkeleton(file.FilePath, folder, file.CanonicalRootPath, nil, libraryRoots...) != nil
}

type newMovieChecksKey struct{}

// withNewMovieChecks lets the movie jobs claimed under ctx share reference
// checks.
func withNewMovieChecks(ctx context.Context) context.Context {
	return context.WithValue(ctx, newMovieChecksKey{}, &newMovieChecks{})
}

// newMoviesPerCheck is how many queued movies are checked together. A check
// reads whole tables of user data, however few IDs it is for.
const newMoviesPerCheck = 256

// newMovieChecks answers which local IDs nothing refers to. Each check also
// covers the movies due next.
//
// Such an early answer holds while the file's row is unchanged and the ID has no
// item. User data names items that exist. A local ID's item is stored for the
// file at its path to be linked to, and every write that removes that link again
// changes the row's updated_at. The write that stores the movie looks at both
// once more (lockUnstoredFile).
type newMovieChecks struct {
	mu      sync.Mutex
	answers map[string]newMovieCheck // by local ID, until its movie is claimed
}

type newMovieCheck struct {
	fileUpdatedAt time.Time
	unused        bool
}

// unused returns the local IDs of the claimed files that nothing refers to.
func (c *newMovieChecks) unused(ctx context.Context, pool *pgxpool.Pool, queue MovieFileClaimer, claimed []*models.MediaFile) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	unanswered := slices.IndexFunc(claimed, func(file *models.MediaFile) bool {
		return !c.answered(contentid.ForLocal(file.FilePath), file.UpdatedAt)
	})
	if unanswered >= 0 {
		if err := c.check(ctx, pool, queue, claimed, claimed[unanswered].MediaFolderID); err != nil {
			return nil, err
		}
	}
	var unused []string
	for _, file := range claimed {
		localID := contentid.ForLocal(file.FilePath)
		if c.answers[localID].unused {
			unused = append(unused, localID)
		}
		delete(c.answers, localID)
	}
	return unused, nil
}

func (c *newMovieChecks) answered(localID string, fileUpdatedAt time.Time) bool {
	answer, ok := c.answers[localID]
	return ok && answer.fileUpdatedAt.Equal(fileUpdatedAt)
}

// check asks for the claimed files and for the next ones due in a library.
func (c *newMovieChecks) check(ctx context.Context, pool *pgxpool.Pool, queue MovieFileClaimer, claimed []*models.MediaFile, folderID int) error {
	if c.answers == nil || len(c.answers) > 4*newMoviesPerCheck {
		// Other workers took most of these movies.
		c.answers = make(map[string]newMovieCheck, newMoviesPerCheck)
	}
	fileUpdatedAt := make(map[string]time.Time, newMoviesPerCheck)
	if queue, ok := queue.(*MovieMatchQueueRepository); ok {
		next, err := queue.NextNewFiles(ctx, folderID, newMoviesPerCheck)
		if err != nil {
			return err
		}
		for _, file := range next {
			if localID := contentid.ForLocal(file.Path); !c.answered(localID, file.UpdatedAt) {
				fileUpdatedAt[localID] = file.UpdatedAt
			}
		}
	}
	for _, file := range claimed {
		fileUpdatedAt[contentid.ForLocal(file.FilePath)] = file.UpdatedAt
	}
	unused, err := catalog.UnusedContentIDs(ctx, pool, slices.Collect(maps.Keys(fileUpdatedAt)))
	if err != nil {
		return err
	}
	for localID, updatedAt := range fileUpdatedAt {
		c.answers[localID] = newMovieCheck{fileUpdatedAt: updatedAt, unused: slices.Contains(unused, localID)}
	}
	return nil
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
		if err := lockUnstoredFile(ctx, tx, u, contentID); err != nil {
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

// persistMatch is mergeAndPersist for a request whose movie may have no row yet.
// It settles at once, with the providers' answers it has, what else would wait
// for the queue's retry: until then the file would belong to no movie. A second
// failure is the caller's.
func (s *MetadataService) persistMatch(
	ctx context.Context,
	req *ProcessRequest,
	accumulator *MetadataResult,
	images []RemoteImage,
	seasons []SeasonResult,
	episodes []EpisodeResult,
	contentType string,
) (*ProcessResult, error) {
	persist := func() (*ProcessResult, error) {
		return s.mergeAndPersist(ctx, *req, accumulator, images, seasons, episodes, contentType)
	}
	// The write merges the item it finds into the answer, and that can be another
	// item the second time.
	answer := *accumulator
	answer.ProviderIDs = maps.Clone(accumulator.ProviderIDs)
	result, err := persist()
	switch {
	case errors.Is(err, errUnstoredIDChanged):
		// placeUnstored looks again: it links the file to the movie another
		// server stored, or finds the ID free when the movie there went away,
		// even after the file was linked to it.
		req.unstored.contentID, req.unstored.joined = "", false
	case errors.Is(err, errUnstoredIDUsed):
		// Only a stored movie can be renamed, which carries what refers to it.
		if err := s.storeUnmatched(ctx, req); err != nil {
			return nil, err
		}
	default:
		return result, err
	}
	*accumulator = answer
	return persist()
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
			target = u.skeleton.ContentID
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
			if err := lockUnstoredFile(ctx, tx, u, contentID); err != nil {
				return err
			}
			err := linkUnstoredFile(ctx, tx, u, contentID)
			if isPgConstraintViolation(err, "23503", "media_item_libraries_content_id_fkey") {
				return errUnstoredIDChanged
			}
			if err != nil {
				return err
			}
			// A library that already has the item adds no membership, so nothing
			// has looked at the item yet. It can have been renamed, as by an
			// Identify, or deleted, and the file would be on an ID without an item
			// until the next scan. The library clean-up locks the membership first
			// too.
			tag, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR KEY SHARE`, contentID)
			if err != nil {
				return fmt.Errorf("locking the item: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return errUnstoredIDChanged
			}
			return catalog.EnqueueSearchIndexUpserts(ctx, tx, []string{contentID})
		})
	})
	if err != nil {
		return fmt.Errorf("linking a new movie file to %s: %w", contentID, err)
	}
	u.contentID, u.joined = contentID, true
	return nil
}

// lockUnstoredFile holds the movie's library and file through commit and
// refuses what changed since the match read them. A disabled library is being
// deleted or left alone, and its deletion looks for items to delete right after
// it disabled the library, so it must see this one or stop it. The file's new
// path can name another title, another library matches it by its own rules, a
// link another writer made is theirs unless its item is gone, and a movie
// without a present file belongs in no library. The item comes last, as in the scanner's writers.
//
// contentID is the ID the movie is about to get. Any but its local ID would
// leave behind what came to refer to the local ID since its check. That takes an
// item with that ID, or a write to the file's row that removed one
// (newMovieChecks), so only then is the ID checked again.
func lockUnstoredFile(ctx context.Context, tx pgx.Tx, u *unstoredItem, contentID string) error {
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT enabled FROM media_folders WHERE id = $1 FOR SHARE`, u.file.MediaFolderID).Scan(&enabled); err != nil {
		return fmt.Errorf("locking library %d for a new movie: %w", u.file.MediaFolderID, err)
	}
	if !enabled {
		return fmt.Errorf("library %d is disabled for new items", u.file.MediaFolderID)
	}
	var linkedTo string
	var moved, extra, missing, recheck bool
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(content_id, ''), file_path <> $2 OR media_folder_id <> $3, extra_id IS NOT NULL, missing_since IS NOT NULL,
			updated_at <> $4 OR EXISTS (SELECT 1 FROM media_items WHERE content_id = $5)
		FROM media_files
		WHERE id = $1
		FOR NO KEY UPDATE`, u.file.ID, u.file.FilePath, u.file.MediaFolderID, u.file.UpdatedAt, u.skeleton.ContentID).Scan(&linkedTo, &moved, &extra, &missing, &recheck)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return scanner.ErrFileNotFound
	case err != nil:
		return fmt.Errorf("locking a new movie's file: %w", err)
	case extra:
		return errMovieConverted
	case moved:
		return scanner.ErrFileMoved
	}
	if linkedTo != "" {
		// Asked once the file is locked: a statement that waits for the lock
		// doesn't see an item its last holder stored.
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, linkedTo).Scan(&linked); err != nil {
			return fmt.Errorf("reading the item of a new movie's file: %w", err)
		}
		if linked {
			return errUnstoredFileLinked
		}
		// That item can have been stored under the local ID.
		recheck = true
	}
	if missing {
		return errUnstoredFileMissing
	}
	if localID := u.skeleton.ContentID; recheck && contentID != localID {
		unused, err := catalog.UnusedContentIDs(ctx, tx, []string{localID})
		if err != nil {
			return err
		}
		if len(unused) == 0 {
			return errUnstoredIDUsed
		}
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

package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Ebook read state lives exclusively in ebook_reader_progress: every consumer
// (user-state Played, catalog watched/in_progress filters, Continue Reading,
// sort metrics, recommendations) keys off progress crossing
// models.EbookFinishedProgressThreshold. The native watched endpoints therefore
// write that table instead of user_watch_progress/user_watch_history. The
// helpers live in this package — next to the ebook progress store and types —
// because the handler layer is the only producer today: the webhook-import
// matcher (internal/historyimport) only matches movie/series/episode kinds, so
// imported mark-played events can never resolve to an ebook content ID.

// EbookReadStateStore is the ebook_reader_progress surface needed to set or
// clear an ebook's read state from the watched endpoints.
// *PGEbookReaderProgressStore implements it.
type EbookReadStateStore interface {
	Get(ctx context.Context, userID int, profileID string, contentID string) (*EbookReaderProgress, error)
	// WriteMarks stores all of marks or none: in tx, or in a transaction of its own
	// when that is nil.
	WriteMarks(ctx context.Context, tx pgx.Tx, marks []EbookMark) error
}

// EbookReaderProgressReadWriter is the full progress-store surface the items
// handler needs: batch reads for list/user-state responses plus read-state
// writes for the watched endpoints.
type EbookReaderProgressReadWriter interface {
	EbookReaderProgressLister
	EbookReadStateStore
}

// finishedEbookProgress is the reader-progress row that marks an ebook as
// finished, with progress = 1.0 (>= models.EbookFinishedProgressThreshold). An
// existing row keeps its file_id and location so the reader still reopens at
// the user's last position even though the book is marked read; a missing row
// references the item's preferred reader file (resolved lazily via
// defaultFileID, since ebook_reader_progress.file_id is NOT NULL) with an
// empty location meaning "start at the beginning". A fresh updated_at also
// resurfaces a previously hidden book, mirroring how re-watching resurfaces
// hidden video history. It never goes back: a device clock can have dated the
// stored position, and with it a history removal's cutoff, slightly ahead of
// now, so the mark is then dated just after that position.
func finishedEbookProgress(
	ctx context.Context,
	store EbookReadStateStore,
	userID int,
	profileID, contentID string,
	now time.Time,
	defaultFileID func(ctx context.Context) (int, error),
) (EbookReaderProgress, error) {
	existing, err := store.Get(ctx, userID, profileID, contentID)
	if err != nil {
		return EbookReaderProgress{}, err
	}
	progress := EbookReaderProgress{
		UserID:    userID,
		ProfileID: profileID,
		ContentID: contentID,
		Progress:  1.0,
		UpdatedAt: now,
	}
	if existing != nil {
		progress.FileID = existing.FileID
		progress.Location = existing.Location
		if !now.After(existing.UpdatedAt) {
			progress.UpdatedAt = existing.UpdatedAt.Add(time.Millisecond)
		}
	} else {
		if progress.FileID, err = defaultFileID(ctx); err != nil {
			return EbookReaderProgress{}, err
		}
	}
	return progress, nil
}

// EbookMark is a checked change of an ebook's read state.
type EbookMark struct {
	// Progress is the finished progress to store. A cleared mark uses only its keys.
	Progress EbookReaderProgress
	Cleared  bool
}

// setEbookReadState applies the watched toggle for an ebook target resolved by
// resolveWatchedTargets, which has already enforced the access filter on the
// item. Scoping matches the rest of the ebook progress code: user_id +
// profile_id.
func (h *ItemsHandler) setEbookReadState(
	ctx context.Context,
	userID int,
	profileID, contentID string,
	read bool,
	filter catalog.AccessFilter,
) error {
	mark, err := h.prepareEbookMark(ctx, userID, profileID, contentID, read, filter)
	if err != nil {
		return err
	}
	if err := h.ebookReadStateStore.WriteMarks(ctx, nil, []EbookMark{mark}); err != nil {
		return err
	}
	if read && h.watchState != nil {
		h.watchState.NotifyCompleted(ctx, userID, profileID, contentID)
	}
	return nil
}

// prepareEbookMark finds out all that can refuse a mark and writes nothing.
func (h *ItemsHandler) prepareEbookMark(ctx context.Context, userID int, profileID, contentID string, read bool, filter catalog.AccessFilter) (EbookMark, error) {
	if h.ebookReadStateStore == nil {
		return EbookMark{}, fmt.Errorf("ebook reader progress store is not configured")
	}
	if !read {
		return EbookMark{Cleared: true, Progress: EbookReaderProgress{UserID: userID, ProfileID: profileID, ContentID: contentID}}, nil
	}
	progress, err := finishedEbookProgress(ctx, h.ebookReadStateStore, userID, profileID, contentID, time.Now().UTC(), func(ctx context.Context) (int, error) {
		return h.defaultEbookFileID(ctx, contentID, filter)
	})
	return EbookMark{Progress: progress}, err
}

// defaultEbookFileID resolves the file a fresh mark-read progress row should
// reference, respecting the caller's access filter.
func (h *ItemsHandler) defaultEbookFileID(ctx context.Context, contentID string, filter catalog.AccessFilter) (int, error) {
	if h.fileRepo == nil {
		return 0, catalog.ErrItemNotFound
	}
	files, err := h.fileRepo.GetByContentID(ctx, contentID)
	if err != nil {
		return 0, err
	}
	file := preferredEbookReadFile(catalog.FilterMediaFilesByAccess(files, filter))
	if file == nil {
		return 0, catalog.ErrItemNotFound
	}
	return file.ID, nil
}

// preferredEbookReadFile mirrors the web reader's default file choice
// (web/src/pages/ItemDetail/EbookContent.tsx preferredReadVersion): prefer an
// EPUB version, otherwise the first reader-supported ebook file. Callers must
// pass access-filtered files.
func preferredEbookReadFile(files []*models.MediaFile) *models.MediaFile {
	var first *models.MediaFile
	for _, file := range files {
		if !isEbookFile(file) {
			continue
		}
		if ebookReaderFormat(file.FilePath, file.Container) == "epub" {
			return file
		}
		if first == nil {
			first = file
		}
	}
	return first
}

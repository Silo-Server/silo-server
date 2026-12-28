package handlers

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientclock"
	"github.com/Silo-Server/silo-server/internal/models"
)

// EbookProgressEventStore preserves the newest client event for an ebook.
// Equal timestamps retain the stored event, including its file and location.
type EbookProgressEventStore interface {
	UpsertNewer(context.Context, EbookReaderProgress) error
}

// ReaderProgress loads the caller's progress after checking current item access.
func (h *EbookReaderHandler) ReaderProgress(ctx context.Context, userID int, profileID, contentID string, filter catalog.AccessFilter) (*EbookReaderProgress, error) {
	if h == nil || h.ProgressStore == nil || h.FileAuthorizer == nil || h.FileAuthorizer.ItemAccess == nil {
		return nil, &APIError{Status: http.StatusServiceUnavailable, Message: "Ebook reader progress is not configured"}
	}
	if err := h.FileAuthorizer.ItemAccess.EnsureAccessible(ctx, contentID, filter); err != nil {
		return nil, err
	}
	progress, err := h.ProgressStore.Get(ctx, userID, profileID, contentID)
	if err != nil {
		return nil, &APIError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Failed to load ebook progress"}
	}
	return progress, nil
}

// SaveReaderProgress validates and authorizes both transports' progress writes.
// A zero event time retains the frozen v1 server-time assignment. V2 requires a
// client event time and uses the store's atomic newer-only write.
func (h *EbookReaderHandler) SaveReaderProgress(ctx context.Context, progress EbookReaderProgress, filter catalog.AccessFilter) (*EbookReaderProgress, error) {
	if h == nil || h.ProgressStore == nil || h.FileAuthorizer == nil {
		return nil, &APIError{Status: http.StatusServiceUnavailable, Message: "Ebook reader progress is not configured"}
	}
	progress.Location = strings.TrimSpace(progress.Location)
	if progress.FileID <= 0 || progress.Location == "" || math.IsNaN(progress.Progress) || math.IsInf(progress.Progress, 0) || progress.Progress < 0 || progress.Progress > 1 {
		return nil, &APIError{Status: http.StatusBadRequest, Message: "file_id, location, and progress are required"}
	}
	file, err := h.FileAuthorizer.AuthorizeContext(ctx, progress.FileID, filter)
	if err != nil {
		return nil, err
	}
	if file == nil || file.ContentID != progress.ContentID || !isEbookFile(file) {
		if h.FileAuthorizer.ItemAccess.EnsureAccessible(ctx, progress.ContentID, filter) == nil {
			if err := h.Books.refuseBook(ctx, progress.ContentID); err != nil {
				return nil, err
			}
		}
		return nil, catalog.ErrItemNotFound
	}
	finishing, err := h.finishes(ctx, progress)
	if err != nil {
		return nil, &APIError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Failed to save ebook progress"}
	}
	if progress.UpdatedAt.IsZero() {
		progress.UpdatedAt = time.Now().UTC()
		if err := h.ProgressStore.Upsert(ctx, progress); err != nil {
			return nil, &APIError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Failed to save ebook progress"}
		}
		h.notifyFinished(ctx, finishing, &progress)
		return &progress, nil
	}
	// Accept a device clock slightly ahead and keep the event time as reported.
	// Reject one further ahead instead of reclamping it on every retry, which
	// would turn an identical event into a later write.
	if clientclock.TooFarAhead(progress.UpdatedAt, time.Now()) {
		return nil, &APIError{Status: http.StatusBadRequest, Field: "updated_at", Message: "updated_at must not be more than 2 minutes in the future"}
	}
	store, ok := h.ProgressStore.(EbookProgressEventStore)
	if !ok {
		return nil, &APIError{Status: http.StatusServiceUnavailable, Message: "Ordered ebook progress is not configured"}
	}
	if err := store.UpsertNewer(ctx, progress); err != nil {
		return nil, err
	}
	current, err := h.ProgressStore.Get(ctx, progress.UserID, progress.ProfileID, progress.ContentID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, fmt.Errorf("ebook progress removed during save")
	}
	h.notifyFinished(ctx, finishing, current)
	return current, nil
}

// finishes reports whether saving progress would finish a book the profile has
// not finished.
func (h *EbookReaderHandler) finishes(ctx context.Context, progress EbookReaderProgress) (bool, error) {
	if h.CompletionObserver == nil || progress.Progress < models.EbookFinishedProgressThreshold {
		return false, nil
	}
	stored, err := h.ProgressStore.Get(ctx, progress.UserID, progress.ProfileID, progress.ContentID)
	if err != nil {
		return false, err
	}
	return stored == nil || stored.Progress < models.EbookFinishedProgressThreshold, nil
}

func (h *EbookReaderHandler) notifyFinished(ctx context.Context, finishing bool, saved *EbookReaderProgress) {
	if finishing && saved.Progress >= models.EbookFinishedProgressThreshold {
		h.CompletionObserver.HandleWatchedCompleted(ctx, saved.UserID, saved.ProfileID, []string{saved.ContentID})
	}
}

// EbookReaderCapability describes configured reader services without performing
// a conversion or reading a media file.
type EbookReaderCapability struct {
	Annotations      bool
	Files            bool
	Config           bool
	Progress         bool
	KindleConversion bool
}

func (h *EbookReaderHandler) ReaderCapability(ctx context.Context) EbookReaderCapability {
	if h == nil {
		return EbookReaderCapability{}
	}
	_, ordered := h.ProgressStore.(EbookProgressEventStore)
	_, guarded := h.ConfigStore.(EbookConfigGuardStore)
	_, annotations := h.AnnotationStore.(EbookAnnotationV2Store)
	return EbookReaderCapability{
		Annotations:      annotations && h.FileAuthorizer != nil && h.FileAuthorizer.ItemAccess != nil,
		Files:            h.FileAuthorizer != nil && h.FileAuthorizer.ItemAccess != nil && h.FileAuthorizer.FileResolver != nil,
		Config:           guarded && h.FileAuthorizer != nil && h.FileAuthorizer.ItemAccess != nil,
		Progress:         ordered && h.FileAuthorizer != nil && h.FileAuthorizer.ItemAccess != nil && h.FileAuthorizer.FileResolver != nil,
		KindleConversion: h.Conversion.active(ctx),
	}
}

package adminjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
)

const JobTypeDeleteLibrary = "delete_library"

// libraryRemovedPublishTimeout bounds the scan_complete publish after a
// deletion.
const libraryRemovedPublishTimeout = 5 * time.Second

type DeleteLibraryRequest struct {
	LibraryID   int    `json:"library_id"`
	LibraryName string `json:"library_name"`
}

type DeleteLibraryResult struct {
	LibraryID            int    `json:"library_id"`
	LibraryName          string `json:"library_name"`
	DeletedMediaFiles    int    `json:"deleted_media_files"`
	DeletedItemLinks     int    `json:"deleted_item_links"`
	DeletedOrphanedItems int    `json:"deleted_orphaned_items"`
	DeletedS3Objects     int    `json:"deleted_s3_objects"`
	ImageCleanupQueued   bool   `json:"image_cleanup_queued"`
	ImageCleanupJobID    string `json:"image_cleanup_job_id,omitempty"`
	ImageCleanupDirs     int    `json:"image_cleanup_dirs"`

	orphanedImageDirs []string
}

type deleteLibraryExecutor interface {
	Execute(ctx context.Context, req DeleteLibraryRequest, progress func(current, total int, message string)) (*DeleteLibraryResult, error)
}

// LibrarySettingsCleaner removes per-user canonical setting values scoped to a
// deleted library. Satisfied by *userstore.SettingValuesCleaner.
type LibrarySettingsCleaner interface {
	DeleteForLibrary(ctx context.Context, libraryID int) int64
}

type LibraryDeleteExecutor struct {
	folderRepo      *catalog.FolderRepository
	sectionRepo     *sections.Repository
	settingsCleaner LibrarySettingsCleaner
	eventBus        cache.EventBus
}

func NewLibraryDeleteExecutor(
	folderRepo *catalog.FolderRepository,
	sectionRepo *sections.Repository,
	settingsCleaner LibrarySettingsCleaner,
	eventBus cache.EventBus,
) *LibraryDeleteExecutor {
	return &LibraryDeleteExecutor{
		folderRepo:      folderRepo,
		sectionRepo:     sectionRepo,
		settingsCleaner: settingsCleaner,
		eventBus:        eventBus,
	}
}

func (e *LibraryDeleteExecutor) Execute(
	ctx context.Context,
	req DeleteLibraryRequest,
	progress func(current, total int, message string),
) (*DeleteLibraryResult, error) {
	if e == nil || e.folderRepo == nil {
		return nil, fmt.Errorf("library delete executor is not configured")
	}
	if req.LibraryID <= 0 {
		return nil, fmt.Errorf("library_id is required")
	}

	if progress != nil {
		progress(0, 5, "Counting library contents")
	}
	// Deletion commits in batches, so titles can be gone even when a later
	// step fails.
	publish := true
	defer func() {
		if publish {
			e.publishLibraryRemoved(ctx, req.LibraryID)
		}
	}()

	stats, err := e.folderRepo.DeleteWithStats(ctx, req.LibraryID, func(current, total int, message string) {
		if progress != nil {
			progress(current, total+2, message)
		}
	})
	if err != nil {
		// A library that isn't there changed nothing now. If an earlier
		// attempt deleted it, that attempt published.
		publish = !errors.Is(err, catalog.ErrFolderNotFound)
		return nil, err
	}

	if e.sectionRepo != nil {
		if progress != nil {
			progress(4, 5, "Cleaning up generated home sections")
		}
		if err := e.sectionRepo.DeleteGeneratedHomeLibraryRecentSections(ctx, req.LibraryID); err != nil {
			return nil, fmt.Errorf("deleting generated home sections: %w", err)
		}
	}
	if e.settingsCleaner != nil {
		// The canonical settings schema declares no FK on library_id, so the
		// per-user profile_library values must go with the library or they
		// orphan. Best-effort inside the cleaner: the library itself is
		// already deleted at this point.
		e.settingsCleaner.DeleteForLibrary(ctx, req.LibraryID)
	}
	if progress != nil {
		progress(5, 5, "Library deletion completed")
	}

	name := req.LibraryName
	if name == "" {
		name = stats.LibraryName
	}

	return &DeleteLibraryResult{
		LibraryID:            req.LibraryID,
		LibraryName:          name,
		DeletedMediaFiles:    stats.MediaFiles,
		DeletedItemLinks:     stats.MediaItemLinks,
		DeletedOrphanedItems: stats.OrphanedItems,
		DeletedS3Objects:     0,
		ImageCleanupDirs:     len(stats.OrphanedImageDirs),
		orphanedImageDirs:    append([]string(nil), stats.OrphanedImageDirs...),
	}, nil
}

func decodeDeleteLibraryRequest(data json.RawMessage) (DeleteLibraryRequest, error) {
	var req DeleteLibraryRequest
	if len(data) == 0 {
		return req, fmt.Errorf("missing delete library payload")
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return req, fmt.Errorf("invalid delete library request payload: %w", err)
	}
	return req, nil
}

// publishLibraryRemoved tells every node that the library's titles left the
// catalog, as after a scan that removed them, so cached home rows that may
// still list those titles are rebuilt at their expiry instead of being served
// stale. An extra publish after a failure that deleted nothing costs only one
// Recently Added rebuild.
func (e *LibraryDeleteExecutor) publishLibraryRemoved(ctx context.Context, libraryID int) {
	if e.eventBus == nil {
		return
	}
	// The deletion has already run, so the publish doesn't follow the job's
	// cancellation. The event bus's sockets don't honor this deadline; the
	// Redis URL's read and write timeouts bound a stalled bus instead, as for
	// every other publish on it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryRemovedPublishTimeout)
	defer cancel()
	if err := e.eventBus.Publish(ctx, cache.ChannelCatalog, cache.Event{
		Type:    cache.EventScanComplete,
		Payload: strconv.Itoa(libraryID),
	}); err != nil {
		slog.WarnContext(ctx, "library delete: failed to publish scan_complete", "library_id", libraryID, "error", err)
	}
}

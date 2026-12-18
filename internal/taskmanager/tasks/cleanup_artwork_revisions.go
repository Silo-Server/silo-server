package tasks

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

type ArtworkRevisionGCRunner interface {
	Run(ctx context.Context) (metadata.ArtworkRevisionGCStats, error)
}

type CleanupArtworkRevisionsTask struct {
	runner ArtworkRevisionGCRunner
}

func NewCleanupArtworkRevisionsTask(runner ArtworkRevisionGCRunner) *CleanupArtworkRevisionsTask {
	return &CleanupArtworkRevisionsTask{runner: runner}
}

func (t *CleanupArtworkRevisionsTask) Key() string  { return "cleanup_artwork_revisions" }
func (t *CleanupArtworkRevisionsTask) Name() string { return "Clean Artwork Revisions" }
func (t *CleanupArtworkRevisionsTask) Description() string {
	return "Deletes unpublished or displaced immutable artwork revisions after a grace period when no catalog record references them."
}
func (t *CleanupArtworkRevisionsTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryMetadata
}
func (t *CleanupArtworkRevisionsTask) IsHidden() bool { return false }
func (t *CleanupArtworkRevisionsTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64(time.Hour / time.Millisecond)},
	}
}

func (t *CleanupArtworkRevisionsTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t == nil || t.runner == nil {
		progress.Report(100, "Artwork revision cleanup is not configured")
		return nil
	}
	progress.Report(0, "Checking displaced artwork revisions")
	stats, err := t.runner.Run(ctx)
	progress.SetResultData(stats.JSON())
	if err != nil {
		if !artworkRevisionCleanupCanceledOnly(err) {
			slog.WarnContext(ctx, "artwork revision cleanup failed",
				"component", "taskmanager",
				"task", t.Key(),
				"claimed", stats.Claimed,
				"deleted", stats.Deleted,
				"referenced", stats.Referenced,
				"retried", stats.Retried,
				"reason", artworkRevisionCleanupFailureReason(err),
			)
			progress.Report(100, "Artwork revision cleanup failed")
		}
		return fmt.Errorf("cleaning artwork revisions: %w", err)
	}
	progress.Report(100, fmt.Sprintf(
		"Processed %d revisions: deleted %d, retained %d referenced, scheduled %d retries",
		stats.Claimed, stats.Deleted, stats.Referenced, stats.Retried,
	))
	return nil
}

func artworkRevisionCleanupCanceledOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !artworkRevisionCleanupCanceledOnly(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return artworkRevisionCleanupCanceledOnly(cause)
	}
	return errors.Is(err, context.Canceled)
}

func artworkRevisionCleanupFailureReason(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "path not found"
	case errors.Is(err, fs.ErrExist):
		return "path already exists"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	}
	return "storage or database error"
}

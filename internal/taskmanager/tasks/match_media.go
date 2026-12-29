package tasks

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// BatchMatcher processes a batch of unmatched media files.
type BatchMatcher interface {
	// HasWork reports whether a batch could claim anything.
	HasWork(ctx context.Context) (bool, error)
	// ProcessBatch also reports whether to run the next batch at once.
	ProcessBatch(ctx context.Context) (processed int, more bool, err error)
}

// matchMediaMaxRuntime ends a run that still finds work, so that it shows up
// in the task history and a changed schedule applies. The next one follows
// after the usual interval.
const matchMediaMaxRuntime = 10 * time.Minute

// MatchMediaTask processes unmatched media files against metadata providers.
type MatchMediaTask struct {
	matcher BatchMatcher
}

// NewMatchMediaTask creates a new MatchMediaTask.
func NewMatchMediaTask(matcher BatchMatcher) *MatchMediaTask {
	return &MatchMediaTask{matcher: matcher}
}

func (t *MatchMediaTask) Key() string  { return "match_media" }
func (t *MatchMediaTask) Name() string { return "Match Media Files" }
func (t *MatchMediaTask) Description() string {
	return "Matches unmatched media files to metadata from providers"
}
func (t *MatchMediaTask) Category() taskmanager.TaskCategory { return taskmanager.TaskCategoryMetadata }
func (t *MatchMediaTask) IsHidden() bool                     { return true }

func (t *MatchMediaTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: 30_000},
	}
}

// ShouldRun keeps an empty queue from recording a run every 30 seconds.
func (t *MatchMediaTask) ShouldRun(ctx context.Context) (bool, error) {
	return t.matcher.HasWork(ctx)
}

func (t *MatchMediaTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	progress.Report(0, "Processing unmatched files")

	ctx = database.WithBackgroundShare(ctx)
	start := time.Now()
	processed := 0
	for {
		batch, more, err := t.matcher.ProcessBatch(ctx)
		processed += batch
		if err != nil {
			return fmt.Errorf("processing unmatched files: %w", err)
		}
		// Waiting out the interval after every batch would leave a long queue
		// idle for hours.
		if !more || time.Since(start) >= matchMediaMaxRuntime {
			break
		}
		progress.Report(0, fmt.Sprintf("Processed %d files", processed))
	}

	progress.Report(100, fmt.Sprintf("Processed %d files", processed))
	return nil
}

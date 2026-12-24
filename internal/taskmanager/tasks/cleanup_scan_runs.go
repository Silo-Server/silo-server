package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/autoscan"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

const (
	scanRunCleanupBatchSize  = 10000
	scanRunCleanupMaxBatches = 100
)

// scanRunPruner deletes a bounded amount of scan run history;
// *scanqueue.Repository satisfies it.
type scanRunPruner interface {
	PruneFinished(ctx context.Context, cutoffs scanqueue.PruneCutoffs, batchSize, maxBatches int) (scanqueue.PruneResult, error)
}

// ScanRunCleanupTask prunes finished scan runs. Every scan, including each
// realtime-monitor change, writes one, and before this step only deleting the
// library removed them.
type ScanRunCleanupTask struct {
	pruner scanRunPruner
	store  autoscan.SettingsStore
}

// NewScanRunCleanupTask creates the retention step for scan runs.
func NewScanRunCleanupTask(pruner scanRunPruner, store autoscan.SettingsStore) *ScanRunCleanupTask {
	return &ScanRunCleanupTask{pruner: pruner, store: store}
}

func (t *ScanRunCleanupTask) Key() string  { return "cleanup_scan_runs" }
func (t *ScanRunCleanupTask) Name() string { return "Cleanup Scan Runs" }
func (t *ScanRunCleanupTask) Description() string {
	return "Prunes finished library scan runs older than the task history or autoscan event retention"
}
func (t *ScanRunCleanupTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategorySystem
}
func (t *ScanRunCleanupTask) IsHidden() bool { return false }

// DefaultTriggers is empty: the step runs on Database Maintenance's schedule.
func (t *ScanRunCleanupTask) DefaultTriggers() []taskmanager.TriggerConfig { return nil }

func (t *ScanRunCleanupTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t == nil || t.pruner == nil {
		progress.Report(100, "Scan run cleanup is not configured")
		return nil
	}
	progress.Report(0, "Pruning scan runs")
	autoscanDays, autoscanErr := autoscan.LoadEventsRetentionDays(ctx, t.store)
	otherDays, otherErr := autoscan.LoadRetentionDays(ctx, t.store, taskmanager.SettingKeyHistoryRetentionDays, taskmanager.DefaultHistoryRetentionDays)
	if err := errors.Join(autoscanErr, otherErr); err != nil {
		progress.Report(100, "Scan run cleanup skipped: a retention setting could not be read")
		return err
	}
	now := time.Now().UTC()
	result, err := t.pruner.PruneFinished(ctx, scanqueue.PruneCutoffs{
		Autoscan: now.AddDate(0, 0, -autoscanDays),
		Other:    now.AddDate(0, 0, -otherDays),
	}, scanRunCleanupBatchSize, scanRunCleanupMaxBatches)
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	if err != nil {
		progress.Report(100, fmt.Sprintf("Scan run cleanup failed after deleting %d scan runs", result.Deleted))
		return fmt.Errorf("pruning scan runs (deleted %d): %w", result.Deleted, err)
	}
	if result.LimitReached {
		slog.WarnContext(ctx, "scan run cleanup reached per-run limit",
			"component", "taskmanager", "task", t.Key(), "deleted", result.Deleted)
		progress.Report(100, fmt.Sprintf(
			"Pruned %d scan runs; remaining history will be pruned on the next run",
			result.Deleted,
		))
		return nil
	}
	if result.Deleted > 0 {
		slog.InfoContext(ctx, "scan run cleanup completed", "component", "taskmanager", "task", t.Key(),
			"deleted", result.Deleted, "retention_days", otherDays, "autoscan_retention_days", autoscanDays)
	}
	progress.Report(100, fmt.Sprintf("Pruned %d scan runs", result.Deleted))
	return nil
}

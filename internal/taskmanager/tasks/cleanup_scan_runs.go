package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/autoscan"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// Deleting a run clears its id from the files and episode memberships it first
// saw, and a library scan can have first seen a whole library, so batches stay
// small. One run still clears more than two months of realtime-monitor scans at
// 1,400 a day.
const (
	scanRunCleanupBatchSize  = 500
	scanRunCleanupMaxBatches = 200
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

// DefaultTriggers matches the neighboring retention steps: once at startup,
// then daily.
func (t *ScanRunCleanupTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64((24 * time.Hour) / time.Millisecond)},
	}
}

func (t *ScanRunCleanupTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t == nil || t.pruner == nil {
		progress.Report(100, "Scan run cleanup is not configured")
		return nil
	}
	progress.Report(0, "Pruning scan runs")
	var otherDays int
	autoscanDays, err := autoscan.LoadEventsRetentionDays(ctx, t.store)
	if err == nil {
		otherDays, err = loadScanRunHistoryDays(ctx, t.store)
	}
	if err != nil {
		slog.WarnContext(ctx, "scan run cleanup skipped; retention setting unreadable", "component", "taskmanager", "task", t.Key(), "error", err)
		progress.Report(100, "Scan run cleanup skipped: a retention setting could not be read")
		return err
	}
	return t.prune(ctx, progress, autoscanDays, otherDays)
}

func (t *ScanRunCleanupTask) prune(ctx context.Context, progress taskmanager.ProgressReporter, autoscanDays, otherDays int) error {
	now := time.Now().UTC()
	cutoffs := scanqueue.PruneCutoffs{
		Autoscan: now.AddDate(0, 0, -autoscanDays),
		Other:    now.AddDate(0, 0, -otherDays),
	}
	result, err := t.pruner.PruneFinished(ctx, cutoffs, scanRunCleanupBatchSize, scanRunCleanupMaxBatches)
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	if err != nil {
		slog.WarnContext(ctx, "scan run cleanup failed", "component", "taskmanager", "task", t.Key(), "deleted", result.Deleted, "error", err)
		progress.Report(100, fmt.Sprintf("Scan run cleanup failed after deleting %d scan runs", result.Deleted))
		return err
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

// loadScanRunHistoryDays reads taskmanager.history_retention_days. Unlike
// taskmanager.LoadHistoryRetention it returns a failed read instead of the
// default, because a shorter window than the admin chose would delete history
// for good. A missing or invalid value uses the default, and a value above
// the admin settings maximum is capped so the cutoff stays a real date.
func loadScanRunHistoryDays(ctx context.Context, store autoscan.SettingsStore) (int, error) {
	if store == nil {
		return taskmanager.DefaultHistoryRetentionDays, nil
	}
	raw, err := store.Get(ctx, taskmanager.SettingKeyHistoryRetentionDays)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", taskmanager.SettingKeyHistoryRetentionDays, err)
	}
	days, parseErr := strconv.Atoi(strings.TrimSpace(raw))
	if parseErr == nil && days >= 1 {
		return min(days, autoscan.MaxEventsRetentionDays), nil
	}
	return taskmanager.DefaultHistoryRetentionDays, nil
}

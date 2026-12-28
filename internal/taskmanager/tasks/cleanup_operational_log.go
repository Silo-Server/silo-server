package tasks

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// OperationalLogCleanupTask prunes expired operational log rows and partitions.
type OperationalLogCleanupTask struct {
	pool      *pgxpool.Pool
	store     opslog.SettingsStore
	pm        opslog.PartitionManager
	indexWork chan struct{}
}

// NewOperationalLogCleanupTask creates a scheduled task for operational log retention.
func NewOperationalLogCleanupTask(
	pool *pgxpool.Pool,
	store opslog.SettingsStore,
	pm opslog.PartitionManager,
) *OperationalLogCleanupTask {
	return &OperationalLogCleanupTask{
		pool:      pool,
		store:     store,
		pm:        pm,
		indexWork: make(chan struct{}, 1),
	}
}

// StartIndexMaintenance starts one worker before task registration. A
// concurrent index build can outlast the retention interval. Let the build
// finish while later cleanups run, and join it on server shutdown.
func (t *OperationalLogCleanupTask) StartIndexMaintenance(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.indexWork:
				if ctx.Err() != nil {
					return
				}
				if err := opslog.ReplaceIndexes(ctx, t.pm); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "operational log index replacement failed", "component", "opslog", "error", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (t *OperationalLogCleanupTask) Key() string  { return "cleanup_operational_log" }
func (t *OperationalLogCleanupTask) Name() string { return "Cleanup Operational Log" }
func (t *OperationalLogCleanupTask) Description() string {
	return "Prunes expired operational log rows and partitions"
}
func (t *OperationalLogCleanupTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategorySystem
}
func (t *OperationalLogCleanupTask) IsHidden() bool { return true }

func (t *OperationalLogCleanupTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{
			Type:       taskmanager.TriggerTypeInterval,
			IntervalMs: int64(opslog.LoadCleanupInterval(context.Background(), t.store) / time.Millisecond),
		},
	}
}

func (t *OperationalLogCleanupTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	progress.Report(0, "Pruning operational logs")
	deleted := opslog.CleanupOnce(ctx, t.pool, t.store, t.pm)
	if t.pm != nil && ctx.Err() == nil {
		// Keep at most one follow-up behind the active build.
		select {
		case t.indexWork <- struct{}{}:
		default:
		}
	}
	progress.Report(100, fmt.Sprintf("Pruned %d operational log rows", deleted))
	return nil
}

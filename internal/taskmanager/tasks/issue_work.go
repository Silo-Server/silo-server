package tasks

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// IssueWorker is the issues background pass.
type IssueWorker interface {
	HasWork(ctx context.Context) (bool, error)
	Run(ctx context.Context) (issues.WorkResult, error)
}

// IssueWorkTask delivers queued reporter notices and runs due tracker work
// for issues. Commits run it right away; the schedule is the backstop. Every
// server runs it: notices and tracker work are claimed per entry and per
// issue, so no cluster lock is needed.
type IssueWorkTask struct {
	worker IssueWorker
}

// NewIssueWorkTask constructs the task.
func NewIssueWorkTask(worker IssueWorker) *IssueWorkTask { return &IssueWorkTask{worker: worker} }

func (t *IssueWorkTask) Key() string  { return "issue_work" }
func (t *IssueWorkTask) Name() string { return "Process Issues" }
func (t *IssueWorkTask) Description() string {
	return "Notifies reporters about issue updates and syncs status with the issue tracker"
}
func (t *IssueWorkTask) Category() taskmanager.TaskCategory { return taskmanager.TaskCategoryLibrary }
func (t *IssueWorkTask) IsHidden() bool                     { return true }

func (t *IssueWorkTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: 60 * 1000}}
}

// ShouldRun skips a scheduled run with nothing to do, so an idle server
// records no run every minute.
func (t *IssueWorkTask) ShouldRun(ctx context.Context) (bool, error) {
	if t == nil || t.worker == nil {
		return false, nil
	}
	return t.worker.HasWork(ctx)
}

func (t *IssueWorkTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	progress.Report(0, "Processing issues")
	if t.worker == nil {
		progress.Report(100, "Issues unavailable")
		return nil
	}
	result, err := t.worker.Run(ctx)
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	if err != nil {
		return fmt.Errorf("process issues: %w", err)
	}
	progress.Report(100, "Issues processed")
	return nil
}

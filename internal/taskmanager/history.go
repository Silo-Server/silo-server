package taskmanager

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// ExecutionResult records the outcome of a single task execution.
type ExecutionResult struct {
	ID           int64           `json:"id"`
	TaskKey      string          `json:"task_key"`
	StartedAt    time.Time       `json:"started_at"`
	CompletedAt  time.Time       `json:"completed_at"`
	Status       string          `json:"status"` // "completed", "failed", "cancelled"
	ErrorMessage string          `json:"error_message,omitempty"`
	ResultData   json.RawMessage `json:"result_data,omitempty"`
	DurationMs   int64           `json:"duration_ms"`
}

// HistoryPruneResult describes one bounded task history cleanup run. It is
// persisted verbatim as the cleanup task's result_data.
type HistoryPruneResult struct {
	Deleted      int64 `json:"deleted"`
	LimitReached bool  `json:"limit_reached"`
	Skipped      bool  `json:"skipped"`
}

// ExecutionRepository persists task execution history.
type ExecutionRepository interface {
	Insert(ctx context.Context, result ExecutionResult) error
	GetLatest(ctx context.Context, taskKey string) (*ExecutionResult, error)
	List(ctx context.Context, taskKey string, limit int) ([]ExecutionResult, error)
}

// ExecutionStatusFailed is the status of a run that failed.
const ExecutionStatusFailed = "failed"

// ExecutionStatusCancelled is the status of a run stopped before it finished:
// by an administrator, at its max runtime, or because its task was removed.
const ExecutionStatusCancelled = "cancelled" //nolint:misspell // Existing task state vocabulary.

// InterruptedExecutionMessage is the error message of a run the server
// stopped or lost before the task finished: a crash, a kill, or a shutdown
// that canceled it.
const InterruptedExecutionMessage = "Interrupted: the server stopped before the task finished"

// IsInterrupted reports whether r records a run cut off by its server
// stopping rather than by the task.
func (r *ExecutionResult) IsInterrupted() bool {
	return r != nil && r.Status == ExecutionStatusFailed && r.ErrorMessage == InterruptedExecutionMessage
}

// maxRuntimeMessagePrefix starts the error message of a run stopped at its
// trigger's max runtime; the limit follows. History rows keep the message, so
// changing it would leave MaxRuntimeReached blind to the ones already saved.
const maxRuntimeMessagePrefix = "Stopped after reaching the max runtime of "

// MaxRuntimeReached returns the limit of a run the task runner stopped at its
// trigger's max runtime, and false for any other run.
func (r *ExecutionResult) MaxRuntimeReached() (time.Duration, bool) {
	if r == nil || r.Status != ExecutionStatusCancelled {
		return 0, false
	}
	text, found := strings.CutPrefix(r.ErrorMessage, maxRuntimeMessagePrefix)
	if !found {
		return 0, false
	}
	limit, err := time.ParseDuration(text)
	return limit, err == nil && limit > 0
}

// ExecutionTracker is an optional extension of ExecutionRepository that
// leases each run in progress, so a run whose server dies is still recorded.
// Lease times come from the database clock, so servers with skewed clocks
// agree on a lease's age.
type ExecutionTracker interface {
	// StartRun leases a run in progress and returns the lease ID.
	StartRun(ctx context.Context, taskKey string) (int64, error)
	// RenewRun renews a lease. It reports false when the lease is gone
	// because a server already recorded the run as interrupted.
	RenewRun(ctx context.Context, leaseID int64) (bool, error)
	// FinishRun records a finished run and releases its lease atomically.
	FinishRun(ctx context.Context, leaseID int64, result ExecutionResult) error
	// ReconcileStaleRuns records each run whose lease is older than
	// staleAfter as failed with InterruptedExecutionMessage, releases its
	// lease, and returns the task keys it recorded.
	ReconcileStaleRuns(ctx context.Context, staleAfter time.Duration) ([]string, error)
}

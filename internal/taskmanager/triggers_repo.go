package taskmanager

import (
	"context"
	"time"
)

// TriggerRepository persists task trigger configuration.
type TriggerRepository interface {
	// GetTriggers returns nil only when no schedule has been saved. A saved
	// empty schedule returns a non-nil empty slice.
	GetTriggers(ctx context.Context, taskKey string) ([]TriggerConfig, error)
	// GetOrCreateTriggers persists defaults only if no schedule exists. A
	// concurrent edit takes precedence, including an explicitly empty schedule.
	GetOrCreateTriggers(ctx context.Context, taskKey string, defaults []TriggerConfig) ([]TriggerConfig, error)
	SetTriggers(ctx context.Context, taskKey string, triggers []TriggerConfig) error
}

type defaultRegistrationStore interface {
	RecordDefaultFirstSeen(context.Context, string, time.Duration) (time.Time, error)
}

// Schedule is the persisted configuration, independent of live worker state.
// Revision zero means the task has never had a persisted schedule.
type Schedule struct {
	Revision int64
	Triggers []TriggerConfig
	// SavedAt is when the saved triggers were written, or zero when no
	// triggers are saved (including a DefaultFollowingTask's defaults). The
	// repository's GetSchedule sets it; ReplaceSchedule's result leaves it zero.
	SavedAt time.Time
}

type ScheduleConflict struct{ Actual int64 }

func (*ScheduleConflict) Error() string { return "task schedule changed" }

type GuardedTriggerRepository interface {
	GetSchedule(context.Context, string) (Schedule, error)
	ReplaceSchedule(context.Context, string, int64, []TriggerConfig) (Schedule, error)
}

// A task's first interval counts from its schedule edit or, for unsaved
// defaults, from first registration. Neither moves on restart.
func (m *TaskManager) firstRunBase(ctx context.Context, w *taskWorker, unsaved bool, configs []TriggerConfig) (*ExecutionResult, error) {
	key := w.task.Key()
	var base time.Time
	var err error
	if unsaved {
		base, err = m.recordRegistration(ctx, w)
	} else if repo, ok := m.triggerRepo.(GuardedTriggerRepository); ok {
		var schedule Schedule
		schedule, err = repo.GetSchedule(ctx, key)
		base = schedule.SavedAt
	}
	if err != nil {
		if unsaved && hasInterval(configs) {
			return nil, err
		}
		m.logger.WarnContext(ctx, "failed to determine first interval start", "task", key, "error", err)
		return nil, nil
	}
	if base.IsZero() {
		return nil, nil
	}
	return &ExecutionResult{TaskKey: key, CompletedAt: base}, nil
}

// Caller holds scheduleMu. Subtract the time spent waiting for a retry
// from the database clock so replica clock differences don't move the base.
func (m *TaskManager) recordRegistration(ctx context.Context, w *taskWorker) (time.Time, error) {
	repo, ok := m.triggerRepo.(defaultRegistrationStore)
	if !ok {
		return time.Time{}, nil
	}
	if w.pendingRegistration.IsZero() {
		w.pendingRegistration = time.Now()
	}
	seen, err := repo.RecordDefaultFirstSeen(ctx, w.task.Key(), time.Since(w.pendingRegistration))
	if err == nil {
		w.pendingRegistration = time.Time{}
	}
	return seen, err
}

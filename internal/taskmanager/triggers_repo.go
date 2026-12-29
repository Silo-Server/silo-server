package taskmanager

import (
	"context"
	"slices"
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

// Read a plugin interval and its timestamp from the same revision. A second
// read can fail or see a later edit after the triggers have already loaded.
func (m *TaskManager) scheduleForReload(ctx context.Context, w *taskWorker) (Schedule, bool, error) {
	repo, ok := m.triggerRepo.(GuardedTriggerRepository)
	if !ok || !followsDefaultTriggers(w.task) || isManualOnly(w.task) {
		configs, unsaved, err := m.savedSchedule(ctx, w)
		return Schedule{Triggers: configs}, unsaved, err
	}
	schedule, err := repo.GetSchedule(ctx, w.task.Key())
	if err != nil || schedule.Revision != 0 {
		return schedule, false, err
	}
	schedule.Triggers = w.task.DefaultTriggers()
	return schedule, true, nil
}

// maxGeneratedRevision is the revision a first save leaves. A schedule older
// than revisions has 1, and every later save raises it.
const maxGeneratedRevision = 2

// settingSchedule loads a SettingScheduledTask's schedule. The first start saves
// the fixed generated triggers rather than the setting's, which marks the
// schedule as generated: with no row, an administrator's first save would leave
// the same revision as a generated one.
func (m *TaskManager) settingSchedule(ctx context.Context, w *taskWorker, repo GuardedTriggerRepository, task SettingScheduledTask) ([]TriggerConfig, error) {
	key := w.task.Key()
	schedule, err := repo.GetSchedule(ctx, key)
	if err == nil && schedule.Revision == 0 {
		if _, err = m.triggerRepo.GetOrCreateTriggers(ctx, key, task.GeneratedTriggers()); err == nil {
			// An administrator's save may have won, so read what is stored.
			schedule, err = repo.GetSchedule(ctx, key)
		}
	}
	if err != nil {
		return nil, err
	}
	return w.effectiveTriggers(schedule), nil
}

// effectiveTriggers are the triggers a saved schedule runs: its own, unless it is
// a SettingScheduledTask's generated one, which stands for the setting. One edit
// looks generated: saving exactly those triggers as the first save on a
// schedule older than revisions, or before revisions existed.
func (w *taskWorker) effectiveTriggers(schedule Schedule) []TriggerConfig {
	task, ok := w.task.(SettingScheduledTask)
	if !ok || schedule.Revision > maxGeneratedRevision || !slices.Equal(schedule.Triggers, task.GeneratedTriggers()) {
		return schedule.Triggers
	}
	return slices.Clone(w.startDefaults())
}

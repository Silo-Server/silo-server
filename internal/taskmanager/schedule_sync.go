package taskmanager

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/pace"
)

// scheduleSyncInterval is how often a server looks for built-in task schedules
// another server saved. It polls Postgres, so it works without Redis.
const scheduleSyncInterval = time.Minute

// scheduleRevisionStore reads every saved schedule's revision in one query.
type scheduleRevisionStore interface {
	ScheduleRevisions(ctx context.Context) (map[string]int64, error)
}

func (m *TaskManager) syncSchedulesLoop(ctx context.Context, store scheduleRevisionStore) {
	ticker := pace.NewTicker(scheduleSyncInterval)
	defer ticker.Stop()
	// Empty at first, so the first sync compares every schedule with the one
	// its task runs. That also installs a schedule Start could not read.
	seen := make(map[string]int64)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.syncSchedules(ctx, store, seen)
		}
	}
}

// syncSchedules reloads each built-in task whose saved revision is not the one
// in seen. A failed reload leaves seen alone, so the next sync retries it.
// The plugin task registry reloads tasks that follow their defaults.
func (m *TaskManager) syncSchedules(ctx context.Context, store scheduleRevisionStore, seen map[string]int64) {
	ctx, cancel := context.WithTimeout(ctx, scheduleSyncInterval/2)
	defer cancel()
	revisions, err := store.ScheduleRevisions(ctx)
	if err != nil {
		m.logger.WarnContext(ctx, "failed to read task schedule revisions", "error", err)
		return
	}
	m.mu.RLock()
	keys := make([]string, 0, len(m.tasks))
	for key, w := range m.tasks {
		if !followsDefaultTriggers(w.task) {
			keys = append(keys, key)
		}
	}
	m.mu.RUnlock()
	for _, key := range keys {
		// A revision read before the schedule can only be too old, which costs
		// one more reload. A task with no saved schedule is never seen.
		revision, saved := revisions[key]
		if saved && seen[key] == revision {
			continue
		}
		if err := m.ReloadSchedule(ctx, key, false); err != nil {
			m.logger.WarnContext(ctx, "failed to reload a task schedule", "task", key, "error", err)
			continue
		}
		if saved {
			seen[key] = revision
		}
	}
}

// reloadFactory builds triggers for a schedule saved elsewhere. This server
// started before that edit, so a startup trigger does not fire again, unless
// the task never had a schedule here or its startup run is still due.
// Callers hold w.scheduleMu.
func (m *TaskManager) reloadFactory(w *taskWorker) TriggerFactory {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.schedule == nil {
		return m.triggerFactory
	}
	for _, tr := range w.triggers {
		if tr.Config().Type == TriggerTypeStartup && !tr.NextRunTime().IsZero() {
			return m.triggerFactory
		}
	}
	return func(cfg TriggerConfig) Trigger {
		if cfg.Type == TriggerTypeStartup {
			return spentStartup{cfg}
		}
		return m.triggerFactory(cfg)
	}
}

// spentStartup shows a startup trigger in the schedule without firing it.
type spentStartup struct{ cfg TriggerConfig }

func (spentStartup) Start(*ExecutionResult)  {}
func (spentStartup) Stop()                   {}
func (spentStartup) NextRunTime() time.Time  { return time.Time{} }
func (s spentStartup) Config() TriggerConfig { return s.cfg }
func (spentStartup) C() <-chan struct{}      { return nil }

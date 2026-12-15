package repository

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/triggers"
)

type defaultIntervalTask struct {
	key      string
	interval time.Duration
}

func (t defaultIntervalTask) Key() string                                               { return t.key }
func (t defaultIntervalTask) Name() string                                              { return t.key }
func (defaultIntervalTask) Description() string                                         { return "" }
func (defaultIntervalTask) Category() taskmanager.TaskCategory                          { return taskmanager.TaskCategorySystem }
func (defaultIntervalTask) IsHidden() bool                                              { return false }
func (defaultIntervalTask) FollowsDefaultTriggers() bool                                { return true }
func (defaultIntervalTask) Execute(context.Context, taskmanager.ProgressReporter) error { return nil }
func (t defaultIntervalTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: t.interval.Milliseconds()}}
}

func TestUnsavedDefaultIntervalSurvivesRestartDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	key := taskKey(t, pool, "default")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_default_first_seen WHERE task_key = $1`, key)
	})
	start := func(interval time.Duration, updated time.Duration) time.Time {
		t.Helper()
		m := taskmanager.New(NewPgTriggerRepository(pool), NewPgExecutionRepository(pool), triggers.New, slog.New(slog.DiscardHandler))
		task := &defaultIntervalTask{key, interval}
		m.Register(task)
		m.Start(t.Context())
		defer m.Stop()
		if updated != 0 {
			task.interval = updated
			if err := m.ReloadSchedule(t.Context(), key, false); err != nil {
				t.Fatal(err)
			}
		}
		schedule, err := m.GetSchedule(t.Context(), key)
		if err != nil || schedule.Revision != 0 {
			t.Fatalf("want unsaved defaults, got %+v, %v", schedule, err)
		}
		next := m.GetTaskInfo(key).NextRunAt
		if next == nil {
			t.Fatal("no next run")
		}
		return *next
	}
	first := start(time.Hour, 0)
	if got := start(time.Hour, 0); !got.Equal(first) {
		t.Fatalf("restart moved first run from %v to %v", first, got)
	}
	if got := start(time.Hour, 2*time.Hour); !got.Equal(first.Add(time.Hour)) {
		t.Fatalf("reloaded default due at %v, want %v", got, first.Add(time.Hour))
	}
	if got := start(2*time.Hour, 0); !got.Equal(first.Add(time.Hour)) {
		t.Fatalf("changed default due at %v, want %v", got, first.Add(time.Hour))
	}
}

// A saved schedule reports when its triggers were saved, and saving it again
// moves that time; a task with no saved schedule reports none.
func TestPgTriggerRepositoryReportsWhenAScheduleWasSavedDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	ctx := context.Background()
	repo := NewPgTriggerRepository(pool)
	key := fmt.Sprintf("test_%s_%d", t.Name(), time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_triggers WHERE task_key = $1`, key)
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_schedules WHERE task_key = $1`, key)
	})
	weekly := []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64(7 * 24 * time.Hour / time.Millisecond)}}

	if schedule, err := repo.GetSchedule(ctx, key); err != nil || !schedule.SavedAt.IsZero() {
		t.Fatalf("unsaved schedule = %+v, %v; want no saved time", schedule, err)
	}

	if _, err := repo.GetOrCreateTriggers(ctx, key, weekly); err != nil {
		t.Fatal(err)
	}
	firstSave := time.Date(2026, 10, 21, 22, 34, 46, 0, time.UTC)
	if _, err := pool.Exec(ctx, `UPDATE task_triggers SET created_at = $2 WHERE task_key = $1`, key, firstSave); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetOrCreateTriggers(ctx, key, weekly); err != nil { // a later start finds it saved
		t.Fatal(err)
	}
	schedule, err := repo.GetSchedule(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !schedule.SavedAt.Equal(firstSave) {
		t.Fatalf("saved at = %v, want %v", schedule.SavedAt, firstSave)
	}

	if _, err := repo.ReplaceSchedule(ctx, key, schedule.Revision, weekly); err != nil {
		t.Fatal(err)
	}
	schedule, err = repo.GetSchedule(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !schedule.SavedAt.After(firstSave.Add(24 * time.Hour)) {
		t.Fatalf("saved at after an edit = %v, want the edit's time", schedule.SavedAt)
	}
}

package repository

import (
	"context"
	"errors"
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
func (defaultIntervalTask) ClaimsFirings() bool                                         { return true }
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

type blockingDefaultTask struct {
	defaultIntervalTask
	running chan struct{}
}

func (task blockingDefaultTask) Execute(ctx context.Context, _ taskmanager.ProgressReporter) error {
	close(task.running)
	<-ctx.Done()
	return ctx.Err()
}

type observedClaims struct {
	*PgFiringClaims
	result chan bool
}

func (c observedClaims) ClaimFiring(ctx context.Context, key string, slot time.Time, window time.Duration, due time.Time, requirements taskmanager.FiringRequirements) (bool, error) {
	won, err := c.PgFiringClaims.ClaimFiring(ctx, key, slot, window, due, requirements)
	if err == nil {
		c.result <- won
	}
	return won, err
}

// The database goes away after the replica has read the saved schedule.
type interruptedScheduleRead struct {
	*PgTriggerRepository
	offline bool
}

func (r *interruptedScheduleRead) GetSchedule(ctx context.Context, key string) (taskmanager.Schedule, error) {
	if r.offline {
		return taskmanager.Schedule{}, errors.New("connection reset")
	}
	snapshot, err := r.PgTriggerRepository.GetSchedule(ctx, key)
	r.offline = snapshot.Revision != 0
	return snapshot, err
}

func (r *interruptedScheduleRead) GetTriggers(ctx context.Context, key string) ([]taskmanager.TriggerConfig, error) {
	configs, err := r.PgTriggerRepository.GetTriggers(ctx, key)
	r.offline = configs != nil
	return configs, err
}

func checkRemoteIntervalSave(t *testing.T, repo *PgTriggerRepository, task defaultIntervalTask) {
	t.Helper()
	ctx := t.Context()
	pool := repo.pool
	if _, err := pool.Exec(ctx, "UPDATE task_default_first_seen SET first_seen_at=now()-interval '30 minutes' WHERE task_key=$1", task.key); err != nil {
		t.Fatal(err)
	}
	reader := &interruptedScheduleRead{PgTriggerRepository: repo}
	m := taskmanager.New(reader, NewPgExecutionRepository(pool), triggers.New, slog.New(slog.DiscardHandler))
	m.SetFiringClaims(NewPgFiringClaims(pool))
	m.Register(task)
	m.Start(ctx)
	defer m.Stop()
	if _, err := repo.ReplaceSchedule(ctx, task.key, 0, task.DefaultTriggers()); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.GetSchedule(ctx, task.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ReloadSchedule(ctx, task.key, false); err != nil {
		t.Fatal(err)
	}
	reader.offline = false
	if err := m.ReloadSchedule(ctx, task.key, false); err != nil {
		t.Fatal(err)
	}
	if got, want := m.GetTaskInfo(task.key).NextRunAt, saved.SavedAt.Add(task.interval); got == nil || !got.Equal(want) {
		t.Fatalf("remote save: got %v, want %v", got, want)
	}
}

func TestOverdueDefaultAdmissionDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	ctx := t.Context()
	repo := NewPgTriggerRepository(pool)
	claims := NewPgFiringClaims(pool)
	start := func(t *testing.T, task defaultIntervalTask, factory taskmanager.TriggerFactory, attempts int) bool {
		t.Helper()
		observed := observedClaims{claims, make(chan bool, 1)}
		m := taskmanager.New(repo, NewPgExecutionRepository(pool), factory, slog.New(slog.DiscardHandler))
		m.SetFiringClaims(observed)
		m.Register(task)
		m.Start(ctx)
		defer m.Stop()
		for range attempts {
			select {
			case won := <-observed.result:
				if won {
					return true
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no firing decision")
			}
		}
		return false
	}
	overdue := func(t *testing.T) defaultIntervalTask {
		t.Helper()
		key := taskKey(t, pool, "overdue")
		t.Cleanup(func() {
			for _, table := range []string{"task_default_first_seen", "task_firing_claims", "task_triggers", "task_schedules"} {
				_, _ = pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE task_key=$1", key)
			}
		})
		if _, err := pool.Exec(ctx, `INSERT INTO task_default_first_seen (task_key,first_seen_at) VALUES ($1,now()-interval '3 hours')`, key); err != nil {
			t.Fatal(err)
		}
		return defaultIntervalTask{key, time.Hour}
	}
	t.Run("another replica still running", func(t *testing.T) {
		task := overdue(t)
		winner := taskmanager.New(repo, NewPgExecutionRepository(pool), triggers.New, slog.New(slog.DiscardHandler))
		winner.SetFiringClaims(claims)
		running := make(chan struct{})
		winner.Register(blockingDefaultTask{task, running})
		winner.Start(ctx)
		defer winner.Stop()
		select {
		case <-running:
		case <-time.After(5 * time.Second):
			t.Fatal("first replica did not start")
		}
		// Model an on-time winner still running past the claim window.
		var onTime bool
		if err := pool.QueryRow(ctx, `UPDATE task_firing_claims c SET claimed_at=due_at
   FROM task_default_first_seen s WHERE c.task_key=$1 AND s.task_key=c.task_key
   RETURNING c.due_at = s.first_seen_at + interval '1 hour'`, task.key).Scan(&onTime); err != nil || !onTime {
			t.Fatalf("first claim did not name the original deadline: %v", err)
		}
		if start(t, task, triggers.New, 1) {
			t.Fatal("late replica claimed the same first firing")
		}
	})
	t.Run("completed first run outlives its claim", func(t *testing.T) {
		task := overdue(t)
		// The replica read no history before the first run completed.
		// When its timer wakes, only the retained execution remains.
		if _, err := pool.Exec(ctx, "UPDATE task_default_first_seen SET first_seen_at=now()-interval '10 days' WHERE task_key=$1", task.key); err != nil {
			t.Fatal(err)
		}
		finishBeforeArming := func(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
			insertTaskExecution(t, pool, task.key, time.Now().Add(-9*24*time.Hour))
			return triggers.New(cfg)
		}
		if start(t, task, finishBeforeArming, 1) {
			t.Fatal("replayed a completed first interval after claim pruning")
		}
	})
	t.Run("schedule cleared during load", func(t *testing.T) {
		task := overdue(t)
		task.interval = time.Second
		clearBeforeArming := func(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
			if _, err := repo.ReplaceSchedule(ctx, task.key, 0, nil); err != nil {
				t.Fatal(err)
			}
			return triggers.New(cfg)
		}
		if start(t, task, clearBeforeArming, 2) {
			t.Fatal("claimed a default after a saved clear")
		}
	})
	t.Run("another replica saved the same interval", func(t *testing.T) {
		task := overdue(t)
		checkRemoteIntervalSave(t, repo, task)
	})
	t.Run("still unsaved", func(t *testing.T) {
		if !start(t, overdue(t), triggers.New, 1) {
			t.Fatal("skipped an unclaimed first firing")
		}
	})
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

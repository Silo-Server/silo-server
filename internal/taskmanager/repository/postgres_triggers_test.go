package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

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

// startOverdue starts a server for task and reports whether it won a
// firing claim within its first attempts.
func startOverdue(t *testing.T, pool *pgxpool.Pool, task defaultIntervalTask, factory taskmanager.TriggerFactory, attempts int) bool {
	t.Helper()
	observed := observedClaims{NewPgFiringClaims(pool), make(chan bool, 1)}
	m := taskmanager.New(NewPgTriggerRepository(pool), NewPgExecutionRepository(pool), factory, slog.New(slog.DiscardHandler))
	m.SetFiringClaims(observed)
	m.Register(task)
	m.Start(t.Context())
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

// overdueTask is an hourly default task first registered three hours ago.
func overdueTask(t *testing.T, pool *pgxpool.Pool) defaultIntervalTask {
	t.Helper()
	key := taskKey(t, pool, "overdue")
	t.Cleanup(func() {
		for _, table := range []string{"task_default_first_seen", "task_firing_claims", "task_execution_leases", "task_triggers", "task_schedules"} {
			_, _ = pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE task_key=$1", key)
		}
	})
	if _, err := pool.Exec(t.Context(), `INSERT INTO task_default_first_seen (task_key,first_seen_at) VALUES ($1,now()-interval '3 hours')`, key); err != nil {
		t.Fatal(err)
	}
	return defaultIntervalTask{key, time.Hour}
}

func TestOverdueDefaultAdmissionDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	ctx := t.Context()
	repo := NewPgTriggerRepository(pool)
	claims := NewPgFiringClaims(pool)
	t.Run("another replica still running", func(t *testing.T) {
		task := overdueTask(t, pool)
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
		if startOverdue(t, pool, task, triggers.New, 1) {
			t.Fatal("late replica claimed the same first firing")
		}
	})
	t.Run("completed first run outlives its claim", func(t *testing.T) {
		task := overdueTask(t, pool)
		// The replica read no history before the first run completed.
		// When its timer wakes, only the retained execution remains.
		if _, err := pool.Exec(ctx, "UPDATE task_default_first_seen SET first_seen_at=now()-interval '10 days' WHERE task_key=$1", task.key); err != nil {
			t.Fatal(err)
		}
		finishBeforeArming := func(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
			insertTaskExecution(t, pool, task.key, time.Now().Add(-9*24*time.Hour))
			return triggers.New(cfg)
		}
		if startOverdue(t, pool, task, finishBeforeArming, 1) {
			t.Fatal("replayed a completed first interval after claim pruning")
		}
	})
	t.Run("schedule cleared during load", func(t *testing.T) {
		task := overdueTask(t, pool)
		task.interval = time.Second
		clearBeforeArming := func(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
			if _, err := repo.ReplaceSchedule(ctx, task.key, 0, nil); err != nil {
				t.Fatal(err)
			}
			return triggers.New(cfg)
		}
		if startOverdue(t, pool, task, clearBeforeArming, 2) {
			t.Fatal("claimed a default after a saved clear")
		}
	})
	t.Run("another replica saved the same interval", func(t *testing.T) {
		task := overdueTask(t, pool)
		checkRemoteIntervalSave(t, repo, task)
	})
	t.Run("manual first run in progress", func(t *testing.T) {
		task := overdueTask(t, pool)
		// A manual run claims no firing; only its lease shows it is running.
		if _, err := NewPgExecutionRepository(pool).StartRun(ctx, task.key); err != nil {
			t.Fatal(err)
		}
		if startOverdue(t, pool, task, triggers.New, 1) {
			t.Fatal("started the first run while another server was running it")
		}
	})
	t.Run("still unsaved", func(t *testing.T) {
		if !startOverdue(t, pool, overdueTask(t, pool), triggers.New, 1) {
			t.Fatal("skipped an unclaimed first firing")
		}
	})
}

// abandonedFirstClaim is an hourly task whose first run fell due nine days
// ago. The server that claimed it stopped before leasing the run, and no claim
// of another task has pruned the expired claim since.
func abandonedFirstClaim(t *testing.T, pool *pgxpool.Pool) defaultIntervalTask {
	t.Helper()
	task := overdueTask(t, pool)
	var due time.Time
	if err := pool.QueryRow(t.Context(), `UPDATE task_default_first_seen SET first_seen_at = now() - interval '9 days' - interval '1 hour'
   WHERE task_key = $1 RETURNING first_seen_at + interval '1 hour'`, task.key).Scan(&due); err != nil {
		t.Fatal(err)
	}
	slot, _, _ := taskmanager.FiringSlot(task.DefaultTriggers()[0], due)
	if _, err := pool.Exec(t.Context(), `INSERT INTO task_firing_claims (task_key, slot, claimed_at, due_at, expires_at)
   VALUES ($1, $2, $3::timestamptz, $3::timestamptz, $3::timestamptz + interval '8 days')`, task.key, slot, due); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestAbandonedFirstClaimDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	t.Run("expired", func(t *testing.T) {
		if !startOverdue(t, pool, abandonedFirstClaim(t, pool), triggers.New, 1) {
			t.Fatal("an expired claim kept blocking the first run")
		}
	})
	t.Run("pruned by a claim still in progress", func(t *testing.T) {
		task := abandonedFirstClaim(t, pool)
		// Another task's claim holds the prune lock and has deleted the
		// expired claim without committing yet.
		pruner, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pruner.Rollback(context.Background()) }()
		var prunerPID int
		if err := pruner.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(hashtextextended('task_firing_claims:prune', 0))`).Scan(&prunerPID); err != nil {
			t.Fatal(err)
		}
		if _, err := pruner.Exec(t.Context(), `DELETE FROM task_firing_claims WHERE expires_at < now()`); err != nil {
			t.Fatal(err)
		}
		var waited bool
		var probeErr, commitErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			// Commit once a session waits for this transaction, or after
			// five seconds if none does.
			deadline := time.After(5 * time.Second)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
		poll:
			for {
				probeErr = pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, prunerPID).Scan(&waited)
				if probeErr != nil || waited {
					break
				}
				select {
				case <-ticker.C:
				case <-deadline:
					break poll
				}
			}
			commitErr = pruner.Commit(context.Background())
		}()
		// Runs before the rollback, so one goroutine uses pruner at a time.
		defer func() { <-done }()
		won := startOverdue(t, pool, task, triggers.New, 1)
		<-done
		if err := errors.Join(probeErr, commitErr); err != nil {
			t.Fatal(err)
		}
		if !won {
			t.Fatal("an uncommitted prune left the expired claim blocking the first run")
		}
		if !waited {
			t.Fatal("the first claim won without waiting for the prune in progress")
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

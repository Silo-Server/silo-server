package repository

import (
	"context"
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
	if !startOverdue(t, pool, abandonedFirstClaim(t, pool), triggers.New, 1) {
		t.Fatal("an expired claim kept blocking the first run")
	}
}

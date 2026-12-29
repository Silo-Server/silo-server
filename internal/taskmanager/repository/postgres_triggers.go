package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// PgTriggerRepository implements taskmanager.TriggerRepository using PostgreSQL.
type PgTriggerRepository struct {
	pool *pgxpool.Pool
}

func NewPgTriggerRepository(pool *pgxpool.Pool) *PgTriggerRepository {
	return &PgTriggerRepository{pool: pool}
}

// RecordDefaultFirstSeen records the first registration without saving a schedule.
func (r *PgTriggerRepository) RecordDefaultFirstSeen(ctx context.Context, key string, elapsed time.Duration) (time.Time, error) {
	var seen time.Time
	err := r.pool.QueryRow(ctx, `INSERT INTO task_default_first_seen (task_key, first_seen_at)
  VALUES ($1, now() - $2 * interval '1 microsecond')
  ON CONFLICT DO NOTHING RETURNING first_seen_at`, key, elapsed.Microseconds()).Scan(&seen)
	if errors.Is(err, pgx.ErrNoRows) {
		// A separate statement sees a concurrent registration that committed
		// while the insert waited for the unique key.
		err = r.pool.QueryRow(ctx, `SELECT first_seen_at FROM task_default_first_seen WHERE task_key = $1`, key).Scan(&seen)
	}
	return seen, err
}

func (r *PgTriggerRepository) GetTriggers(ctx context.Context, taskKey string) ([]taskmanager.TriggerConfig, error) {
	snapshot, err := r.GetSchedule(ctx, taskKey)
	if err != nil {
		return nil, err
	}
	if snapshot.Revision == 0 {
		return nil, nil
	}
	return snapshot.Triggers, nil
}

func (r *PgTriggerRepository) GetSchedule(ctx context.Context, taskKey string) (taskmanager.Schedule, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return taskmanager.Schedule{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	snapshot, err := readSchedule(ctx, tx, taskKey)
	if err != nil {
		return taskmanager.Schedule{}, err
	}
	return snapshot, tx.Commit(ctx)
}

func (r *PgTriggerRepository) GetOrCreateTriggers(ctx context.Context, taskKey string, defaults []taskmanager.TriggerConfig) ([]taskmanager.TriggerConfig, error) {
	// Revision zero requires an absent schedule. Use the same lock and revision
	// guard as administrator edits so startup cannot overwrite a saved schedule.
	saved, err := r.replaceSchedule(ctx, taskKey, 0, defaults, taskmanager.MaxGeneratedRevision)
	if _, conflict := errors.AsType[*taskmanager.ScheduleConflict](err); conflict {
		return r.GetTriggers(ctx, taskKey)
	}
	if err != nil {
		return nil, err
	}
	return saved.Triggers, nil
}

func readSchedule(ctx context.Context, tx pgx.Tx, taskKey string) (taskmanager.Schedule, error) {
	var snapshot taskmanager.Schedule
	snapshot.Triggers = []taskmanager.TriggerConfig{}
	err := tx.QueryRow(ctx, `SELECT revision FROM task_schedules WHERE task_key=$1`, taskKey).Scan(&snapshot.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	rows, err := tx.Query(ctx, `SELECT type, interval, time_of_day, day_of_week, max_runtime, created_at FROM task_triggers WHERE task_key=$1 ORDER BY id`, taskKey)
	if err != nil {
		return snapshot, fmt.Errorf("getting task triggers: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cfg       taskmanager.TriggerConfig
			trigType  string
			interval  *int64
			timeOfDay *string
			dayOfWeek *int
			maxRT     *int64
			createdAt time.Time
		)
		if err := rows.Scan(&trigType, &interval, &timeOfDay, &dayOfWeek, &maxRT, &createdAt); err != nil {
			return snapshot, fmt.Errorf("scanning task trigger: %w", err)
		}
		cfg.Type = taskmanager.TriggerType(trigType)
		if interval != nil {
			cfg.IntervalMs = *interval
		}
		if timeOfDay != nil {
			cfg.TimeOfDay = *timeOfDay
		}
		if dayOfWeek != nil {
			cfg.DayOfWeek = *dayOfWeek
		}
		if maxRT != nil {
			cfg.MaxRuntimeMs = *maxRT
		}
		snapshot.Triggers = append(snapshot.Triggers, cfg)
		// ReplaceSchedule saves every trigger in one transaction, so they
		// share created_at.
		if snapshot.SavedAt.IsZero() {
			snapshot.SavedAt = createdAt
		}
	}
	return snapshot, rows.Err()
}

func (r *PgTriggerRepository) SetTriggers(ctx context.Context, taskKey string, triggers []taskmanager.TriggerConfig) error {
	_, err := r.ReplaceSchedule(ctx, taskKey, -1, triggers)
	return err
}

// ReplaceSchedule compares the original persisted revision while holding the
// parent row lock. Legacy SetTriggers uses the same transaction with a wildcard.
// It leaves a revision above MaxGeneratedRevision, also on a schedule that is new
// or older than revisions, so an edit is never taken for a generated schedule.
func (r *PgTriggerRepository) ReplaceSchedule(ctx context.Context, taskKey string, expected int64, triggers []taskmanager.TriggerConfig) (taskmanager.Schedule, error) {
	return r.replaceSchedule(ctx, taskKey, expected, triggers, taskmanager.MaxGeneratedRevision+1)
}

// replaceSchedule advances the revision to at least minRevision.
func (r *PgTriggerRepository) replaceSchedule(ctx context.Context, taskKey string, expected int64, triggers []taskmanager.TriggerConfig, minRevision int64) (taskmanager.Schedule, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return taskmanager.Schedule{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTaskFirings(ctx, tx, taskKey); err != nil {
		return taskmanager.Schedule{}, fmt.Errorf("locking task for schedule edit: %w", err)
	}
	inserted, err := tx.Exec(ctx, `INSERT INTO task_schedules (task_key) VALUES ($1) ON CONFLICT DO NOTHING`, taskKey)
	if err != nil {
		return taskmanager.Schedule{}, err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM task_schedules WHERE task_key=$1 FOR UPDATE`, taskKey).Scan(&revision); err != nil {
		return taskmanager.Schedule{}, err
	}
	observed := revision
	if inserted.RowsAffected() == 1 {
		observed = 0
	}
	if expected != -1 && expected != observed {
		return taskmanager.Schedule{}, &taskmanager.ScheduleConflict{Actual: observed}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM task_triggers WHERE task_key = $1`, taskKey); err != nil {
		return taskmanager.Schedule{}, fmt.Errorf("deleting old triggers: %w", err)
	}

	for _, cfg := range triggers {
		var interval *int64
		if cfg.IntervalMs > 0 {
			interval = &cfg.IntervalMs
		}
		var timeOfDay *string
		if cfg.TimeOfDay != "" {
			timeOfDay = &cfg.TimeOfDay
		}
		var dayOfWeek *int
		if cfg.Type == taskmanager.TriggerTypeWeekly {
			dayOfWeek = &cfg.DayOfWeek
		}
		var maxRT *int64
		if cfg.MaxRuntimeMs > 0 {
			maxRT = &cfg.MaxRuntimeMs
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO task_triggers (task_key, type, interval, time_of_day, day_of_week, max_runtime)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			taskKey, string(cfg.Type), interval, timeOfDay, dayOfWeek, maxRT,
		); err != nil {
			return taskmanager.Schedule{}, fmt.Errorf("inserting trigger: %w", err)
		}
	}

	if err := tx.QueryRow(ctx, `UPDATE task_schedules SET revision=GREATEST(revision+1, $2) WHERE task_key=$1 RETURNING revision`, taskKey, minRevision).Scan(&revision); err != nil {
		return taskmanager.Schedule{}, err
	}
	if triggers == nil {
		triggers = []taskmanager.TriggerConfig{}
	}
	return taskmanager.Schedule{Revision: revision, Triggers: triggers}, tx.Commit(ctx)
}

package userdb

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// onboardingTasksSchema is part of Schema and migration v41. The Postgres
// store creates the same table in 20261219021615_profile_onboarding_tasks.sql.
const onboardingTasksSchema = `
CREATE TABLE IF NOT EXISTS profile_onboarding_tasks (
    profile_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('deferred', 'dismissed', 'answered')),
    surface TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (profile_id, task_id, scope)
);
`

const onboardingTaskColumns = `task_id,scope,state,surface,updated_at`

// saveOnboardingTaskSQL writes a task only over a weaker stored state
// (deferred < dismissed < answered), the same rule as the Postgres store.
const saveOnboardingTaskSQL = `INSERT INTO profile_onboarding_tasks(profile_id,task_id,scope,state,surface,updated_at) VALUES(?,?,?,?,?,?)
ON CONFLICT(profile_id,task_id,scope) DO UPDATE SET state=excluded.state,surface=excluded.surface,updated_at=excluded.updated_at
WHERE CASE excluded.state WHEN 'answered' THEN 3 WHEN 'dismissed' THEN 2 WHEN 'deferred' THEN 1 ELSE 0 END > CASE profile_onboarding_tasks.state WHEN 'answered' THEN 3 WHEN 'dismissed' THEN 2 WHEN 'deferred' THEN 1 ELSE 0 END`

func (s *SQLiteUserStore) ListOnboardingTasks(ctx context.Context, profileID string) ([]userstore.OnboardingTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+onboardingTaskColumns+` FROM profile_onboarding_tasks WHERE profile_id=? ORDER BY task_id, scope`, profileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // a read-only cursor; rows.Err reports failures
	tasks := []userstore.OnboardingTask{}
	for rows.Next() {
		task := userstore.OnboardingTask{ProfileID: profileID}
		if err := rows.Scan(&task.TaskID, &task.Scope, &task.State, &task.Surface, &task.UpdatedAt); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *SQLiteUserStore) SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask) (*userstore.OnboardingTask, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	// The upsert leaves a row with an equal or stronger state untouched.
	if _, err := tx.ExecContext(ctx, saveOnboardingTaskSQL,
		task.ProfileID, task.TaskID, task.Scope, task.State, task.Surface, task.UpdatedAt); err != nil {
		return nil, err
	}
	out := userstore.OnboardingTask{ProfileID: task.ProfileID}
	if err := tx.QueryRowContext(ctx, `SELECT `+onboardingTaskColumns+` FROM profile_onboarding_tasks WHERE profile_id=? AND task_id=? AND scope=?`,
		task.ProfileID, task.TaskID, task.Scope,
	).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &out, nil
}

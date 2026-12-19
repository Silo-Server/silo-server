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

// SaveOnboardingTask writes a task over a weaker stored state and returns the
// row as stored. A scoped (tip) row that doesn't exist yet is refused with
// ErrOnboardingTipLimit once the profile keeps tipLimit of them (0 means no
// limit). BEGIN IMMEDIATE takes the write lock before the profile check and
// the count, so concurrent writes and a profile deletion can't slip between
// them.
func (s *SQLiteUserStore) SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask, tipLimit int) (*userstore.OnboardingTask, error) {
	out := userstore.OnboardingTask{ProfileID: task.ProfileID}
	err := s.withImmediateSettingsTransaction(ctx, func(exec preferenceSettingsExecutor) error {
		var exists bool
		if err := exec.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM profiles WHERE id=?)`, task.ProfileID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return userstore.ErrOnboardingProfileGone
		}
		if task.Scope != "" && tipLimit > 0 {
			var stored, tips int
			if err := exec.QueryRowContext(ctx,
				`SELECT COUNT(*) FILTER (WHERE task_id=? AND scope=?), COUNT(*) FROM profile_onboarding_tasks WHERE profile_id=? AND scope<>''`,
				task.TaskID, task.Scope, task.ProfileID,
			).Scan(&stored, &tips); err != nil {
				return err
			}
			if stored == 0 && tips >= tipLimit {
				return userstore.ErrOnboardingTipLimit
			}
		}
		// The upsert leaves a row with an equal or stronger state untouched.
		if _, err := exec.ExecContext(ctx, saveOnboardingTaskSQL,
			task.ProfileID, task.TaskID, task.Scope, task.State, task.Surface, task.UpdatedAt); err != nil {
			return err
		}
		return exec.QueryRowContext(ctx, `SELECT `+onboardingTaskColumns+` FROM profile_onboarding_tasks WHERE profile_id=? AND task_id=? AND scope=?`,
			task.ProfileID, task.TaskID, task.Scope,
		).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

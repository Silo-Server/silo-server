package pgstore

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

const onboardingTaskColumns = `task_id,scope,state,surface,updated_at`

// saveOnboardingTaskSQL writes a task only over a weaker stored state
// (deferred < dismissed < answered) and returns no row otherwise.
const saveOnboardingTaskSQL = `INSERT INTO user_profile_onboarding_tasks(user_id,profile_id,task_id,scope,state,surface,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT(user_id,profile_id,task_id,scope) DO UPDATE SET state=excluded.state,surface=excluded.surface,updated_at=excluded.updated_at
WHERE CASE excluded.state WHEN 'answered' THEN 3 WHEN 'dismissed' THEN 2 WHEN 'deferred' THEN 1 ELSE 0 END > CASE user_profile_onboarding_tasks.state WHEN 'answered' THEN 3 WHEN 'dismissed' THEN 2 WHEN 'deferred' THEN 1 ELSE 0 END
RETURNING ` + onboardingTaskColumns

func (s *PostgresUserStore) ListOnboardingTasks(ctx context.Context, profileID string) ([]userstore.OnboardingTask, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+onboardingTaskColumns+` FROM user_profile_onboarding_tasks WHERE user_id=$1 AND profile_id=$2 ORDER BY task_id, scope`, s.userID, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.OnboardingTask, error) {
		task := userstore.OnboardingTask{ProfileID: profileID}
		err := row.Scan(&task.TaskID, &task.Scope, &task.State, &task.Surface, &task.UpdatedAt)
		return task, err
	})
}

func (s *PostgresUserStore) SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask) (*userstore.OnboardingTask, error) {
	out := userstore.OnboardingTask{ProfileID: task.ProfileID}
	// The conditional upsert returns no row when the stored state is at
	// least as strong; the stored row is then the answer.
	err := s.pool.QueryRow(ctx, saveOnboardingTaskSQL,
		s.userID, task.ProfileID, task.TaskID, task.Scope, task.State, task.Surface, task.UpdatedAt,
	).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.pool.QueryRow(ctx, `SELECT `+onboardingTaskColumns+` FROM user_profile_onboarding_tasks WHERE user_id=$1 AND profile_id=$2 AND task_id=$3 AND scope=$4`,
			s.userID, task.ProfileID, task.TaskID, task.Scope,
		).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt)
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

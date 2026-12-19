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

// SaveOnboardingTask writes a task over a weaker stored state and returns the
// row as stored. A scoped (tip) row that doesn't exist yet is refused with
// ErrOnboardingTipLimit once the profile keeps tipLimit of them (0 means no
// limit). It takes the account's preference-settings lock and then the
// profile row, the order profile and account deletions take them. The
// profile lock serializes a profile's task writes, so the count and the
// insert are one step, and proves the profile still exists; the table's
// foreign key removes the rows with the profile.
func (s *PostgresUserStore) SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask, tipLimit int) (*userstore.OnboardingTask, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	// The account lock every profile and account deletion takes first
	// (LockAccountForImport starts with it), before the profile row: a
	// deletion holding the users row while its cascade waits for the profile
	// would otherwise deadlock with this write's foreign-key check on users.
	if err := lockPreferenceSettings(ctx, tx, s.userID); err != nil {
		return nil, err
	}
	var locked int
	err = tx.QueryRow(ctx, `SELECT 1 FROM user_profiles WHERE user_id=$1 AND id=$2 FOR NO KEY UPDATE`, s.userID, task.ProfileID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, userstore.ErrOnboardingProfileGone
	}
	if err != nil {
		return nil, err
	}
	if task.Scope != "" && tipLimit > 0 {
		var stored, tips int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FILTER (WHERE task_id=$3 AND scope=$4), COUNT(*) FROM user_profile_onboarding_tasks WHERE user_id=$1 AND profile_id=$2 AND scope<>''`,
			s.userID, task.ProfileID, task.TaskID, task.Scope,
		).Scan(&stored, &tips); err != nil {
			return nil, err
		}
		if stored == 0 && tips >= tipLimit {
			return nil, userstore.ErrOnboardingTipLimit
		}
	}
	out := userstore.OnboardingTask{ProfileID: task.ProfileID}
	// The conditional upsert returns no row when the stored state is at
	// least as strong; the stored row is then the answer.
	err = tx.QueryRow(ctx, saveOnboardingTaskSQL,
		s.userID, task.ProfileID, task.TaskID, task.Scope, task.State, task.Surface, task.UpdatedAt,
	).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT `+onboardingTaskColumns+` FROM user_profile_onboarding_tasks WHERE user_id=$1 AND profile_id=$2 AND task_id=$3 AND scope=$4`,
			s.userID, task.ProfileID, task.TaskID, task.Scope,
		).Scan(&out.TaskID, &out.Scope, &out.State, &out.Surface, &out.UpdatedAt)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}
